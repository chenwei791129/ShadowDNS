// Package alias implements backup-zone resolution: exact-match, RFC 1034
// §3.6.2 CNAME fallback, and wildcard synthesis, with owner-name rewrites
// between the backup and root namespaces.
//
// The ephemeral TXT overlay is intentionally handled in the server layer
// (see internal/server/handler.go); this package does not import or depend
// on internal/ephemeral.
package alias

import (
	"slices"

	"codeberg.org/miekg/dns"
	"codeberg.org/miekg/dns/rdata"

	"github.com/chenwei791129/ShadowDNS/internal/dnsutil"
	"github.com/chenwei791129/ShadowDNS/internal/zone"
)

// Resolve answers a backup-zone query. It performs an exact-match pass
// (backup override + root exact + root CNAME fallback) and then a wildcard
// pass. Kept as a thin wrapper over ResolveExact/ResolveWildcard so callers
// that don't need to interleave other lookups (e.g. ephemeral store) keep
// working unchanged.
//
// The second return value lists records withheld by the fail-closed rule
// (uncovered name-bearing types; see FilterBackupRRs). Empty records with a
// non-empty withheld list is an existing-name NODATA: the stage that
// produced it is terminal, so Resolve does NOT fall through to the wildcard
// pass in that case (RFC 4592 — an existing owner name blocks wildcard
// matching).
//
// rewriteRDATALabels controls whether RDATA name fields are rewritten with
// the label-anywhere rule (per-alias-group opt-in). It does not affect
// owner-name rewriting.
//
// Case contract (RFC 4343):
//   - qname carries the on-wire case from req.Question[0].Name. Each entry
//     point folds it via dnsutil.LookupKey internally for matching and
//     zone Lookup, while preserving the original case for the wildcard owner
//     synthesis prefix.
//   - backupOrigin MUST be the lookup-fold backup FQDN (lowercase, trailing
//     dot) so it matches the lookup-fold qname and the root zone's lookup-
//     fold Origin during RewriteQName.
//   - backupOriginalCase MUST be the operator-authored YAML case for the
//     same backup origin (FQDN with trailing dot); used only for the on-wire
//     rewrite of owner / RDATA names. Pass the empty string only when no
//     case-preserving form is available (callers must source it from
//     ServerState.BackupOriginalCase[match.MatchedZone]).
//
// MUST NOT panic on any input.
func Resolve(qname string, qtype uint16, backupOrigin, backupOriginalCase string, backupZone *zone.Zone, rootZone *zone.Zone, rewriteRDATALabels bool) ([]dns.RR, []WithheldRecord) {
	if rootZone == nil {
		return nil, nil
	}
	if rrs, withheld := ResolveExact(qname, qtype, backupOrigin, backupOriginalCase, backupZone, rootZone, rewriteRDATALabels); len(rrs) > 0 || len(withheld) > 0 {
		return rrs, withheld
	}
	if rrs, _, withheld := ResolveWildcard(qname, qtype, backupOrigin, backupOriginalCase, backupZone, rootZone, rewriteRDATALabels); len(rrs) > 0 || len(withheld) > 0 {
		return rrs, withheld
	}
	return nil, nil
}

// ResolveExactNoCNAME performs the strict exact-match portion of backup-zone
// resolution: backup override lookup for overridable types and root exact
// lookup with in-bailiwick rewrite. No CNAME fallback; no wildcard. Returns
// nil records when no exact match exists; a non-empty withheld list with
// empty records means the name/type existed in root but every record was
// withheld (existing-name NODATA — see Resolve). Split out so callers can
// interleave another exact source (e.g. the ephemeral TXT store) between
// exact-match and CNAME fallback.
//
// MUST NOT panic on any input.
func ResolveExactNoCNAME(qname string, qtype uint16, backupOrigin, backupOriginalCase string, backupZone *zone.Zone, rootZone *zone.Zone, rewriteRDATALabels bool) ([]dns.RR, []WithheldRecord) {
	if rootZone == nil {
		return nil, nil
	}

	qnameFold := dnsutil.LookupKey(qname)

	if dnsutil.OverridableTypes[qtype] && backupZone != nil {
		if overrides := backupZone.Lookup(qnameFold, qtype); len(overrides) > 0 {
			return overrides, nil
		}
	}
	if cname := overrideCNAME(qnameFold, backupZone); cname != nil {
		// The CNAME replaces everything the root has at this name.
		if qtype == dns.TypeCNAME {
			return []dns.RR{cname}, nil
		}
		return nil, nil
	}

	rootQName := RewriteQName(qnameFold, backupOrigin, rootZone.Origin)
	rootRRs := rootZone.Lookup(rootQName, qtype)
	if len(rootRRs) == 0 {
		return nil, nil
	}

	return finalizeBackupRRs(rootRRs, qtype, rootZone, backupOriginalCase, rewriteRDATALabels)
}

// overrideCNAME returns the CNAME the backup zone has at qnameFold, or nil. The
// name is checked first, which spares ordinary names the map lookup.
func overrideCNAME(qnameFold string, backupZone *zone.Zone) *dns.CNAME {
	if backupZone == nil || !dnsutil.Overridable(qnameFold, dns.TypeCNAME) {
		return nil
	}
	rrs := backupZone.Lookup(qnameFold, dns.TypeCNAME)
	if len(rrs) == 0 {
		return nil
	}
	cname, _ := rrs[0].(*dns.CNAME)
	return cname
}

// overrideChain follows CNAME overrides from one to the next. If the chain
// continues in the root zone, toRoot is the chain with its last target renamed to
// the root zone, as input for the root zone's own chase; otherwise it is nil.
func overrideChain(cname *dns.CNAME, backupOrigin string, backupZone, rootZone *zone.Zone) (chain, toRoot []dns.RR, loops bool) {
	for {
		chain = append(chain, cname)
		target := dnsutil.LookupKey(cname.Target)
		if len(chain) == zone.MaxCNAMEDepth || !dnsutil.IsInZone(target, backupOrigin) {
			return chain, nil, false
		}
		next := overrideCNAME(target, backupZone)
		if next == nil {
			last := cname.Clone().(*dns.CNAME)
			last.Target = RewriteQName(target, backupOrigin, rootZone.Origin)
			return chain, append(slices.Clone(chain[:len(chain)-1]), last), false
		}
		if slices.Contains(chain, dns.RR(next)) {
			return chain, nil, true
		}
		cname = next
	}
}

// followOverrideCNAME answers from a backup zone's CNAME, unchanged, followed by
// the records its target leads to, if any.
func followOverrideCNAME(cname *dns.CNAME, qtype uint16, backupOrigin, backupOriginalCase string, backupZone, rootZone *zone.Zone, rewriteRDATALabels bool) ([]dns.RR, []WithheldRecord) {
	answer, toRoot, _ := overrideChain(cname, backupOrigin, backupZone, rootZone)
	if toRoot == nil {
		return answer, nil
	}
	kept, withheld := FilterBackupRRs(rootZone.FollowCNAMEForBackup(toRoot, qtype)[len(toRoot):])
	for _, rr := range kept {
		answer = append(answer, RewriteRR(rr, rootZone.Origin, backupOriginalCase, rewriteRDATALabels))
	}
	return answer, withheld
}

// collapseOverrideCNAME is followOverrideCNAME under the collapse rule. See
// ResolveExactCollapse for the nodata contract.
func collapseOverrideCNAME(cname *dns.CNAME, qname string, qtype uint16, backupOrigin, backupOriginalCase string, backupZone, rootZone *zone.Zone, rewriteRDATALabels bool) ([]dns.RR, bool, []WithheldRecord) {
	chain, toRoot, loops := overrideChain(cname, backupOrigin, backupZone, rootZone)
	switch {
	case loops:
		return nil, true, nil
	case toRoot != nil:
		return collapseBackupResult(rootZone.CollapseCNAMEForBackup(toRoot, qtype), qname, rootZone, backupOriginalCase, rewriteRDATALabels)
	}
	tail := chain[len(chain)-1].Clone()
	tail.Header().Name = qname
	for _, rr := range chain {
		tail.Header().TTL = min(tail.Header().TTL, rr.Header().TTL)
	}
	return []dns.RR{tail}, false, nil
}

// ResolveCNAMEFallback performs only the RFC 1034 §3.6.2 CNAME-fallback
// branch of backup-zone resolution: look up a CNAME at the rewritten root
// qname and finalize (follow in-zone chain + namespace-rewrite). Returns
// nil for CNAME qtype (the fallback is only meaningful for non-CNAME
// qtypes) or when no CNAME exists at the qname.
//
// MUST NOT panic on any input.
func ResolveCNAMEFallback(qname string, qtype uint16, backupOrigin, backupOriginalCase string, backupZone *zone.Zone, rootZone *zone.Zone, rewriteRDATALabels bool) ([]dns.RR, []WithheldRecord) {
	if rootZone == nil || qtype == dns.TypeCNAME {
		return nil, nil
	}

	qnameFold := dnsutil.LookupKey(qname)
	if cname := overrideCNAME(qnameFold, backupZone); cname != nil {
		return followOverrideCNAME(cname, qtype, backupOrigin, backupOriginalCase, backupZone, rootZone, rewriteRDATALabels)
	}
	rootQName := RewriteQName(qnameFold, backupOrigin, rootZone.Origin)
	rootRRs := rootZone.Lookup(rootQName, dns.TypeCNAME)
	if len(rootRRs) == 0 {
		return nil, nil
	}

	return finalizeBackupRRs(rootRRs, qtype, rootZone, backupOriginalCase, rewriteRDATALabels)
}

// ResolveExact performs the exact-match portion of backup-zone resolution:
// backup override lookup, root exact lookup with in-bailiwick rewrite, and
// RFC 1034 §3.6.2 CNAME fallback. Wildcard synthesis is NOT consulted.
// Returns nil when no exact match exists.
//
// MUST NOT panic on any input.
func ResolveExact(qname string, qtype uint16, backupOrigin, backupOriginalCase string, backupZone *zone.Zone, rootZone *zone.Zone, rewriteRDATALabels bool) ([]dns.RR, []WithheldRecord) {
	// A fully-withheld exact match (empty records, non-empty withheld) is an
	// existing-name NODATA and MUST NOT fall through to the CNAME fallback.
	if rrs, withheld := ResolveExactNoCNAME(qname, qtype, backupOrigin, backupOriginalCase, backupZone, rootZone, rewriteRDATALabels); len(rrs) > 0 || len(withheld) > 0 {
		return rrs, withheld
	}
	return ResolveCNAMEFallback(qname, qtype, backupOrigin, backupOriginalCase, backupZone, rootZone, rewriteRDATALabels)
}

// ResolveWildcard performs the wildcard-synthesis portion of backup-zone
// resolution. As with exact names, an override in backupZone (which may be nil)
// replaces the root's records of that type. The second return value is the
// stored wildcard owner in the root zone or, for an override, the backup zone.
// A miss returns nil records and an empty owner. Callers use the owner as the
// rate-limit account name so a flood of distinct labels under one wildcard
// aggregates into a single account instead of one per label.
//
// MUST NOT panic on any input.
func ResolveWildcard(qname string, qtype uint16, backupOrigin, backupOriginalCase string, backupZone *zone.Zone, rootZone *zone.Zone, rewriteRDATALabels bool) ([]dns.RR, string, []WithheldRecord) {
	if rootZone == nil {
		return nil, "", nil
	}

	qnameFold := dnsutil.LookupKey(qname)
	rootQName := RewriteQName(qnameFold, backupOrigin, rootZone.Origin)
	wRRs, override, wFound := rootZone.LookupWildcardOverlay(rootQName, qtype, backupZone, qnameFold)
	if override {
		return synthesizeOverride(wRRs, qname), wRRs[0].Header().Name, nil
	}
	if wFound && len(wRRs) == 0 && qtype != dns.TypeCNAME {
		wRRs, _, _ = rootZone.LookupWildcardOverlay(rootQName, dns.TypeCNAME, backupZone, qnameFold)
	}
	if len(wRRs) == 0 {
		// wFound=true but no records of the requested type is a NODATA case.
		// We return nil here because the caller (handleBackupQuery) falls
		// through to negativeReply, which re-derives wildcard presence via
		// backupZoneHasName and sets RCODE=NOERROR
		// (NODATA) instead of NXDOMAIN. If that call chain is ever short-
		// circuited, this coupling must be revisited.
		return nil, "", nil
	}

	// wRRs are the stored wildcard RRs; their owner is the "*.<root-origin>"
	// node, taken before synthesizeWildcardRRs rewrites owners to the qname.
	rrs, withheld := synthesizeWildcardRRs(wRRs, qname, qtype, backupOrigin, backupOriginalCase, rootZone, rewriteRDATALabels)
	return rrs, wRRs[0].Header().Name, withheld
}

// synthesizeOverride copies a wildcard override set with qname as its owner. The
// records are already in the backup namespace, so nothing is rewritten or withheld.
func synthesizeOverride(rrs []dns.RR, qname string) []dns.RR {
	out := make([]dns.RR, len(rrs))
	for i, rr := range rrs {
		out[i] = rr.Clone()
		out[i].Header().Name = qname
	}
	return out
}

// synthesizeWildcardRRs is the legacy wildcard-emission tail shared by
// ResolveWildcard and ResolveWildcardCollapse: rewrite wildcard owners from
// "*.<zone>" to the rewritten root qname, preserving the on-wire case of the
// original qname's prefix, then finalize. The suffix is the lookup-fold root
// origin; finalizeBackupRRs → RewriteRR will rewrite that suffix to
// backupOriginalCase, yielding a fully case-preserving owner.
func synthesizeWildcardRRs(wRRs []dns.RR, qname string, qtype uint16, backupOrigin, backupOriginalCase string, rootZone *zone.Zone, rewriteRDATALabels bool) ([]dns.RR, []WithheldRecord) {
	// Filter the STORED wildcard records before stamping the per-query owner,
	// so a withheld record reports the zone-bounded "*.<root-origin>" node —
	// never the attacker-controlled synthesized name. The withheld owner
	// feeds the handler's log-dedup key, whose key space must stay bounded
	// by zone content under a flood of distinct labels.
	kept, withheld := FilterBackupRRs(wRRs)
	if len(kept) == 0 {
		return nil, withheld
	}

	wildcardOwner := RewriteName(qname, backupOrigin, rootZone.Origin)
	rootRRs := make([]dns.RR, len(kept))
	for i, rr := range kept {
		cp := rr.Clone()
		cp.Header().Name = wildcardOwner
		rootRRs[i] = cp
	}

	// Chain-terminal records withheld here carry their real stored owners
	// (FollowCNAME walks actual zone nodes), so they are zone-bounded too.
	rrs, more := finalizeBackupRRs(rootRRs, qtype, rootZone, backupOriginalCase, rewriteRDATALabels)
	return rrs, append(withheld, more...)
}

// ResolveExactCollapse mirrors ResolveExactNoCNAME under the unified collapse
// rule. For every qtype except CNAME an exact hit involves no chain, so the
// behavior is identical to ResolveExactNoCNAME (nodata is always false on
// that path). For a direct CNAME-type query the stored CNAME is never
// emitted: the chain is chased and collapsed, yielding either the
// synthesized tail CNAME or NODATA.
//
// The returned nodata=true (with zero records) means the chain ended in-zone
// without an answer; the caller MUST short-circuit to a negative reply
// instead of consulting later stages, because the queried name exists.
//
// MUST NOT panic on any input.
func ResolveExactCollapse(qname string, qtype uint16, backupOrigin, backupOriginalCase string, backupZone *zone.Zone, rootZone *zone.Zone, rewriteRDATALabels bool) ([]dns.RR, bool, []WithheldRecord) {
	if rootZone == nil {
		return nil, false, nil
	}
	if qtype != dns.TypeCNAME {
		rrs, withheld := ResolveExactNoCNAME(qname, qtype, backupOrigin, backupOriginalCase, backupZone, rootZone, rewriteRDATALabels)
		return rrs, false, withheld
	}
	return collapseChainAt(qname, qtype, backupOrigin, backupOriginalCase, backupZone, rootZone, rewriteRDATALabels)
}

// ResolveCNAMEFallbackCollapse mirrors ResolveCNAMEFallback under the unified
// collapse rule: the chain found at the rewritten qname is consumed instead
// of emitted. See ResolveExactCollapse for the nodata contract.
//
// MUST NOT panic on any input.
func ResolveCNAMEFallbackCollapse(qname string, qtype uint16, backupOrigin, backupOriginalCase string, backupZone *zone.Zone, rootZone *zone.Zone, rewriteRDATALabels bool) ([]dns.RR, bool, []WithheldRecord) {
	if rootZone == nil || qtype == dns.TypeCNAME {
		return nil, false, nil
	}
	return collapseChainAt(qname, qtype, backupOrigin, backupOriginalCase, backupZone, rootZone, rewriteRDATALabels)
}

// collapseChainAt is the chase pipeline shared by ResolveExactCollapse and
// ResolveCNAMEFallbackCollapse: fold the qname, rewrite it into the root
// namespace, look up the CNAME RRset there, and collapse the chain. Returns
// (nil, false, nil) when no CNAME exists at the rewritten name (stage miss).
func collapseChainAt(qname string, qtype uint16, backupOrigin, backupOriginalCase string, backupZone *zone.Zone, rootZone *zone.Zone, rewriteRDATALabels bool) ([]dns.RR, bool, []WithheldRecord) {
	qnameFold := dnsutil.LookupKey(qname)
	if cname := overrideCNAME(qnameFold, backupZone); cname != nil {
		return collapseOverrideCNAME(cname, qname, qtype, backupOrigin, backupOriginalCase, backupZone, rootZone, rewriteRDATALabels)
	}
	rootQName := RewriteQName(qnameFold, backupOrigin, rootZone.Origin)
	initial := rootZone.Lookup(rootQName, dns.TypeCNAME)
	if len(initial) == 0 {
		return nil, false, nil
	}
	return collapseBackupResult(rootZone.CollapseCNAMEForBackup(initial, qtype), qname, rootZone, backupOriginalCase, rewriteRDATALabels)
}

// ResolveWildcardCollapse mirrors ResolveWildcard under the unified collapse
// rule. A wildcard hit of the requested qtype involves no chain and emits the
// same answer as ResolveWildcard (both call synthesizeWildcardRRs); a
// wildcard CNAME start is chased and collapsed. The stored wildcard slice is
// fed to the chase raw — the collapse only consumes RDATA and TTL, so the
// owner pre-copy of the legacy path would be wasted. See ResolveExactCollapse
// for the nodata contract.
//
// MUST NOT panic on any input.
// The third return value is the stored wildcard owner, or an empty string
// when no wildcard produced records. It is used by
// the caller as the rate-limit account name to aggregate wildcard floods (see
// ResolveWildcard). It is set for both the direct wildcard-qtype hit and the
// wildcard-CNAME-chain outcome, since both emit wildcard-synthesized answers.
func ResolveWildcardCollapse(qname string, qtype uint16, backupOrigin, backupOriginalCase string, backupZone *zone.Zone, rootZone *zone.Zone, rewriteRDATALabels bool) ([]dns.RR, bool, string, []WithheldRecord) {
	if rootZone == nil {
		return nil, false, "", nil
	}

	qnameFold := dnsutil.LookupKey(qname)
	rootQName := RewriteQName(qnameFold, backupOrigin, rootZone.Origin)

	if qtype != dns.TypeCNAME {
		wRRs, override, _ := rootZone.LookupWildcardOverlay(rootQName, qtype, backupZone, qnameFold)
		if override {
			return synthesizeOverride(wRRs, qname), false, wRRs[0].Header().Name, nil
		}
		if len(wRRs) > 0 {
			rrs, withheld := synthesizeWildcardRRs(wRRs, qname, qtype, backupOrigin, backupOriginalCase, rootZone, rewriteRDATALabels)
			return rrs, false, wRRs[0].Header().Name, withheld
		}
	}

	wCNAMEs, _, _ := rootZone.LookupWildcardOverlay(rootQName, dns.TypeCNAME, backupZone, qnameFold)
	if len(wCNAMEs) == 0 {
		return nil, false, "", nil
	}
	rrs, nodata, withheld := collapseBackupResult(rootZone.CollapseCNAMEForBackup(wCNAMEs, qtype), qname, rootZone, backupOriginalCase, rewriteRDATALabels)
	return rrs, nodata, wCNAMEs[0].Header().Name, withheld
}

// collapseBackupResult assembles the backup-namespace response for a collapse
// chase outcome (the single three-outcome assembly shared by the collapse
// entry points above):
//
//   - Records: exactly one clone per terminal record; the owner (the
//     backup-namespace on-wire qname) and chain-minimum TTL are written on
//     the copy, and the RDATA name fields receive the same rewrite RewriteRR
//     applies (rewriteRDATANames primitive).
//   - Tail: one synthesized CNAME whose target gets the stored-CNAME-target
//     treatment — label-anywhere when rewriteRDATALabels, in-bailiwick rule
//     otherwise.
//   - NoData: (nil, true, nil).
//
// Terminal records pass through FilterBackupRRs first (fail-closed rule);
// when the filter empties a non-empty terminal set, the name existed in root
// but every record was withheld, so nodata is true (existing-name NODATA,
// never NXDOMAIN or SERVFAIL).
func collapseBackupResult(res zone.CollapseResult, qname string, rootZone *zone.Zone, backupOriginalCase string, rewriteRDATALabels bool) ([]dns.RR, bool, []WithheldRecord) {
	switch res.Outcome {
	case zone.CollapseRecords:
		kept, withheld := FilterBackupRRs(res.RRs)
		if len(kept) == 0 {
			return nil, true, withheld
		}
		out := make([]dns.RR, len(kept))
		for i, rr := range kept {
			cp := rr.Clone()
			cp.Header().Name = qname
			cp.Header().TTL = res.MinTTL
			rewriteRDATANames(cp, rootZone.Origin, backupOriginalCase, rewriteRDATALabels)
			out[i] = cp
		}
		return out, false, withheld
	case zone.CollapseTail:
		synth := &dns.CNAME{
			Hdr:   dns.Header{Name: qname, Class: dns.ClassINET, TTL: res.MinTTL},
			CNAME: rdata.CNAME{Target: res.Target},
		}
		rewriteRDATANames(synth, rootZone.Origin, backupOriginalCase, rewriteRDATALabels)
		return []dns.RR{synth}, false, nil
	default: // zone.CollapseNoData
		return nil, true, nil
	}
}

// finalizeBackupRRs applies in-zone CNAME following (RFC 1034 §3.6.2),
// withholds uncovered name-bearing records (FilterBackupRRs, fail-closed
// rule), and then rewrites the kept records from the root namespace to the
// backup namespace. Empty kept with non-empty withheld means the name/type
// existed in root but every record was withheld (existing-name NODATA).
//
// backupOriginalCase MUST be the operator-authored YAML case for the backup
// origin (FQDN with trailing dot); forwarded to RewriteRR as the on-wire
// backup origin.
func finalizeBackupRRs(rootRRs []dns.RR, qtype uint16, rootZone *zone.Zone, backupOriginalCase string, rewriteRDATALabels bool) ([]dns.RR, []WithheldRecord) {
	if len(rootRRs) > 0 && qtype != dns.TypeCNAME {
		if _, ok := rootRRs[len(rootRRs)-1].(*dns.CNAME); ok {
			rootRRs = rootZone.FollowCNAMEForBackup(rootRRs, qtype)
		}
	}
	kept, withheld := FilterBackupRRs(rootRRs)
	result := make([]dns.RR, 0, len(kept))
	for _, rr := range kept {
		result = append(result, RewriteRR(rr, rootZone.Origin, backupOriginalCase, rewriteRDATALabels))
	}
	return result, withheld
}
