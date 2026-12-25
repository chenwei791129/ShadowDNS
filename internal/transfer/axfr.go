package transfer

import (
	"fmt"
	"maps"
	"slices"

	"codeberg.org/miekg/dns"
	"go.uber.org/zap"

	"github.com/chenwei791129/ShadowDNS/internal/alias"
	"github.com/chenwei791129/ShadowDNS/internal/dnsutil"
	"github.com/chenwei791129/ShadowDNS/internal/zone"
)

// HandleAXFR is the entry point for AXFR (and IXFR-fallback) queries.
//
// Rules:
//   - AXFR over UDP → REFUSED (RFC 5936 §2.1)
//   - z == nil → REFUSED (zone not loaded)
//   - z.SOA == nil → REFUSED (SOA-less zone; never stream a nil SOA)
//   - Otherwise streams SOA → all records → SOA over TCP
//
// MUST NOT panic on any input.
func HandleAXFR(w dnsutil.ResponseWriter, req *dns.Msg, z *zone.Zone, logger *zap.Logger) {
	// Network guard: AXFR over UDP is always REFUSED.
	if dnsutil.IsUDP(w) {
		replyRefused(w, req)
		return
	}

	// Zone guard: if the zone is not loaded, REFUSED.
	if z == nil {
		replyRefused(w, req)
		return
	}

	// SOA guard: a zone with no apex SOA cannot be transferred. Streaming a nil
	// SOA would dereference a nil pointer while packing, so refuse instead.
	if z.SOA == nil {
		replyRefused(w, req)
		return
	}

	// Collect all non-SOA records in a deterministic order.
	records := collectNonSOA(z)

	streamAXFR(w, req, z.SOA, records, logger)
}

// HandleAliasAXFR handles AXFR for a backup zone by streaming the root zone's
// records with in-bailiwick rewrite applied, substituting override
// records from the backup zone where present.
//
// rewriteRDATALabels selects between in-bailiwick suffix-only and label-anywhere
// RDATA rewriting (see alias.RewriteRR).
//
// rootZone MUST not be nil and MUST have a non-nil apex SOA; a SOA-less
// backing root zone is refused (RCODE=REFUSED). backupZone MAY be nil (alias
// declared without its own .fwd file).
//
// Case contract (RFC 4343):
//   - backupOrigin MUST be the lookup-fold backup FQDN; used to derive the
//     override-map key against backupZone.Records (which is lookup-fold).
//   - backupOriginalCase MUST be the operator-authored YAML case for the same
//     backup origin; used for on-wire owner / RDATA rewriting via BackupSOA
//     and RewriteRR. Pass backupOrigin verbatim when no case-preserving form
//     is available.
//
// MUST NOT panic on any input.
func HandleAliasAXFR(w dnsutil.ResponseWriter, req *dns.Msg, backupOrigin, backupOriginalCase string, rootZone *zone.Zone, backupZone *zone.Zone, rewriteRDATALabels bool, logger *zap.Logger) {
	// Network guard: AXFR over UDP is always REFUSED.
	if dnsutil.IsUDP(w) {
		replyRefused(w, req)
		return
	}

	// rootZone must be present.
	if rootZone == nil {
		replyRefused(w, req)
		return
	}

	// SOA guard: backup-SOA synthesis dereferences the root SOA, so a backing
	// root zone with no apex SOA cannot be transferred. Refuse instead of
	// crashing (BackupSOA would nil-dereference on a nil source SOA).
	if rootZone.SOA == nil {
		replyRefused(w, req)
		return
	}

	// Build the backup SOA in operator case so AXFR consumers see the same
	// on-wire case as query responses.
	soa := alias.BackupSOA(rootZone.SOA, rootZone.Origin, backupOriginalCase)

	// Walk root zone records deterministically (sorted by owner, then by type).
	// Skip root SOA; emit override or rewritten records, withholding uncovered
	// name-bearing types (fail-closed rule, same as the query path).
	records, withheld, skipped := buildAliasRecords(rootZone, backupZone, rootZone.Origin, backupOrigin, backupOriginalCase, rewriteRDATALabels)
	if logger == nil {
		logger = zap.NewNop()
	}
	sugar := logger.Sugar()
	for _, wr := range withheld {
		sugar.Warnw("withheld uncovered name-bearing record from alias AXFR",
			wr.LogArgs(backupOrigin, dnsutil.LookupKey(wr.Owner))...)
	}

	for _, rr := range skipped {
		sugar.Warnw("left backup override out of AXFR: the root zone has a CNAME at the same name",
			"backup", backupOrigin, "owner", rr.Header().Name, "type", dns.TypeToString[dns.RRToType(rr)])
	}

	streamAXFR(w, req, soa, records, logger)
}

// buildAliasRecords produces the non-SOA record list for a backup-zone AXFR:
// rewritten covered records, unchanged no-name records, and — per the
// fail-closed rule shared with the query path — no uncovered name-bearing
// records; those are returned in withheld for the caller to log. skipped holds
// one record of each override set that conflicts with a root CNAME.
//
// backupOrigin is the lookup-fold backup FQDN (used to key the override map);
// backupOriginalCase is the operator-authored case (used for on-wire emission).
func buildAliasRecords(rootZone, backupZone *zone.Zone, rootOrigin, backupOrigin, backupOriginalCase string, rewriteRDATALabels bool) (result []dns.RR, withheld []alias.WithheldRecord, skipped []dns.RR) {
	// Collect and sort owners for determinism.
	owners := make([]string, 0, len(rootZone.Records))
	for owner := range rootZone.Records {
		owners = append(owners, owner)
	}
	slices.Sort(owners)

	// Build a quick lookup: backupOwner+type → override records.
	// backupOwner = alias.RewriteName(rootOwner, rootOrigin, backupOrigin).
	var overrideKey = func(owner string, rrtype uint16) string {
		return owner + "\x00" + dns.TypeToString[rrtype]
	}

	overrides := make(map[string][]dns.RR)
	if backupZone != nil {
		for ownerFqdn, s := range backupZone.Records {
			s.Each(func(rrtype uint16, rrs []dns.RR) {
				k := overrideKey(ownerFqdn, rrtype)
				overrides[k] = append(overrides[k], rrs...)
			})
		}
	}

	for _, owner := range owners {
		// Translate root owner → backup owner for override lookup.
		backupOwner := alias.RewriteName(owner, rootOrigin, backupOrigin)

		// A CNAME override replaces everything the root has at this name.
		ownsHost := backupZone.OwnsHost(backupOwner)
		if ownsHost {
			k := overrideKey(backupOwner, dns.TypeCNAME)
			if ov, ok := overrides[k]; ok {
				result = append(result, ov...)
				delete(overrides, k)
				continue
			}
		}

		// Collect per-qtype RRs from the store, then sort qtypes for determinism.
		typeMap := make(map[uint16][]dns.RR)
		rootZone.Records[owner].Each(func(rrtype uint16, rrs []dns.RR) {
			typeMap[rrtype] = rrs
		})

		types := make([]uint16, 0, len(typeMap))
		for t := range typeMap {
			types = append(types, t)
		}
		slices.Sort(types)

		for _, rrtype := range types {
			// Skip the root SOA — we already sent the BackupSOA.
			if rrtype == dns.TypeSOA {
				continue
			}

			// The backup zone's host records, added below, replace all of these.
			if ownsHost && dnsutil.IsHostType(rrtype) {
				continue
			}

			// Check for backup override when the type is overridable.
			if dnsutil.OverridableTypes[rrtype] {
				k := overrideKey(backupOwner, rrtype)
				if ov, ok := overrides[k]; ok {
					// Emit override records (already in backup namespace).
					result = append(result, ov...)
					delete(overrides, k)
					continue
				}
			}

			// No override: withhold uncovered name-bearing records, then
			// rewrite the kept root records into the backup namespace.
			kept, w := alias.FilterBackupRRs(typeMap[rrtype])
			withheld = append(withheld, w...)
			for _, rr := range kept {
				result = append(result, alias.RewriteRR(rr, rootOrigin, backupOriginalCase, rewriteRDATALabels))
			}
		}
	}

	// Remaining overrides are host records or have no matching root RRSet. A name
	// with a CNAME cannot hold other records in a zone (RFC 1034 section 3.6.2),
	// so an override there is left out; a secondary could reject the whole zone.
	for _, k := range slices.Sorted(maps.Keys(overrides)) {
		ov := overrides[k]
		backupOwner := dnsutil.LookupKey(ov[0].Header().Name)
		rootOwner := alias.RewriteQName(backupOwner, backupOrigin, rootOrigin)
		if !backupZone.OwnsHost(backupOwner) && len(rootZone.Lookup(rootOwner, dns.TypeCNAME)) > 0 {
			skipped = append(skipped, ov[0])
			continue
		}
		result = append(result, ov...)
	}

	return result, withheld, skipped
}

// maxChunkLen bounds the uncompressed size of the records in one AXFR message.
// Name compression can only point into the first 16 KiB of a message, so larger
// messages save little.
const maxChunkLen = 16 << 10

// axfrMessages groups records in order between the opening and closing SOA.
// A record larger than maxChunkLen gets a message of its own.
func axfrMessages(soa *dns.SOA, records []dns.RR) [][]dns.RR {
	messages := [][]dns.RR{{soa}}
	start, size := 0, 0
	for i, rr := range records {
		n := rr.Len()
		if i > start && size+n > maxChunkLen {
			messages = append(messages, records[start:i])
			start, size = i, 0
		}
		size += n
	}
	if start < len(records) {
		messages = append(messages, records[start:])
	}
	return append(messages, []dns.RR{soa})
}

// streamAXFR sends the AXFR message sequence: SOA → records → SOA. It stops at the
// first write error. A panic while packing is recovered here so that it is logged
// as a transfer failure and never answered with a SERVFAIL mid-stream.
func streamAXFR(w dnsutil.ResponseWriter, req *dns.Msg, soa *dns.SOA, records []dns.RR, logger *zap.Logger) {
	if logger == nil {
		logger = zap.NewNop()
	}
	err := func() (err error) {
		defer func() {
			if r := recover(); r != nil {
				err = fmt.Errorf("panic during AXFR transfer: %v", r)
			}
		}()
		reply := dnsutil.Reply(req, dns.RcodeSuccess)
		reply.Authoritative = true
		for _, rrs := range axfrMessages(soa, records) {
			// The write hands the buffer back to the server, so every message
			// needs its own.
			m := reply.Copy()
			m.Data = nil
			m.Answer = rrs
			if err := w.WriteMsg(m); err != nil {
				return err
			}
		}
		return nil
	}()
	if err != nil {
		logger.Sugar().Warnw("AXFR stream error",
			"zone", soa.Hdr.Name,
			"err", err.Error(),
		)
	}
}

// collectNonSOA returns all non-SOA records from the zone in a deterministic order.
func collectNonSOA(z *zone.Zone) []dns.RR {
	owners := make([]string, 0, len(z.Records))
	for owner := range z.Records {
		owners = append(owners, owner)
	}
	slices.Sort(owners)

	var result []dns.RR
	for _, owner := range owners {
		z.Records[owner].Each(func(rrtype uint16, rrs []dns.RR) {
			if rrtype == dns.TypeSOA {
				return
			}
			result = append(result, rrs...)
		})
	}
	return result
}

// replyRefused sends an RCODE=REFUSED response.
func replyRefused(w dnsutil.ResponseWriter, req *dns.Msg) {
	_ = w.WriteMsg(dnsutil.Reply(req, dns.RcodeRefused))
}
