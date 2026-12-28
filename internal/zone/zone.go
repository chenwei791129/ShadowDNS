package zone

import (
	"strings"

	"codeberg.org/miekg/dns"

	"github.com/chenwei791129/ShadowDNS/internal/dnsutil"
)

// Role classifies a zone's purpose within the ShadowDNS system.
type Role int

const (
	// RoleUnknown is the initial state before Classify is called.
	RoleUnknown Role = iota
	// RoleRoot is a normal zone with complete data.
	RoleRoot
	// RoleBackupOverride is a backup zone holding only overrides (dnsutil.Overridable).
	RoleBackupOverride
)

// Zone is the in-memory representation of a parsed DNS zone file.
//
// Records maps owner name (lowercased FQDN) to a qtypeStore that holds the
// owner's RRs indexed by qtype. The store has two states: inline for owners
// with a single qtype (avoids allocating a sub-map), and promoted for owners
// with two or more qtypes. Lookup and LookupWildcard return the stored slice
// directly without copying. Callers MUST NOT mutate the returned slice.
type Zone struct {
	Origin  string
	Path    string
	SOA     *dns.SOA
	Records map[string]*qtypeStore
	Role    Role

	// emptyNames tracks empty non-terminals (RFC 4592 §2.2.2). A name still
	// exists if it later gains records, so we never need to remove it.
	emptyNames map[string]struct{}

	// wildcards are the owners in Records that start with "*.".
	wildcards []string

	// hasHosts tells that Records has address or CNAME records. In a backup zone,
	// those left after Classify are overrides.
	hasHosts bool
}

// OwnsHost reports whether the zone, which may be nil, has address or CNAME records
// at name, which must be in lookup-fold form.
func (z *Zone) OwnsHost(name string) bool {
	return z != nil && z.hasHosts && z.Records[name].hasHost()
}

// ReplacesHost reports whether the host records at name in a backup zone, which may
// be nil, replace the root zone's records of qtype: they do for all host types, and
// a CNAME does for every type.
func (z *Zone) ReplacesHost(name string, qtype uint16) bool {
	return z.OwnsHost(name) && (dnsutil.IsHostType(qtype) || len(z.Lookup(name, dns.TypeCNAME)) > 0)
}

// Wildcards returns the wildcard owners of a zone that Classify has not filtered yet.
// Callers must not modify the result.
func (z *Zone) Wildcards() []string {
	return z.wildcards
}

// HostRecords returns the address and CNAME records at name, which must be in
// lookup-fold form.
func (z *Zone) HostRecords(name string) []dns.RR {
	s := z.Records[name]
	if s != nil && s.single && dnsutil.IsHostType(s.qtype) {
		return s.rrs
	}
	var rrs []dns.RR
	s.Each(func(qtype uint16, r []dns.RR) {
		if dnsutil.IsHostType(qtype) {
			rrs = append(rrs, r...)
		}
	})
	return rrs
}

// Exists reports whether name exists in the zone: it has records, or a name below
// it does. name must be in lookup-fold form.
func (z *Zone) Exists(name string) bool {
	if z.hasRecords(name) {
		return true
	}
	_, ok := z.emptyNames[name]
	return ok
}

// addEmptyNames records the names between owner and the zone origin.
func (z *Zone) addEmptyNames(owner string) {
	for {
		off, end := dnsutil.NextLabel(owner, 0)
		if end {
			return
		}
		owner = owner[off:]
		// The names above an existing name are already known.
		if owner == z.Origin || !dnsutil.IsInZone(owner, z.Origin) || z.Exists(owner) {
			return
		}
		if z.emptyNames == nil {
			z.emptyNames = make(map[string]struct{})
		}
		z.emptyNames[owner] = struct{}{}
	}
}

// qtypeStore holds the RRs at one owner, either inline (single qtype) or
// promoted (multiple qtypes). Inline state: single=true, qtype and rrs hold
// the owner's only qtype and its records, sub is nil. Promoted state:
// single=false, sub holds every qtype's records, qtype/rrs are unused.
// Promotion is one-way (inline→promoted) on the first AddRR of a new qtype;
// there is no demotion path.
type qtypeStore struct {
	single bool
	qtype  uint16
	rrs    []dns.RR
	sub    map[uint16][]dns.RR
}

// Each invokes fn once per (qtype, rrs) pair stored at this owner. Safe to
// call on a nil receiver (no-op).
func (s *qtypeStore) Each(fn func(qtype uint16, rrs []dns.RR)) {
	if s == nil {
		return
	}
	if s.single {
		fn(s.qtype, s.rrs)
		return
	}
	for q, r := range s.sub {
		fn(q, r)
	}
}

// hasHost reports whether s, which may be nil, has address or CNAME records.
func (s *qtypeStore) hasHost() bool {
	if s == nil {
		return false
	}
	if s.single {
		return dnsutil.IsHostType(s.qtype)
	}
	return len(s.sub[dns.TypeA]) > 0 || len(s.sub[dns.TypeAAAA]) > 0 || len(s.sub[dns.TypeCNAME]) > 0
}

// AddRR inserts an RR into the index under (owner, qtype) and reports whether
// it was stored (true) or skipped as a byte-identical duplicate (false).
// Used by ParseFile internally; can also be used by tests.
//
// Deduplication invariant: an RRset never contains two RRs for which
// dnsutil.EqualRR is true (owner + type + RDATA equal, TTL excluded). When an
// incoming RR matches one already stored at its (owner, qtype), the first-
// stored occurrence (with its TTL) is kept and the later copy is discarded —
// returning false. Distinct records (differing RDATA) are all retained. The
// check is enforced here, at the single insertion choke point, so every load
// path (inline records and $INCLUDE-expanded fragments alike) is covered.
//
// The drop itself is silent; AddRR holds no logger. Callers that ingest
// operator-visible data SHOULD inspect a false return and log it for
// observability (ParseFile aggregates these into a per-zone summary), so a
// gap between records-on-disk and records-served stays debuggable.
//
// Case-preservation invariant: the lowercase owner is used solely as the map
// index key (per RFC 4343 case-insensitive matching). The RR itself is stored
// without mutation, so rr.Header().Name retains its original byte-for-byte
// case for on-wire transmission. Callers of Lookup must pre-fold the qname
// via dnsutil.LookupKey to hit this index.
func (z *Zone) AddRR(rr dns.RR) bool {
	if z.Records == nil {
		z.Records = make(map[string]*qtypeStore)
	}
	key := strings.ToLower(rr.Header().Name)
	qtype := dns.RRToType(rr)
	z.hasHosts = z.hasHosts || dnsutil.IsHostType(qtype)

	stored := true
	s, ok := z.Records[key]
	switch {
	case !ok:
		z.Records[key] = &qtypeStore{single: true, qtype: qtype, rrs: []dns.RR{rr}}
		z.addEmptyNames(key)
		if strings.HasPrefix(key, "*.") {
			z.wildcards = append(z.wildcards, key)
		}
	case s.single && s.qtype == qtype:
		if containsDuplicate(s.rrs, rr) {
			stored = false
		} else {
			s.rrs = append(s.rrs, rr)
		}
	case s.single:
		// Promote: re-install the inline slice into the sub-map under its
		// original qtype so that any slice previously returned by Lookup keeps
		// a shared backing array with the promoted storage.
		s.sub = map[uint16][]dns.RR{s.qtype: s.rrs, qtype: {rr}}
		s.single = false
		s.qtype = 0
		s.rrs = nil
	default:
		if containsDuplicate(s.sub[qtype], rr) {
			stored = false
		} else {
			s.sub[qtype] = append(s.sub[qtype], rr)
		}
	}

	// Cache SOA reference for quick access. Only when actually stored, so z.SOA
	// always points at a record present in z.Records.
	if stored {
		if soa, ok := rr.(*dns.SOA); ok {
			z.SOA = soa
		}
	}
	return stored
}

// containsDuplicate reports whether rrs already holds a record byte-identical
// to rr per dnsutil.EqualRR (owner + type + RDATA, TTL excluded). The scan is
// bounded by the size of the single (owner, qtype) RRset, which is tiny in
// practice; this is load-time work and never touches the query hot path.
func containsDuplicate(rrs []dns.RR, rr dns.RR) bool {
	for _, existing := range rrs {
		if dnsutil.EqualRR(existing, rr) {
			return true
		}
	}
	return false
}

// LookupWildcard attempts wildcard matching per RFC 4592 when exact lookup
// fails. A qname that exists is never covered by a wildcard. Otherwise it strips
// the leftmost label and checks for a wildcard owner "*.<parent>" at each level.
// If a wildcard owner exists, the RRs stored at (wildcard, qtype) are returned
// with found=true (the slice may be empty when the wildcard has no records of
// that qtype — a NODATA signal). The search ends with found=false at the first
// parent that exists, at the latest at the zone origin.
//
// When qtype == 0, the return value is non-nil iff the wildcard owner exists
// with at least one record of any qtype — used by HasWildcard as an existence
// probe.
//
// Returns the stored slice as a direct reference. Callers MUST NOT mutate the
// returned slice (no element assignment, no append that shares its capacity,
// no sort) — doing so corrupts the zone's internal state.
//
// The returned RRs still carry the wildcard owner name ("*." prefix); the
// caller is responsible for rewriting the owner to the original qname.
func (z *Zone) LookupWildcard(qname string, qtype uint16) ([]dns.RR, bool) {
	if z.Exists(qname) {
		return nil, false
	}
	rrs, _, found := z.lookupWildcard(qname, qtype, nil, "", z.Exists)
	return rrs, found
}

// LookupWildcardOverlay is LookupWildcard for a backup zone: z is the root zone,
// and overlay, which may be nil, holds the records that replace the root's.
// overlayQName is qname in the overlay's namespace, so both names start with the
// same labels. A wildcard may exist in either zone. fromOverlay tells that the
// records come from overlay.
//
// A name with address or CNAME records in either zone gets no wildcard answer, and
// only a parent with records in z blocks a wildcard. This is looser than LookupWildcard
// because backup files can name hosts absent from z. Unless their records qualify as
// overrides, those hosts may rely on a root wildcard to avoid NXDOMAIN.
func (z *Zone) LookupWildcardOverlay(qname string, qtype uint16, overlay *Zone, overlayQName string) (rrs []dns.RR, fromOverlay, found bool) {
	if z.OwnsHost(qname) || overlay.OwnsHost(overlayQName) {
		return nil, false, false
	}
	return z.lookupWildcard(qname, qtype, overlay, overlayQName, z.hasRecords)
}

func (z *Zone) hasRecords(name string) bool {
	_, ok := z.Records[name]
	return ok
}

// lookupWildcard walks up from qname until blocks reports true for a parent.
func (z *Zone) lookupWildcard(qname string, qtype uint16, overlay *Zone, overlayQName string, blocks func(name string) bool) (rrs []dns.RR, fromOverlay, found bool) {
	if qname == z.Origin {
		return nil, false, false
	}

	// An escaped dot ("\.") is a byte within a label, not a label boundary.
	// Decide once per call: escaped names step via dnsutil.NextLabel, whose walk
	// honors escaping and yields the parent by offset (name[off:], not a
	// re-joined split), keeping parent byte-identical to the stored "*."+parent
	// / parent map keys; the common backslash-free name keeps the byte scan.
	// Parents are suffixes of qname, so a backslash-free qname can never yield
	// an escaped parent — one check covers every step.
	escaped := dnsutil.HasEscape(qname)

	// Walk up the label tree from qname toward the zone origin.
	name := qname
	for {
		var off int
		if escaped {
			next, end := dnsutil.NextLabel(name, 0)
			if end {
				break
			}
			off = next
		} else {
			idx := strings.Index(name, ".")
			if idx < 0 {
				break
			}
			off = idx + 1
		}
		parent := name[off:]

		if parent == z.Origin {
			break
		}

		// Guard: stop if we've traversed past the zone origin. This runs only a
		// handful of times per wildcard-eligible query (once per label step),
		// not per loaded zone, so the un-inlinable IsInZone call is negligible
		// here — no need for the byte-suffix hoist alias.Detect uses.
		if !dnsutil.IsInZone(parent, z.Origin) {
			return nil, false, false
		}

		if overlay != nil {
			overlayQName = overlayQName[off:]
		}
		if rrs, fromOverlay, found = z.wildcardAt(parent, qtype, overlay, overlayQName); found {
			return rrs, fromOverlay, true
		}

		if blocks(parent) {
			return nil, false, false
		}

		name = parent
	}

	overlayOrigin := ""
	if overlay != nil {
		overlayOrigin = overlay.Origin
	}
	return z.wildcardAt(z.Origin, qtype, overlay, overlayOrigin)
}

// wildcardAt looks up the wildcard directly below parent, first in overlay.
func (z *Zone) wildcardAt(parent string, qtype uint16, overlay *Zone, overlayParent string) (rrs []dns.RR, fromOverlay, found bool) {
	if overlay != nil {
		if s, ok := overlay.Records["*."+overlayParent]; ok {
			rrs, found = wildcardHit(s, qtype)
			if len(rrs) > 0 {
				return rrs, true, true
			}
			if overlay.ReplacesHost("*."+overlayParent, qtype) {
				return nil, false, true
			}
		}
	}
	if s, ok := z.Records["*."+parent]; ok {
		rrs, _ = wildcardHit(s, qtype)
		return rrs, false, true
	}
	return nil, false, found
}

// wildcardHit returns the stored RR list for a matched wildcard owner's store.
// qtype == 0 is the "any qtype / existence check" sentinel used by HasWildcard.
func wildcardHit(s *qtypeStore, qtype uint16) ([]dns.RR, bool) {
	if qtype == 0 {
		if s == nil || (!s.single && len(s.sub) == 0) {
			return nil, false
		}
		return nil, true
	}
	if s == nil {
		return nil, true
	}
	if s.single {
		if s.qtype == qtype {
			return s.rrs, true
		}
		return nil, true
	}
	return s.sub[qtype], true
}

// HasWildcard reports whether any wildcard owner covers qname per RFC 4592,
// regardless of record type. It is a convenience wrapper around LookupWildcard
// for callers that only need to know if the name falls under a wildcard (e.g.,
// to distinguish NODATA from NXDOMAIN).
func (z *Zone) HasWildcard(qname string) bool {
	_, found := z.LookupWildcard(qname, 0)
	return found
}

// Lookup returns all records at owner with the given qtype.
//
// Returns the stored slice as a direct reference. Callers MUST NOT mutate the
// returned slice (no element assignment, no append that shares its capacity,
// no sort) — doing so corrupts the zone's internal state. When the owner or
// qtype has no records, the return value is nil; callers SHOULD check len()
// rather than !=nil.
//
// owner is expected to be canonicalized (lowercased + trailing dot) by the caller.
func (z *Zone) Lookup(owner string, qtype uint16) []dns.RR {
	s, ok := z.Records[owner]
	if !ok {
		return nil
	}
	if s.single {
		if s.qtype == qtype {
			return s.rrs
		}
		return nil
	}
	return s.sub[qtype]
}

// MaxCNAMEDepth limits CNAME chain following to prevent infinite loops
// from circular zone configurations.
const MaxCNAMEDepth = 8

// FollowCNAME follows in-zone CNAME targets per RFC 1034 §3.6.2.
// Starting from the initial CNAME record(s), it checks whether each target
// is within the same zone (in-bailiwick). If so, it looks up the target for
// qtype and appends the results. If the target is itself a CNAME, the process
// repeats up to MaxCNAMEDepth total records.
//
// dst is an optional caller-provided buffer to append results into; pass nil
// to allocate a fresh slice with capacity MaxCNAMEDepth+1. When dst is
// non-nil, the caller must use only the returned slice afterwards; dst and
// the result share the underlying array.
func (z *Zone) FollowCNAME(dst []dns.RR, initial []dns.RR, qtype uint16) []dns.RR {
	return z.followCNAME(dst, initial, qtype, z.LookupWildcard)
}

// FollowCNAMEForBackup is FollowCNAME for an answer in a backup zone, with the
// wildcard rules of LookupWildcardOverlay. z is the root zone.
func (z *Zone) FollowCNAMEForBackup(initial []dns.RR, qtype uint16) []dns.RR {
	return z.followCNAME(nil, initial, qtype, z.lookupWildcardForBackup)
}

func (z *Zone) lookupWildcardForBackup(qname string, qtype uint16) ([]dns.RR, bool) {
	rrs, _, found := z.LookupWildcardOverlay(qname, qtype, nil, "")
	return rrs, found
}

type wildcardLookup func(qname string, qtype uint16) ([]dns.RR, bool)

func (z *Zone) followCNAME(dst []dns.RR, initial []dns.RR, qtype uint16, lookupWildcard wildcardLookup) []dns.RR {
	answer := dst
	if answer == nil {
		answer = make([]dns.RR, 0, MaxCNAMEDepth+1)
	}
	answer = append(answer, initial...)

	for range MaxCNAMEDepth - len(initial) {
		last, ok := answer[len(answer)-1].(*dns.CNAME)
		if !ok {
			break
		}
		target := strings.ToLower(last.Target)

		if !dnsutil.IsInZone(target, z.Origin) {
			break
		}

		if rrs := z.Lookup(target, qtype); len(rrs) > 0 {
			answer = append(answer, rrs...)
			break
		}

		if cnames := z.Lookup(target, dns.TypeCNAME); len(cnames) > 0 {
			answer = append(answer, cnames...)
			continue
		}

		wRRs, wFound := lookupWildcard(target, qtype)
		if wFound && len(wRRs) > 0 {
			answer = append(answer, copyWithOwner(wRRs, target)...)
			break
		}

		if wCNAMEs, _ := lookupWildcard(target, dns.TypeCNAME); len(wCNAMEs) > 0 {
			answer = append(answer, copyWithOwner(wCNAMEs, target)...)
			continue
		}

		break
	}

	return answer
}

// copyWithOwner returns deep copies of rrs with owner name set to name.
func copyWithOwner(rrs []dns.RR, name string) []dns.RR {
	result := make([]dns.RR, len(rrs))
	for i, rr := range rrs {
		cp := rr.Clone()
		cp.Header().Name = name
		result[i] = cp
	}
	return result
}
