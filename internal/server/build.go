package server

import (
	"fmt"
	"maps"
	"slices"

	"go.uber.org/zap"

	"github.com/chenwei791129/ShadowDNS/internal/alias"
	"github.com/chenwei791129/ShadowDNS/internal/config"
	"github.com/chenwei791129/ShadowDNS/internal/dnsutil"
	"github.com/chenwei791129/ShadowDNS/internal/transfer"
	"github.com/chenwei791129/ShadowDNS/internal/view"
	"github.com/chenwei791129/ShadowDNS/internal/zone"
)

// BuildSummary reports how many zones were reused vs re-parsed during a
// BuildState call. Used by the caller to emit reload diff log entries.
type BuildSummary struct {
	Reused   int
	Reparsed int
}

// BuildState assembles a ServerState from parsed configuration. When prev is
// non-nil and mode is not VerifyModeNone, unchanged zones (same fingerprint)
// reuse their existing *zone.Zone pointer rather than re-parsing from disk.
//
// aliasFlags is the per-backup-origin rewrite_rdata_labels lookup; pass nil
// (or an empty map) when no alias group declares the flag, in which case all
// backup zones use the default in-bailiwick suffix-only rewrite.
//
// collapseFlags is the per-root-origin collapse_cname_chain lookup; pass nil
// (or an empty map) when no alias group declares the flag, in which case
// CNAME chains are emitted unchanged everywhere.
//
// backupOriginalCase maps the lookup-fold backup origin to the operator-
// authored original case used when emitting on-wire names; pass nil to fall
// back to the lookup-fold form (loses YAML case for that backup).
func BuildState(
	cfg *config.Config,
	aliases config.AliasMap,
	aliasFlags config.AliasFlags,
	collapseFlags config.CollapseFlags,
	backupOriginalCase map[string]string,
	prev *ServerState,
	mode VerifyMode,
	country *view.CountryDB,
	asn *view.ASNDB,
	logger *zap.Logger,
) (ServerState, BuildSummary, error) {
	rootZones := make(map[string]map[string]*zone.Zone)
	backupZones := make(map[string]map[string]*zone.Zone)
	zoneOrigins := make(map[string][]string)
	fingerprints := make(map[string]map[string]zoneFingerprint)
	viewRuleSets := make([]view.NamedRuleSet, 0, len(cfg.Views))
	includes := &includeFingerprints{mode: mode, byPath: make(map[string]*includeFingerprint)}
	var summary BuildSummary

	for _, v := range cfg.Views {
		viewRuleSets = append(viewRuleSets, view.NamedRuleSet{
			Name:  v.Name,
			Rules: v.MatchClients,
		})

		rootZones[v.Name] = make(map[string]*zone.Zone)
		backupZones[v.Name] = make(map[string]*zone.Zone)
		fingerprints[v.Name] = make(map[string]zoneFingerprint)
		seenOrigins := make([]string, 0, len(v.Zones))
		seenSet := make(map[string]bool, len(v.Zones))

		// A CNAME can lead from a backup zone into a more specific zone, so a backup
		// zone is also loaded again if one below it was added or removed.
		origins := alias.Origins(v.Zones, aliases)
		var changedOrigins []string
		if prev != nil {
			added := maps.Clone(origins)
			for _, origin := range prev.ZoneOrigins[v.Name] {
				if !origins[origin] {
					changedOrigins = append(changedOrigins, origin)
				}
				delete(added, origin)
			}
			changedOrigins = slices.AppendSeq(changedOrigins, maps.Keys(added))
		}

		// Backup zones are compared with their root zone, so root zones come first.
		zones := make([]config.Zone, 0, len(v.Zones))
		for _, wantBackup := range []bool{false, true} {
			for _, z := range v.Zones {
				if _, isBackup := aliases[z.Name+"."]; isBackup == wantBackup {
					zones = append(zones, z)
				}
			}
		}

		for _, z := range zones {
			origin := z.Name + "."

			rootZone := rootZones[v.Name][aliases[origin]]
			rewriteRDATALabels := aliasFlags[origin]
			zonePrev := prev
			if _, isBackup := aliases[origin]; isBackup && slices.ContainsFunc(changedOrigins, func(o string) bool { return dnsutil.IsInZone(o, origin) }) {
				zonePrev = nil
			}
			parsed, fp, reused, err := loadZone(z, origin, zonePrev, v.Name, mode, includes, aliases, rootZone, rewriteRDATALabels, logger)
			if err != nil {
				return ServerState{}, BuildSummary{}, fmt.Errorf("view %q zone %q: %w", v.Name, z.Name, err)
			}

			if reused {
				summary.Reused++
			} else {
				summary.Reparsed++
				backupOrigin := backupOriginalCase[origin]
				if backupOrigin == "" {
					backupOrigin = origin
				}
				differs := alias.DiffersFromRoot(parsed, rootZone, origins, backupOrigin, rewriteRDATALabels)
				zone.Classify(parsed, aliases, differs, logger)
			}

			switch parsed.Role {
			case zone.RoleBackupOverride:
				backupZones[v.Name][origin] = parsed
			default:
				// A root zone with no apex SOA can never be served (responses
				// and AXFR both require the SOA). Reject it as a load error so
				// the invalid zone never becomes servable; on reload the
				// existing fail-soft model retains the prior state.
				if parsed.SOA == nil {
					return ServerState{}, BuildSummary{}, fmt.Errorf("view %q zone %q: root zone has no apex SOA record", v.Name, origin)
				}
				rootZones[v.Name][origin] = parsed
			}
			fingerprints[v.Name][origin] = fp

			seenOrigins = append(seenOrigins, origin)
			seenSet[origin] = true
		}

		// Aliased backups declared in the config aliases section but missing from
		// master.zones still need an origin entry so Detect() can match them.
		for backup, root := range aliases {
			if _, ok := rootZones[v.Name][root]; !ok {
				continue
			}
			if _, ok := backupZones[v.Name][backup]; ok {
				continue
			}
			if !seenSet[backup] {
				seenOrigins = append(seenOrigins, backup)
				seenSet[backup] = true
			}
		}

		zoneOrigins[v.Name] = seenOrigins
	}

	// Enumerate the host's own addresses and attached networks for the
	// localhost/localnets built-in ACLs. Re-enumerated on every build so the
	// sets track interface changes across reloads. On failure, log and continue
	// with empty sets (localhost/localnets then match nothing — fail-closed).
	localhostNets, localnetsNets, lerr := view.LocalInterfaceNets()
	if lerr != nil {
		logger.Sugar().Warnw("could not enumerate local interfaces; localhost/localnets match-clients will match nothing",
			"error", lerr)
	}

	matcher := &view.Matcher{
		Views:         viewRuleSets,
		Country:       country,
		ASN:           asn,
		LocalhostNets: localhostNets,
		LocalnetsNets: localnetsNets,
	}

	acl, err := transfer.NewACL(cfg.Options.AllowTransfer)
	if err != nil {
		return ServerState{}, BuildSummary{}, fmt.Errorf("building allow-transfer ACL: %w", err)
	}

	return ServerState{
		Matcher:            matcher,
		Aliases:            aliases,
		AliasFlags:         aliasFlags,
		CollapseFlags:      collapseFlags,
		BackupOriginalCase: backupOriginalCase,
		RootZones:          rootZones,
		BackupZones:        backupZones,
		ZoneOrigins:        zoneOrigins,
		AllowTransferACL:   acl,
		Fingerprints:       fingerprints,
	}, summary, nil
}

// loadZone returns the *zone.Zone for the given zone config entry. When the
// zone file and all its includes match their fingerprints in prev and mode
// allows reuse, loadZone returns the existing pointer without re-parsing the
// file. Otherwise the zone file is parsed from disk.
//
// rootZone is the root zone of a backup zone, or nil. A backup zone is reused only
// if rootZone and rewriteRDATALabels are the same as before too, because they decide
// which of its records are kept.
//
// The returned zoneFingerprint is always the freshly-computed one for the
// current file on disk (or a zero value for VerifyModeNone).
// The returned bool is true when the zone pointer was reused from prev,
// false when the zone was parsed from disk.
func loadZone(
	z config.Zone,
	origin string,
	prev *ServerState,
	viewName string,
	mode VerifyMode,
	includes *includeFingerprints,
	aliases config.AliasMap,
	rootZone *zone.Zone,
	rewriteRDATALabels bool,
	logger *zap.Logger,
) (*zone.Zone, zoneFingerprint, bool, error) {
	fp, err := computeFingerprint(z.File, mode)
	if err != nil {
		return nil, zoneFingerprint{}, false, fmt.Errorf("fingerprint %q: %w", z.File, err)
	}

	if prev != nil && mode != VerifyModeNone {
		// Classify produces a different role or different records if the zone became
		// or stopped being a backup zone, or if what it is compared with changed.
		prevIsBackup := prev.BackupZones[viewName][origin] != nil
		_, nowIsBackup := aliases[origin]
		sameBasis := !nowIsBackup ||
			prev.RootZones[viewName][prev.Aliases[origin]] == rootZone && prev.AliasFlags[origin] == rewriteRDATALabels
		if prevIsBackup == nowIsBackup && sameBasis {
			if prevFPs, ok := prev.Fingerprints[viewName]; ok {
				if prevFP, ok := prevFPs[origin]; ok {
					prevZone := prev.RootZones[viewName][origin]
					if prevZone == nil {
						prevZone = prev.BackupZones[viewName][origin]
					}
					// Relative $INCLUDE paths depend on the zone file's location.
					if prevZone != nil && (len(prevFP.includes) == 0 || prevZone.Path == z.File) && !fp.changed(prevFP, mode) && !includes.changed(prevFP.includes) {
						fp.includes = prevFP.includes
						return prevZone, fp, true, nil
					}
				}
			}
		}
	}

	// Fingerprint each included file before it is read, like the zone file above:
	// a change made while parsing is then detected by the next reload.
	var onInclude func(string) error
	if mode != VerifyModeNone {
		onInclude = func(path string) error {
			inc, err := includes.get(path)
			if err == nil {
				fp.includes = append(fp.includes, inc)
			}
			return err
		}
	}
	parsed, err := zone.ParseFileIncludes(z.File, origin, onInclude, logger)
	if err != nil {
		return nil, zoneFingerprint{}, false, err
	}
	return parsed, fp, false, nil
}
