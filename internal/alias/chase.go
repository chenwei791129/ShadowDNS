package alias

import (
	"slices"
	"strings"

	"codeberg.org/miekg/dns"
	"codeberg.org/miekg/dns/rdata"

	"github.com/chenwei791129/ShadowDNS/internal/dnsutil"
	"github.com/chenwei791129/ShadowDNS/internal/zone"
)

// SameHosts reports whether a backup zone's address and CNAME records at a name
// equal the root zone's after the rewrite, ignoring TTLs. Neither set may contain
// duplicates or other types. rootOrigin must be in lookup-fold form.
func SameHosts(backupRRs, rootRRs []dns.RR, rootOrigin, backupOrigin string, rewriteRDATALabels bool) bool {
	if len(backupRRs) != len(rootRRs) {
		return false
	}
	rewrite := RewriteName
	if rewriteRDATALabels {
		rewrite = RewriteNameAnywhere
	}
	for _, b := range backupRRs {
		if !slices.ContainsFunc(rootRRs, func(r dns.RR) bool {
			switch b := b.(type) {
			case *dns.CNAME:
				r, ok := r.(*dns.CNAME)
				return ok && strings.EqualFold(b.Target, rewrite(r.Target, rootOrigin, backupOrigin))
			case *dns.A:
				r, ok := r.(*dns.A)
				return ok && b.Addr == r.Addr
			case *dns.AAAA:
				r, ok := r.(*dns.AAAA)
				return ok && b.Addr == r.Addr
			}
			return false
		}) {
			return false
		}
	}
	return true
}

// chase follows a CNAME chain for a backup zone that has overrides. They replace
// the root's records wherever the chain meets them, so it is followed in the backup
// zone's names. Backup zones without overrides use the root zone's faster chase.
type chase struct {
	backupOrigin, backupOriginalCase string
	backupZone, rootZone             *zone.Zone
	rewriteRDATALabels               bool

	hops     []dns.RR // the CNAMEs, as answered
	records  []dns.RR // what the chain ends in, as answered
	withheld []WithheldRecord
	open     bool // the last target is outside the zone, or one CNAME too far
}

func hasOverrides(backupZone *zone.Zone) bool {
	return backupZone != nil && len(backupZone.Records) > 0
}

func newChase(backupOrigin, backupOriginalCase string, backupZone, rootZone *zone.Zone, rewriteRDATALabels bool) *chase {
	return &chase{
		backupOrigin: backupOrigin, backupOriginalCase: backupOriginalCase,
		backupZone: backupZone, rootZone: rootZone, rewriteRDATALabels: rewriteRDATALabels,
	}
}

// runExact reports whether a CNAME chain started at qnameFold.
func (c *chase) runExact(qnameFold string, qtype uint16) bool {
	cname, own := c.start(qnameFold, RewriteQName(qnameFold, c.backupOrigin, c.rootZone.Origin))
	if cname == nil {
		return false
	}
	c.run(cname, own, "", qtype)
	return true
}

// start returns the CNAME at an exact name, or nil. own reports whether the
// backup zone owns the host, even if it has no CNAME.
func (c *chase) start(name, rootName string) (cname dns.RR, own bool) {
	rrs, own := c.exact(name, rootName, dns.TypeCNAME)
	if len(rrs) == 0 {
		return nil, own
	}
	return rrs[len(rrs)-1], own
}

// exact returns the records at name, which is rootName in the root zone, without
// wildcards, in the order of ResolveExactNoCNAME.
func (c *chase) exact(name, rootName string, qtype uint16) (rrs []dns.RR, own bool) {
	if rrs = c.backupZone.Lookup(name, qtype); len(rrs) > 0 {
		return rrs, true
	}
	if c.backupZone.ReplacesHost(name, qtype) {
		return nil, true
	}
	return c.rootZone.Lookup(rootName, qtype), false
}

// answer returns rr as the backup zone answers it. owner replaces the name of a
// wildcard record.
func (c *chase) answer(rr dns.RR, own bool, owner string) dns.RR {
	if !own {
		rr = RewriteRR(rr, c.rootZone.Origin, c.backupOriginalCase, c.rewriteRDATALabels)
	}
	if owner != "" {
		if own {
			rr = rr.Clone()
		}
		rr.Header().Name = owner
	}
	return rr
}

// runWildcard follows the chain that begins with a wildcard CNAME matching qname.
func (c *chase) runWildcard(cname dns.RR, own bool, qname string, qtype uint16) {
	owner := qname
	if !own { // like synthesizeWildcardRRs
		owner = RewriteName(qname, c.backupOrigin, c.backupOriginalCase)
	}
	c.run(cname, own, owner, qtype)
}

// run follows the chain that begins with cname. owner is set if cname is a wildcard.
func (c *chase) run(cname dns.RR, own bool, owner string, qtype uint16) {
	for {
		hop, ok := c.answer(cname, own, owner).(*dns.CNAME)
		if !ok {
			return
		}
		if slices.Contains(c.hops, dns.RR(hop)) {
			return
		}
		if len(c.hops) == zone.MaxCNAMEDepth {
			c.open = true
			return
		}
		c.hops = append(c.hops, hop)

		// A target is a name of the zone its record comes from. A root record that
		// names a host of the backup zone leaves the zone, and rewrite_rdata_labels
		// changes only what is answered, not where the chain goes.
		stored := cname.(*dns.CNAME).Target
		target := dnsutil.LookupKey(stored)
		var name, rootName, wildcardOwner string
		if own {
			c.open = !dnsutil.IsInZone(target, c.backupOrigin)
			name, rootName = target, RewriteQName(target, c.backupOrigin, c.rootZone.Origin)
			wildcardOwner = stored
		} else {
			c.open = !dnsutil.IsInZone(target, c.rootZone.Origin)
			name, rootName = RewriteQName(target, c.rootZone.Origin, c.backupOrigin), target
			wildcardOwner = RewriteName(stored, c.rootZone.Origin, c.backupOriginalCase)
		}
		if c.open {
			return
		}
		if qtype != dns.TypeCNAME {
			if rrs, own := c.exact(name, rootName, qtype); len(rrs) > 0 {
				c.end(rrs, own, "")
				return
			}
		}
		owner = ""
		if cname, own = c.start(name, rootName); cname != nil {
			continue
		}
		if own { // The backup zone's addresses block wildcard synthesis.
			return
		}

		owner = wildcardOwner
		if qtype != dns.TypeCNAME {
			if rrs, own, _ := c.rootZone.LookupWildcardOverlay(rootName, qtype, c.backupZone, name); len(rrs) > 0 {
				c.end(rrs, own, owner)
				return
			}
		}
		rrs, fromBackup, _ := c.rootZone.LookupWildcardOverlay(rootName, dns.TypeCNAME, c.backupZone, name)
		if len(rrs) == 0 {
			return
		}
		cname, own = rrs[len(rrs)-1], fromBackup
	}
}

func (c *chase) end(rrs []dns.RR, own bool, owner string) {
	if !own {
		rrs, c.withheld = FilterBackupRRs(rrs)
	}
	for _, rr := range rrs {
		c.records = append(c.records, c.answer(rr, own, owner))
	}
}

// chain returns the CNAMEs and the records they lead to. Like Zone.FollowCNAME, it
// ends after MaxCNAMEDepth CNAMEs.
func (c *chase) chain() ([]dns.RR, []WithheldRecord) {
	if len(c.hops) == zone.MaxCNAMEDepth {
		return c.hops, nil
	}
	return append(c.hops, c.records...), c.withheld
}

// collapsed returns only the end of the chain, at qname. See ResolveExactCollapse
// for the nodata contract.
func (c *chase) collapsed(qname string) (rrs []dns.RR, nodata bool, withheld []WithheldRecord) {
	last := c.hops[len(c.hops)-1].(*dns.CNAME)
	ttl := last.Header().TTL
	for _, set := range [][]dns.RR{c.hops, c.records} {
		for _, rr := range set {
			ttl = min(ttl, rr.Header().TTL)
		}
	}
	switch {
	case len(c.records) > 0:
		rrs = make([]dns.RR, len(c.records))
		for i, rr := range c.records {
			rrs[i] = rr.Clone()
			rrs[i].Header().Name = qname
			rrs[i].Header().TTL = ttl
		}
		return rrs, false, c.withheld
	case c.open:
		return []dns.RR{&dns.CNAME{
			Hdr:   dns.Header{Name: qname, Class: dns.ClassINET, TTL: ttl},
			CNAME: rdata.CNAME{Target: last.Target},
		}}, false, nil
	}
	return nil, true, c.withheld
}

// DiffersFromRoot returns a function that tells whether a backup zone's address and
// CNAME records at owner replace the root zone's: both zones have such records there
// and they differ. A name that only the backup zone has does not count; loading
// those would defeat the memory savings of aliasing.
func DiffersFromRoot(backupZone, rootZone *zone.Zone, backupOriginalCase string, rewriteRDATALabels bool) func(owner string) bool {
	if rootZone == nil {
		return nil
	}
	var rootOwner []byte
	return func(owner string) bool {
		// Large deployments have millions of names that the root zone lacks, so look
		// the name up without allocating. All owners end in the origin.
		rootOwner = append(append(rootOwner[:0], strings.TrimSuffix(owner, backupZone.Origin)...), rootZone.Origin...)
		if _, ok := rootZone.Records[string(rootOwner)]; !ok {
			return false
		}
		root := rootZone.HostRecords(string(rootOwner))
		return len(root) > 0 && !SameHosts(backupZone.HostRecords(owner), root, rootZone.Origin, backupOriginalCase, rewriteRDATALabels)
	}
}
