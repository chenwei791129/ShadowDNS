package prunebackup

import (
	"bytes"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"codeberg.org/miekg/dns"
	"go.uber.org/zap"

	"github.com/chenwei791129/ShadowDNS/internal/alias"
	"github.com/chenwei791129/ShadowDNS/internal/dnsutil"
	"github.com/chenwei791129/ShadowDNS/internal/zone"
)

// Deletion describes one RR flagged for removal by the diff engine.
// Owner/Type/Rdata are in presentation form so the dry-run printer can emit
// them directly; File + StartLine + EndLine drive the line-based writer.
type Deletion struct {
	File      string
	StartLine int
	EndLine   int
	Owner     string
	Type      string
	Rdata     string
}

// Plan captures the full outcome of analysing one (view, backup origin) pair.
// Files holds only the backup zone physical files whose contents actually
// change; files with zero deletions are absent so the apply stage skips them.
type Plan struct {
	View      string
	Deletions []Deletion
	Files     map[string][]byte

	// KeptShared lists the files in which redundant records are kept because
	// other zones read them too.
	KeptShared []string
}

// PlanPair computes the prune plan for one backup-root pair. It reads the
// backup tree (with $include expansion), reads the root tree, diffs RRSet by
// RRSet under the rewriting rule, and produces per-file pruned contents for
// any file that actually changes.
//
// baseDir is the named.conf `directory` option used for resolving relative
// paths at the top-level mainPath entry only; nested $INCLUDE paths resolve
// against the directory of the file containing them, matching the runtime.
//
// rootFile may be empty to signal root-less mode: PlanPair skips loading any
// root zone and drives every (owner, rtype) RRSet through classifyWithoutRoot.
// In root-less mode, non-overridable types still plan for deletion, but
// overridable records are unconditionally retained because
// byte-equality against root cannot be evaluated. Use this when the caller
// has no root zone for this view (a topology-driven choice, not a config
// error). The caller is responsible for emitting the user-facing INFO log
// announcing root-less mode; PlanPair itself stays log-quiet for root-less.
//
// rewriteRDATALabels is the alias group's rewrite_rdata_labels setting.
//
// origins has the origins of all zones in the view, in lookup-fold form.
//
// uses tells which files other zones read as well. Records in a file that a
// non-backup zone reads are kept. In a file shared only by backup zones, records
// of types no backup zone serves are still deleted, but overridable ones, address
// and CNAME records and NS are kept: they were judged by this pair's root and
// origin only.
func PlanPair(
	backupFile, rootFile string,
	viewName, backupOrigin, rootOrigin, baseDir string,
	origins map[string]bool,
	uses FileUses,
	rewriteRDATALabels bool,
	logger *zap.Logger,
) (*Plan, error) {
	if logger == nil {
		logger = zap.NewNop()
	}
	canonBackup := dnsutil.LookupKey(backupOrigin)

	backupFiles, backupMerged, err := loadZoneTree(backupFile, canonBackup, baseDir, 0)
	if err != nil {
		return nil, fmt.Errorf("loading backup zone %q: %w", backupFile, err)
	}

	rootless := rootFile == ""
	var (
		canonRoot string
		rootFiles []loadedFile
		rootIdx   rrsetIndex

		overridesHost func(owner string) bool
	)
	if !rootless {
		canonRoot = dnsutil.LookupKey(rootOrigin)
		var rootMerged []sourcedRR
		rootFiles, rootMerged, err = loadZoneTree(rootFile, canonRoot, baseDir, 0)
		if err != nil {
			return nil, fmt.Errorf("loading root zone %q: %w", rootFile, err)
		}
		rootRRs := make([]dns.RR, len(rootMerged))
		for i, s := range rootMerged {
			rootRRs[i] = s.RR
		}
		rootIdx = buildRRSetIndex(rootRRs)

		// Decide like the server does when it loads the backup zone.
		backupZone, rootZone := &zone.Zone{Origin: canonBackup}, &zone.Zone{Origin: canonRoot}
		for _, s := range backupMerged {
			backupZone.AddRR(s.RR)
		}
		for _, rr := range rootRRs {
			rootZone.AddRR(rr)
		}
		overridesHost = alias.DiffersFromRoot(backupZone, rootZone, origins, canonBackup, rewriteRDATALabels)
	}

	type groupKey struct {
		Owner string
		Rtype uint16
	}
	groups := map[groupKey][]sourcedRR{}
	for _, s := range backupMerged {
		k := groupKey{
			Owner: dnsutil.LookupKey(s.RR.Header().Name),
			Rtype: dns.RRToType(s.RR),
		}
		groups[k] = append(groups[k], s)
	}

	plan := &Plan{
		View:  viewName,
		Files: map[string][]byte{},
	}
	deleteByFile := map[string][]LineRange{}
	type fileLine struct {
		file string
		line int
	}
	deleted := map[fileLine]bool{}

	usesByPath := make(map[string]fileUse, len(backupFiles))
	for _, f := range backupFiles {
		usesByPath[f.Path] = uses[resolvePath(f.Path)]
	}
	kept := map[string]bool{}
	// Records from $GENERATE lines are not compared, so the RRSets of these types
	// may be larger than they look, on either side.
	generated := generatedTypes(slices.Concat(backupFiles, rootFiles))
	if generated[dns.TypeA] || generated[dns.TypeAAAA] || generated[dns.TypeCNAME] {
		generated[dns.TypeA], generated[dns.TypeAAAA], generated[dns.TypeCNAME] = true, true, true
	}

	keys := make([]groupKey, 0, len(groups))
	for k := range groups {
		keys = append(keys, k)
	}
	slices.SortFunc(keys, func(a, b groupKey) int {
		if a.Owner != b.Owner {
			return strings.Compare(a.Owner, b.Owner)
		}
		return int(a.Rtype) - int(b.Rtype)
	})

	for _, k := range keys {
		srrs := groups[k]

		var d decision
		if rootless {
			d = classifyWithoutRoot(k.Owner, k.Rtype, canonBackup)
		} else {
			rrsetBackup := make([]dns.RR, len(srrs))
			for i, s := range srrs {
				rrsetBackup[i] = s.RR
			}
			rewrittenOwner := alias.RewriteQName(k.Owner, canonBackup, canonRoot)
			rootRRSet := rootIdx[rrsetKey{Owner: rewrittenOwner, Rtype: k.Rtype}]
			// Compare with what the server would answer from the root after the
			// deletion: it rewrites names in root records, but not in overrides.
			answers := make([]dns.RR, len(rootRRSet))
			for i, rr := range rootRRSet {
				answers[i] = alias.RewriteRR(rr, canonRoot, canonBackup, rewriteRDATALabels)
			}
			d = classify(rrsetBackup, answers, k.Owner, k.Rtype, canonBackup)
		}
		isHost := dnsutil.IsHostType(k.Rtype)
		if d != decisionDelete || isHost && !rootless && !overridable(k.Owner, k.Rtype) && overridesHost(k.Owner) {
			continue
		}
		// A CNAME hides the root's records of all types, not the backup zone's own.
		if !isHost && overridable(k.Owner, k.Rtype) && (generated[dns.TypeCNAME] || len(groups[groupKey{Owner: k.Owner, Rtype: dns.TypeCNAME}]) > 0) {
			continue
		}
		// Another zone that reads the file may have a different root to compare
		// with, or be the one whose apex the NS records belong to. An overridable
		// RRSet replaces the root's as a whole, so it is kept in all of its files.
		canOverride := isHost || overridable(k.Owner, k.Rtype)
		together := srrs
		if isHost { // these types replace the root's together
			together = slices.Concat(
				groups[groupKey{Owner: k.Owner, Rtype: dns.TypeA}],
				groups[groupKey{Owner: k.Owner, Rtype: dns.TypeAAAA}],
				groups[groupKey{Owner: k.Owner, Rtype: dns.TypeCNAME}])
		}
		// A generated name of any type can end the search for a wildcard, so it is
		// unknown where names that the root zone lacks lead without their records.
		missingInRoot := isHost && !rootless && !slices.ContainsFunc([]uint16{dns.TypeA, dns.TypeAAAA, dns.TypeCNAME}, func(rtype uint16) bool {
			return len(rootIdx[rrsetKey{Owner: alias.RewriteQName(k.Owner, canonBackup, canonRoot), Rtype: rtype}]) > 0
		})
		keepRRSet := (canOverride && generated[k.Rtype]) || (missingInRoot && len(generated) > 0) || (canOverride || k.Rtype == dns.TypeNS) && slices.ContainsFunc(together, func(s sourcedRR) bool {
			return usesByPath[s.File].zones > 1
		})
		for _, s := range srrs {
			use := usesByPath[s.File]
			if keepRRSet || use.nonBackup || (use.underscore && k.Rtype == dns.TypeCNAME) {
				kept[s.File] = true
				continue
			}
			line := fileLine{s.File, s.StartLine}
			if deleted[line] { // the zone reads the file below another origin too
				continue
			}
			deleted[line] = true
			plan.Deletions = append(plan.Deletions, Deletion{
				File:      s.File,
				StartLine: s.StartLine,
				EndLine:   s.EndLine,
				Owner:     s.RR.Header().Name,
				Type:      dns.TypeToString[k.Rtype],
				Rdata:     s.RR.Data().String(),
			})
			deleteByFile[s.File] = append(deleteByFile[s.File], LineRange{Start: s.StartLine, End: s.EndLine})
		}
	}

	for _, f := range backupFiles {
		// Private files holding the rest of a kept RRSet are not listed.
		if kept[f.Path] && usesByPath[f.Path].zones > 1 {
			plan.KeptShared = append(plan.KeptShared, resolvePath(f.Path))
		}
	}

	// A retained record that inherits its owner from a deleted line would end up
	// under whatever name precedes it in the rewritten file.
	for _, s := range backupMerged {
		if !deleted[fileLine{s.File, s.StartLine}] && deleted[fileLine{s.File, s.OwnerLine}] {
			return nil, fmt.Errorf("prunebackup: %s:%d: record to keep omits its owner %s, which is on line %d to be deleted; write the owner out",
				s.File, s.StartLine, s.RR.Header().Name, s.OwnerLine)
		}
	}

	// Walk every file (including zero-deletion ones) so pruneFile's
	// $GENERATE INFO log fires for operator review. Only files with at
	// least one RR deletion contribute to plan.Files — blank/comment-only
	// stripping is incidental to RR deletion, not a standalone reason to
	// rewrite a file.
	for _, f := range backupFiles {
		ranges := deleteByFile[f.Path]
		pruned := pruneFile(f.Lines, ranges, logger, f.Path)

		if len(ranges) == 0 {
			continue
		}
		newContent := joinLines(pruned, endsWithNewline(f.Raw))
		if !bytes.Equal(f.Raw, newContent) {
			plan.Files[f.Path] = newContent
		}
	}

	return plan, nil
}

func joinLines(lines []string, addTrailingNewline bool) []byte {
	var buf bytes.Buffer
	for i, l := range lines {
		buf.WriteString(l)
		if i < len(lines)-1 {
			buf.WriteByte('\n')
		}
	}
	if addTrailingNewline && len(lines) > 0 {
		buf.WriteByte('\n')
	}
	return buf.Bytes()
}

func endsWithNewline(data []byte) bool {
	return len(data) > 0 && data[len(data)-1] == '\n'
}

// generatedTypes returns the record types that $GENERATE lines in files create.
func generatedTypes(files []loadedFile) map[uint16]bool {
	types := map[uint16]bool{}
	for _, f := range files {
		for _, lx := range f.Lexemes {
			if lx.Kind != kindDirective || lx.DirectiveName != directiveGenerate {
				continue
			}
			line := lx.RawLines[0]
			if i := findUnquotedSemicolon(line); i >= 0 {
				line = line[:i]
			}
			// $GENERATE range owner [ttl] [class] type rdata
			fields := strings.Fields(line)
			for _, field := range fields[min(3, len(fields)):] {
				if rrtype, ok := parseType(field); ok {
					types[rrtype] = true
					break
				}
			}
		}
	}
	return types
}

// parseType reads a record type by name or in the generic form TYPE16 (RFC 3597).
func parseType(s string) (uint16, bool) {
	s = strings.ToUpper(s)
	if rrtype, ok := dns.StringToType[s]; ok {
		return rrtype, true
	}
	if digits, ok := strings.CutPrefix(s, "TYPE"); ok {
		n, err := strconv.ParseUint(digits, 10, 16)
		return uint16(n), err == nil
	}
	return 0, false
}
