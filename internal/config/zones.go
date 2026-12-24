package config

import (
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"go.uber.org/zap"
)

// ---------------------------------------------------------------------------
// Constants
// ---------------------------------------------------------------------------

// ZoneTypeMaster is the only zone type supported by ShadowDNS.
const ZoneTypeMaster = "master"

// ---------------------------------------------------------------------------
// Public types
// ---------------------------------------------------------------------------

// Zone represents a single zone declaration within a view block.
type Zone struct {
	Name   string // domain name, lowercased, no trailing dot (e.g. "example.com")
	Type   string // currently always "master"
	File   string // absolute path to the zone file
	Line   int    // line number in source file where this zone block opens
	Source string // path of the file the zone was declared in
}

// View represents a single view declaration.
type View struct {
	Name         string
	MatchClients []Element
	Zones        []Zone
	Line         int
	Source       string
}

// Config is the result of loading a named.conf and its included files.
type Config struct {
	Path     string          // the named.conf path
	Options  OptionsBlock    // parsed options block
	Views    []View          // in declaration order across all included files
	QueryLog *QueryLogConfig // nil when query logging is disabled

	// ACLs is the registry of top-level `acl "<name>" { ... };` definitions,
	// keyed by acl name, each parsed into an ordered element list with the same
	// grammar as match-clients. References inside acl bodies and view
	// match-clients are resolved against this registry after all files load.
	ACLs map[string][]Element

	aclSources map[string]string // "file:line" of each ACLs entry, for errors

	// QueryLogDisabledReason is a human-readable string explaining why query
	// logging is disabled. It is non-empty only when a logging{} block was
	// present in the named.conf but resulted in a disabled state (i.e.
	// QueryLog == nil because of a specific disable condition). When QueryLog
	// is nil and QueryLogDisabledReason is empty, no logging{} block was found.
	QueryLogDisabledReason string

	loggingSource string // "file:line" of the logging{} block in effect

	// topLevelZones accumulates zones declared outside any view block during
	// loadFile, in declaration order across all included files. It is a
	// load-time scratch field only: after loadFile completes, LoadNamedConf
	// either folds these into a synthesized _default view (viewless configs) or
	// rejects them (mixed with explicit views). It is never read by consumers
	// of Config.
	topLevelZones []Zone

	// optionsSet records whether an options{} block has already been applied
	// during loadFile, so a second block (in any file) can be flagged. It is a
	// load-time scratch field only and is never read by consumers of Config.
	optionsSet bool
}

// defaultViewName is the name BIND gives the implicit view that holds top-level
// zones when no explicit view block is present. ShadowDNS synthesizes a view
// with this name for BIND-compatible viewless configurations.
const defaultViewName = "_default"

// ---------------------------------------------------------------------------
// Tiered logging classification for skipped directives. Keys are lowercase;
// callers lower-case the directive (strings.ToLower) before lookup.
// ---------------------------------------------------------------------------

// accessControlDirectives are access-control statements ShadowDNS does not
// enforce. Skipping one is logged at WARN so the operator knows the ACL is not
// applied (the migration guide documents ShadowDNS's access-control model).
var accessControlDirectives = map[string]bool{
	"allow-query":     true,
	"allow-recursion": true,
	"allow-transfer":  true,
	"allow-update":    true,
	"allow-notify":    true,
	"blackhole":       true,
}

// recursionFamilyDirectives are recursion-related statements ShadowDNS ignores
// (it is authoritative-only). Encountering one on a BIND drop-in config is
// expected, so skipping it is logged at INFO rather than WARN to avoid noise on
// blessed configs at every startup/reload.
var recursionFamilyDirectives = map[string]bool{
	"recursion":         true,
	"forwarders":        true,
	"dnssec-validation": true,
}

// securityControlDirectives are control-plane / security statements ShadowDNS
// does not implement (rndc control channels, TSIG keys, per-server config,
// statistics channels, DNSSEC trust anchors). Silently dropping one could lead
// an operator to believe a security or control feature is active when it is not,
// so skipping it is logged at WARN — louder than the DEBUG default for plain
// unrecognized directives.
var securityControlDirectives = map[string]bool{
	"controls":            true,
	"key":                 true,
	"server":              true,
	"statistics-channels": true,
	"trusted-keys":        true,
	"managed-keys":        true,
	"trust-anchors":       true,
}

// topLevelScope is the scope label used for directives/zones skipped outside any
// view block (a view's scope label is its name).
const topLevelScope = "top level"

// structuralTopLevel and structuralView are the block-introducing keywords whose
// misspelling silently drops a whole config section (a typo'd `view`/`zone`
// becomes an unrecognized directive that the skip-unknown posture quietly
// consumes). A skipped directive within one edit of one of these is almost
// certainly such a typo, so it is surfaced at WARN naming the likely intent.
var (
	structuralTopLevel = []string{"options", "include", "acl", "view", "zone", "logging"}
	structuralView     = []string{"match-clients", "zone", "rate-limit"}
)

// nearMissKeyword returns the structural keyword within edit-distance 1 of
// directive for the given scope, or "" if none. The top-level scope uses the
// top-level keyword set; any other scope (a view name) uses the view set.
func nearMissKeyword(directive, scope string) string {
	candidates := structuralView
	if scope == topLevelScope {
		candidates = structuralTopLevel
	}
	for _, kw := range candidates {
		if kw != directive && withinEditDistance1(kw, directive) {
			return kw
		}
	}
	return ""
}

// logSkippedDirective logs a skipped directive at the level dictated by the
// tiered logging strategy: a likely misspelling of a structural keyword at WARN
// (naming the suspected intent), access-control and security/control-plane
// directives at WARN (ShadowDNS does not enforce/implement them), recursion-family
// directives at INFO, everything else at DEBUG. scope names where the directive
// was skipped — "top level" or a view name.
func logSkippedDirective(logger *zap.Logger, directive, scope, path string, line int) {
	switch {
	case nearMissKeyword(directive, scope) != "":
		logger.Sugar().Warnw("unrecognized directive looks like a misspelled keyword; skipping (it will not take effect)",
			"directive", directive, "suggestion", nearMissKeyword(directive, scope), "scope", scope, "line", line, "file", path)
	case accessControlDirectives[directive]:
		logger.Sugar().Warnw("ShadowDNS does not enforce this access-control directive; skipping",
			"directive", directive, "scope", scope, "line", line, "file", path)
	case securityControlDirectives[directive]:
		logger.Sugar().Warnw("ShadowDNS does not implement this control-plane/security directive; it has no effect",
			"directive", directive, "scope", scope, "line", line, "file", path)
	case recursionFamilyDirectives[directive]:
		logger.Sugar().Infow("ignoring recursion-related directive (ShadowDNS is authoritative-only)",
			"directive", directive, "scope", scope, "line", line, "file", path)
	default:
		logger.Sugar().Debugw("skipping unrecognized directive",
			"directive", directive, "scope", scope, "line", line, "file", path)
	}
}

// withinEditDistance1 reports whether a and b differ by at most one single-edit
// operation: one insertion, deletion, substitution, or adjacent transposition
// (Damerau). It is used only to flag a skipped directive that is almost certainly
// a misspelled structural keyword (e.g. "veiw" → "view", "zoen" → "zone").
func withinEditDistance1(a, b string) bool {
	if a == b {
		return true
	}
	la, lb := len(a), len(b)
	switch {
	case la == lb:
		// Same length: at most one substitution, or one adjacent transposition.
		firstDiff, mismatches := -1, 0
		for i := 0; i < la; i++ {
			if a[i] == b[i] {
				continue
			}
			mismatches++
			switch mismatches {
			case 1:
				firstDiff = i
			case 2:
				// Accept an adjacent swap: a[firstDiff]a[i] == b[i]b[firstDiff].
				if i != firstDiff+1 || a[firstDiff] != b[i] || a[i] != b[firstDiff] {
					return false
				}
			default:
				return false
			}
		}
		return true
	case la+1 == lb:
		return isOneDeletionApart(a, b) // b has one extra byte
	case la == lb+1:
		return isOneDeletionApart(b, a) // a has one extra byte
	default:
		return false
	}
}

// isOneDeletionApart reports whether the longer string becomes short by deleting
// exactly one byte. short is the shorter of the two strings.
func isOneDeletionApart(short, long string) bool {
	i, j, skipped := 0, 0, false
	for i < len(short) && j < len(long) {
		if short[i] == long[j] {
			i++
			j++
			continue
		}
		if skipped {
			return false
		}
		skipped = true
		j++ // consume the extra byte in long
	}
	return true
}

// zoneIsSkipped reports whether a parsed zone declares an explicit type other
// than master and must therefore be dropped (not served). A zone that omits
// `type` (z.Type == "") is tolerated and kept, preserving the pre-existing
// missing-type behavior shared by in-view and top-level zones.
func zoneIsSkipped(z Zone) bool {
	return z.Type != "" && z.Type != ZoneTypeMaster
}

// logSkippedZone logs a dropped non-master zone at INFO. scope names where the
// zone was declared — "top level" or a view name — using the same `scope` field
// as logSkippedDirective so log queries are uniform across both.
func logSkippedZone(logger *zap.Logger, z Zone, scope, path string) {
	logger.Sugar().Infow("skipping zone with unsupported type (only 'master' is served)",
		"zone", z.Name, "type", z.Type, "scope", scope, "line", z.Line, "file", path)
}

// ---------------------------------------------------------------------------
// LoadNamedConf
// ---------------------------------------------------------------------------

// LoadNamedConf reads `path`, follows `include "..."` directives, parses the
// options block plus every view/zone declaration. The returned Views preserve
// declaration order across files.
//
// include paths are resolved relative to the file containing the include.
//
// logger MUST NOT be nil; the caller passes zap.NewNop() if needed.
//
// MUST NOT panic on any input.
func LoadNamedConf(path string, logger *zap.Logger) (*Config, error) {
	if logger == nil {
		logger = zap.NewNop()
	}

	cfg := &Config{Path: path, ACLs: make(map[string][]Element), aclSources: make(map[string]string)}

	// Seed loadFile with an empty active-include set; it threads this set through
	// the recursive include walk to detect cycles (see loadFile's doc comment).
	if err := loadFile(path, cfg, logger, map[string]bool{}); err != nil {
		return nil, err
	}

	// Resolve named-acl references now that every file (and therefore every acl
	// definition) has been loaded.
	if err := cfg.resolveACLReferences(logger); err != nil {
		return nil, err
	}

	// Resolve top-level zones: reject mixing with explicit views, otherwise
	// synthesize the implicit _default view. This must run before
	// warnShadowedViews so that shadow-warning sees the final view list.
	if err := cfg.resolveTopLevelZones(logger); err != nil {
		return nil, err
	}

	// Resolve relative zone file paths now that every options{} block (including
	// any in a file included after the zones) has been applied. All zones —
	// in-view and the folded top-level ones — live under cfg.Views at this point.
	cfg.resolveZoneFilePaths()

	// The same goes for the query log, which stays relative to the working
	// directory without one, as in BIND.
	if ql := cfg.QueryLog; ql != nil && cfg.Options.Directory != "" && !filepath.IsAbs(ql.FilePath) {
		ql.FilePath = filepath.Join(cfg.Options.Directory, ql.FilePath)
	}

	// Warn when a non-last view uses `any` (subsequent views would be unreachable).
	warnShadowedViews(cfg.Views, logger)

	return cfg, nil
}

// resolveTopLevelZones post-processes zones declared outside any view block,
// implementing BIND-compatible viewless behavior:
//
//   - >=1 view AND >=1 top-level zone → fatal mixing error (order-independent),
//     naming the first top-level zone with its source:line.
//   - 0 views AND >=1 top-level zone → synthesize a single _default view
//     (match-clients any) holding every top-level zone in declaration order,
//     warning once per duplicated zone name.
//   - 0 top-level zones → no-op (preserves existing behavior, including the
//     empty-config case and explicitly declared view "_default").
func (cfg *Config) resolveTopLevelZones(logger *zap.Logger) error {
	if len(cfg.topLevelZones) == 0 {
		return nil
	}
	first := cfg.topLevelZones[0]

	if len(cfg.Views) > 0 {
		return fmt.Errorf("%s:%d: zone %q declared at top level but %d view(s) are defined; when any view is present all zones must be declared inside views",
			first.Source, first.Line, first.Name, len(cfg.Views))
	}

	warnDuplicateTopLevelZones(cfg.topLevelZones, logger)

	// `any;` is a constant, well-formed match-clients body: it yields exactly one
	// `any` element.
	anyRules, err := ParseMatchClients([]byte("any;"), first.Source, first.Line)
	if err != nil {
		// A parse failure here would indicate a programming error, not bad user input.
		return fmt.Errorf("synthesize _default view: %w", err)
	}
	cfg.Views = append(cfg.Views, View{
		Name:         defaultViewName,
		MatchClients: anyRules,
		Zones:        cfg.topLevelZones,
		Line:         first.Line,
		Source:       first.Source,
	})
	return nil
}

// resolveZoneFilePaths resolves each zone's relative `file` path against the
// final options{} directory, after the whole include tree (and therefore every
// options block) has loaded. Resolving here rather than at parse time removes an
// ordering trap: a zone declared before the options block (e.g. an options file
// included after the zones) would otherwise bind to the wrong base directory. An
// absolute path is left untouched; a zone with no file (missing-file tolerance)
// is skipped. The fallback base when no directory is configured is the directory
// of the file that declared the zone (z.Source), preserving the prior behavior.
func (cfg *Config) resolveZoneFilePaths() {
	for vi := range cfg.Views {
		for zi := range cfg.Views[vi].Zones {
			z := &cfg.Views[vi].Zones[zi]
			if z.File == "" || filepath.IsAbs(z.File) {
				continue
			}
			baseDir := cfg.Options.Directory
			if baseDir == "" {
				baseDir = filepath.Dir(z.Source)
			}
			z.File = filepath.Join(baseDir, z.File)
		}
	}
}

// warnDuplicateTopLevelZones logs exactly one warning per top-level zone name
// declared two or more times, listing every declaration position. Duplicates
// are tolerated (not fatal): BuildState's per-view map keeps the last
// declaration, so the warning states that the last declaration wins at serving
// time. Groups are reported in first-declaration order for deterministic logs.
func warnDuplicateTopLevelZones(zones []Zone, logger *zap.Logger) {
	type group struct {
		name  string
		sites []string
	}
	indexByName := make(map[string]int, len(zones))
	var groups []group
	for _, z := range zones {
		site := fmt.Sprintf("%s:%d", z.Source, z.Line)
		if idx, ok := indexByName[z.Name]; ok {
			groups[idx].sites = append(groups[idx].sites, site)
		} else {
			indexByName[z.Name] = len(groups)
			groups = append(groups, group{name: z.Name, sites: []string{site}})
		}
	}
	for _, g := range groups {
		if len(g.sites) < 2 {
			continue
		}
		logger.Sugar().Warnw(
			"duplicate top-level zone name; the last declaration takes effect at serving time",
			"zone", g.name,
			"declarations", strings.Join(g.sites, ", "),
		)
	}
}

// loadFile reads a single file (named.conf or any included file) and appends
// parsed views / options into cfg.
//
// activeIncludes is the set of absolute paths currently on the include chain
// (the path being loaded plus every ancestor that included it). It is used to
// detect include cycles: before following an `include`, the target's absolute
// path is checked against this set. The current file's absolute path is added on
// entry and removed on return, so the SAME file legitimately included from two
// separate branches of an acyclic tree is not falsely flagged — only a file
// already on the active chain (a real cycle) is rejected.
func loadFile(path string, cfg *Config, logger *zap.Logger, activeIncludes map[string]bool) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("%s: cannot read file: %w", path, err)
	}

	// Resolve the current file to an absolute path so cycle detection compares
	// canonical keys regardless of how the include was spelled (relative vs
	// absolute). filepath.Abs only fails if the working directory cannot be
	// determined; fall back to the literal path so loading still proceeds.
	absPath, absErr := filepath.Abs(path)
	if absErr != nil {
		absPath = path
	}
	activeIncludes[absPath] = true
	defer delete(activeIncludes, absPath)

	lx := newLexer(data, 0)
	fileDir := filepath.Dir(path)

	for {
		tok := lx.next()
		if tok.kind == tokenEOF {
			break
		}
		if tok.kind != tokenWord && tok.kind != tokenString {
			return fmt.Errorf("%s:%d: unexpected token %q at top level", path, tok.line, tok.value)
		}

		directive := strings.ToLower(tok.value)

		switch directive {
		case "options":
			// Re-derive the byte offset of the "options" keyword start.
			// The lexer already consumed "options", so the keyword begins at
			// lx.pos - len("options").
			optOffset := lx.pos - len("options")
			block, endOff, oErr := ParseOptions(data, optOffset, path, logger)
			if oErr != nil {
				return oErr
			}
			// Apply the options{} block regardless of which file declares it.
			// `include` is a textual inclusion in BIND, so an options block in an
			// included file (e.g. the Debian-idiomatic named.conf.options) is
			// honored exactly as if inlined into named.conf. BIND permits only one
			// options statement; if a second block is seen across the include
			// tree, warn and let the later block win.
			if cfg.optionsSet {
				logger.Sugar().Warnw("multiple options{} blocks across the include tree; the last block takes effect",
					"file", path, "line", countLines(data, 0, optOffset))
			}
			cfg.Options = block
			cfg.optionsSet = true
			lx.pos = endOff
			// Recount lines after jumping pos.
			lx.line = countLines(data, 0, endOff)

		case "include":
			// include "filename";
			fileTok := lx.next()
			if fileTok.kind != tokenString && fileTok.kind != tokenWord {
				return fmt.Errorf("%s:%d: expected filename after 'include', got %q", path, fileTok.line, fileTok.value)
			}
			semi := lx.next()
			if semi.kind != tokenSemicolon {
				return fmt.Errorf("%s:%d: expected ';' after include filename, got %q", path, fileTok.line, semi.value)
			}
			includePath := fileTok.value
			if !filepath.IsAbs(includePath) {
				includePath = filepath.Join(fileDir, includePath)
			}
			// Resolve to an absolute path to test against the active include chain
			// with a canonical key. If the target is already being loaded by this
			// file or one of its ancestors, following it would loop forever, so
			// reject it as a load error rather than recursing.
			includeAbs, iErr := filepath.Abs(includePath)
			if iErr != nil {
				includeAbs = includePath
			}
			if activeIncludes[includeAbs] {
				// Report the canonical absolute path that keyed the cycle so the
				// message names the same file the detection matched on.
				return fmt.Errorf("%s: include cycle detected at %s", path, includeAbs)
			}
			if err := loadFile(includePath, cfg, logger, activeIncludes); err != nil {
				return err
			}

		case "acl":
			// Top-level `acl "<name>" { <address-match-list>; };` — parsed and
			// stored in the named registry (Change A skipped it). Its body uses
			// the same grammar as match-clients.
			if err := parseACL(lx, cfg, path, logger); err != nil {
				return err
			}

		case "view":
			v, err := parseView(lx, path, logger)
			if err != nil {
				return err
			}
			cfg.Views = append(cfg.Views, v)

		case "zone":
			// Top-level zone (outside any view). Reuse parseZone so zone-body
			// rules (relative-path resolution against cfg.Options.Directory,
			// missing type/file tolerance) match in-view zones exactly.
			// Accumulate for post-processing in LoadNamedConf.
			z, err := parseZone(lx, path)
			if err != nil {
				return err
			}
			// A zone with an explicit non-master type is dropped (not served,
			// file never opened), matching the in-view rule. Common in
			// named.conf.default-zones (the root `type hint` zone).
			if zoneIsSkipped(z) {
				logSkippedZone(logger, z, topLevelScope, path)
				continue
			}
			cfg.topLevelZones = append(cfg.topLevelZones, z)

		case "logging":
			// logging { ... }; — parse and extract query log configuration.
			// Re-derive the byte offset of the "logging" keyword start.
			logOffset := lx.pos - len("logging")
			qlCfg, endOff, disabledReason, lErr := ParseLogging(data, logOffset, path, logger)
			if lErr != nil {
				return lErr
			}
			// BIND refuses a second logging{} block. The last one wins here, as
			// for options{} and acl: a file from before included blocks were
			// honored may still hold a copy.
			source := fmt.Sprintf("%s:%d", path, tok.line)
			if cfg.loggingSource != "" {
				logger.Sugar().Warnw("duplicate logging block; the last one takes effect",
					"ignored", cfg.loggingSource, "effective", source)
			}
			cfg.loggingSource = source
			cfg.QueryLog = qlCfg
			// Propagate the disabled reason so that --dry-run can report WHY
			// query logging is disabled even when no QueryLog config is set.
			cfg.QueryLogDisabledReason = disabledReason
			// Advance the outer lexer past the logging block using the offset
			// returned by ParseLogging (same pattern as ParseOptions).
			lx.pos = endOff
			lx.line = countLines(data, 0, endOff)

		default:
			// Skip-unknown posture: any directive ShadowDNS does not act on at
			// the top level (acl, key, controls, server, statistics-channels,
			// trusted-keys, …) is consumed and skipped, not fatal. Only a genuine
			// syntax error (unbalanced brace, missing ';') surfaces from the skip
			// helper. The tiered logger classifies the directive.
			logSkippedDirective(logger, directive, topLevelScope, path, tok.line)
			if err := lx.skipNamedDirective(path); err != nil {
				return err
			}
		}
	}

	return nil
}

// parseView parses a `view "name" { ... };` block. The lexer has just consumed
// the "view" keyword.
func parseView(lx *lexer, path string, logger *zap.Logger) (View, error) {
	// Expect view name (quoted string or word).
	nameTok := lx.next()
	if nameTok.kind != tokenString && nameTok.kind != tokenWord {
		return View{}, fmt.Errorf("%s:%d: expected view name, got %q", path, nameTok.line, nameTok.value)
	}
	viewName := nameTok.value

	// Expect '{'.
	openTok := lx.next()
	if openTok.kind != tokenLBrace {
		return View{}, fmt.Errorf("%s:%d: expected '{' after view name, got %q", path, openTok.line, openTok.value)
	}

	v := View{
		Name:   viewName,
		Line:   nameTok.line,
		Source: path,
	}

	// Parse the view body.
	for {
		tok := lx.next()
		if tok.kind == tokenEOF {
			return View{}, fmt.Errorf("%s:%d: unterminated view block for %q", path, tok.line, viewName)
		}
		if tok.kind == tokenRBrace {
			// Closing brace of view — consume optional ';'.
			if lx.peek().kind == tokenSemicolon {
				lx.next()
			}
			break
		}
		if tok.kind != tokenWord && tok.kind != tokenString {
			return View{}, fmt.Errorf("%s:%d: unexpected token %q in view %q", path, tok.line, tok.value, viewName)
		}

		directive := strings.ToLower(tok.value)
		switch directive {
		case "match-clients":
			body, startLine, err := readBracedBodyRaw(lx, path)
			if err != nil {
				return View{}, err
			}
			// Consume trailing ';' after '}'.
			if lx.peek().kind == tokenSemicolon {
				lx.next()
			}
			// Named-acl references, `!` negation, and nested groups are now
			// parsed into elements. References are resolved after all files load.
			rules, err := ParseMatchClients(body, path, startLine)
			if err != nil {
				return View{}, err
			}
			v.MatchClients = rules

		case "zone":
			z, err := parseZone(lx, path)
			if err != nil {
				return View{}, err
			}
			// Drop a zone with an explicit non-master type (e.g. type forward),
			// matching the top-level rule: not served, file never opened.
			if zoneIsSkipped(z) {
				logSkippedZone(logger, z, viewName, path)
				continue
			}
			v.Zones = append(v.Zones, z)

		case "rate-limit":
			// Rate limiting is supported only at the global options scope (v1).
			// A view-level rate-limit block is warned and ignored, not fatal, so
			// migrating a BIND config with per-view rate-limit still starts.
			logger.Sugar().Warnw("rate-limit inside a view is not supported (only options-scope rate-limit is honored); ignoring",
				"view", viewName,
				"line", tok.line,
				"file", path,
			)
			if err := lx.skipOptionValue(path); err != nil {
				return View{}, err
			}

		default:
			// Skip-unknown posture inside a view: an unrecognized view-scope
			// directive (allow-query, allow-recursion, recursion, …) is consumed
			// and skipped, not fatal. The tiered logger classifies it (access
			// control → WARN, recursion family → INFO, else DEBUG).
			logSkippedDirective(logger, directive, viewName, path, tok.line)
			if err := lx.skipNamedDirective(path); err != nil {
				return View{}, err
			}
		}
	}

	return v, nil
}

// parseZone parses a `zone "domain" { ... };` block. The lexer has just
// consumed the "zone" keyword.
func parseZone(lx *lexer, path string) (Zone, error) {
	// Expect zone name (quoted string or word).
	nameTok := lx.next()
	if nameTok.kind != tokenString && nameTok.kind != tokenWord {
		return Zone{}, fmt.Errorf("%s:%d: expected zone name, got %q", path, nameTok.line, nameTok.value)
	}
	rawName := nameTok.value
	// Normalize: lowercase + strip trailing dot.
	zoneName := strings.ToLower(strings.TrimSuffix(rawName, "."))

	// Expect '{'.
	openTok := lx.next()
	if openTok.kind != tokenLBrace {
		return Zone{}, fmt.Errorf("%s:%d: expected '{' after zone name, got %q", path, openTok.line, openTok.value)
	}

	z := Zone{
		Name:   zoneName,
		Line:   nameTok.line,
		Source: path,
	}

	// Parse the zone body.
	for {
		tok := lx.next()
		if tok.kind == tokenEOF {
			return Zone{}, fmt.Errorf("%s:%d: unterminated zone block for %q", path, tok.line, zoneName)
		}
		if tok.kind == tokenRBrace {
			// Closing brace of zone — consume optional ';'.
			if lx.peek().kind == tokenSemicolon {
				lx.next()
			}
			break
		}
		if tok.kind != tokenWord && tok.kind != tokenString {
			return Zone{}, fmt.Errorf("%s:%d: unexpected token %q in zone %q", path, tok.line, tok.value, zoneName)
		}

		key := strings.ToLower(tok.value)
		switch key {
		case "type":
			valTok := lx.next()
			if valTok.kind != tokenWord && valTok.kind != tokenString {
				return Zone{}, fmt.Errorf("%s:%d: expected zone type value, got %q", path, valTok.line, valTok.value)
			}
			zoneType := strings.ToLower(valTok.value)
			semi := lx.next()
			if semi.kind != tokenSemicolon {
				return Zone{}, fmt.Errorf("%s:%d: expected ';' after zone type, got %q", path, valTok.line, semi.value)
			}
			// Record the declared type as-is. Only "master" is served; a zone
			// with any other explicit type is dropped by the caller (see
			// zoneIsSkipped) rather than being fatal, so a BIND config's
			// non-master zones (hint/forward/slave/…) load without error.
			z.Type = zoneType

		case "file":
			valTok := lx.next()
			if valTok.kind != tokenString && valTok.kind != tokenWord {
				return Zone{}, fmt.Errorf("%s:%d: expected file path, got %q", path, valTok.line, valTok.value)
			}
			filePath := valTok.value
			semi := lx.next()
			if semi.kind != tokenSemicolon {
				return Zone{}, fmt.Errorf("%s:%d: expected ';' after file path, got %q", path, valTok.line, semi.value)
			}
			// Store the path verbatim. Relative paths are resolved later, in
			// resolveZoneFilePaths, against the FINAL options{} directory once the
			// whole include tree has loaded. Resolving here would bind the path to
			// a stale directory when the options block is declared (or included)
			// after this zone.
			z.File = filePath

		default:
			// Skip unknown zone-body directives. Use skipNamedDirective (not
			// skipOptionValue) because a non-master zone is now parsed in full
			// before the caller drops it via zoneIsSkipped, so its body can
			// contain the `keyword <name> { ... };` shape (e.g. a slave zone's
			// `masters <name> { ... };`). skipOptionValue would mis-scan the
			// first ';' inside that block and desync the token stream; only
			// skipNamedDirective consumes the leading name token before the '{'.
			if err := lx.skipNamedDirective(path); err != nil {
				return Zone{}, err
			}
		}
	}

	return z, nil
}

// warnShadowedViews inspects the view list and emits a Warn log for any non-last
// view that contains a top-level `any` element (because subsequent views would
// be unreachable).
func warnShadowedViews(views []View, logger *zap.Logger) {
	for i, v := range views {
		if i == len(views)-1 {
			break // last view — no shadowing possible
		}
		if viewHasAny(v) {
			// Collect names of shadowed views.
			var shadowed []string
			for _, sv := range views[i+1:] {
				shadowed = append(shadowed, sv.Name)
			}
			logger.Sugar().Warnw(
				"view has match-clients 'any' but is not the last view; subsequent views are shadowed",
				"view", v.Name,
				"shadowed_views", strings.Join(shadowed, ", "),
			)
		}
	}
}

// viewHasAny reports whether a view's MatchClients list contains a top-level `any`
// element (the shadowing heuristic: such a view accepts every client, so any later
// view is unreachable). The first `any` or `none` decides, because nothing after it
// is reached. It intentionally inspects only the
// top level — references and nested groups are not unwound for this warning.
func viewHasAny(v View) bool {
	for _, el := range v.MatchClients {
		if el.Kind == ElemAny {
			return !el.Negated
		}
	}
	return false
}

// ---------------------------------------------------------------------------
// Named acl: parsing and reference resolution
// ---------------------------------------------------------------------------

// parseACL parses a top-level `acl "<name>" { <address-match-list>; };` block
// and stores the parsed element list in cfg.ACLs. The lexer has just consumed
// the "acl" keyword. A duplicate acl name keeps the last definition and logs a
// WARN naming the acl (mirroring the duplicate-zone tolerance).
func parseACL(lx *lexer, cfg *Config, path string, logger *zap.Logger) error {
	nameTok := lx.next()
	if nameTok.kind != tokenString && nameTok.kind != tokenWord {
		return fmt.Errorf("%s:%d: expected acl name, got %q", path, nameTok.line, nameTok.value)
	}
	name := nameTok.value

	body, startLine, err := readBracedBodyRaw(lx, path)
	if err != nil {
		return err
	}
	// Consume the trailing ';' after the closing '}'.
	if lx.peek().kind == tokenSemicolon {
		lx.next()
	}

	// A reserved built-in name (any/none/localhost/localnets) can never be
	// referenced — parseItem resolves those words to the built-in — so storing
	// the definition would only create dead, confusing state. Warn and drop it
	// (the body has already been consumed, so the token stream stays in sync).
	if isReservedACLName(name) {
		logger.Sugar().Warnw("acl name is a reserved built-in (any/none/localhost/localnets); the definition is ignored and references resolve to the built-in",
			"acl", name, "line", nameTok.line, "file", path)
		return nil
	}

	elems, err := ParseMatchClients(body, path, startLine)
	if err != nil {
		return err
	}

	if _, exists := cfg.ACLs[name]; exists {
		logger.Sugar().Warnw("duplicate acl definition; the last definition takes effect",
			"acl", name, "line", nameTok.line, "file", path)
	}
	cfg.ACLs[name] = elems
	cfg.aclSources[name] = fmt.Sprintf("%s:%d", path, nameTok.line)
	return nil
}

// resolveACLReferences resolves every named-acl reference in view match-clients,
// and in the acls they use, to its target element list, so that the query hot
// path does no map lookups. It runs after all files have loaded, because an acl
// may be defined after its use.
//
// As in BIND, a view that uses an undefined acl or a reference cycle is an error:
// skipping the rule could change who sees the view. An acl no view uses cannot do
// that, so a broken one only logs a WARN.
func (cfg *Config) resolveACLReferences(logger *zap.Logger) error {
	r := &aclResolver{registry: cfg.ACLs, sources: cfg.aclSources, state: make(map[string]aclState, len(cfg.ACLs))}
	for i := range cfg.Views {
		v := &cfg.Views[i]
		elems, err := r.resolveList(v.MatchClients, fmt.Sprintf("%s:%d: view %q", v.Source, v.Line, v.Name))
		if err != nil {
			return err
		}
		v.MatchClients = elems
	}
	// Sorted so that the WARN logs come in the same order on every run.
	for _, name := range slices.Sorted(maps.Keys(cfg.ACLs)) {
		if _, err := r.resolveACL(name, ""); err != nil {
			logger.Sugar().Warnw("acl has a broken reference; loading fails if a view uses it",
				"acl", name, "error", err.Error())
		}
	}
	return nil
}

type aclState int8

const (
	aclUnresolved aclState = iota
	aclResolving           // on the current reference path
	aclResolved
)

type aclResolver struct {
	registry map[string][]Element
	sources  map[string]string
	state    map[string]aclState
}

// resolveACL returns the resolved element list of the named acl. scope describes
// where the reference is, for the error.
func (r *aclResolver) resolveACL(name, scope string) ([]Element, error) {
	elems, defined := r.registry[name]
	switch {
	case !defined:
		return nil, fmt.Errorf("%s uses undefined acl %q", scope, name)
	case r.state[name] == aclResolving:
		return nil, fmt.Errorf("%s uses acl %q, which refers back to itself", scope, name)
	case r.state[name] == aclResolved:
		return elems, nil
	}
	r.state[name] = aclResolving
	elems, err := r.resolveList(elems, fmt.Sprintf("%s: acl %q", r.sources[name], name))
	if err != nil {
		r.state[name] = aclUnresolved
		return nil, err
	}
	r.registry[name] = elems
	r.state[name] = aclResolved
	return elems, nil
}

// resolveList returns elems with references and nested groups resolved.
func (r *aclResolver) resolveList(elems []Element, scope string) ([]Element, error) {
	out := slices.Clone(elems)
	for i := range out {
		var err error
		switch el := &out[i]; el.Kind {
		case ElemRef:
			el.Sub, err = r.resolveACL(el.RefName, scope)
		case ElemGroup:
			el.Sub, err = r.resolveList(el.Sub, scope)
		}
		if err != nil {
			return nil, err
		}
	}
	return out, nil
}

// ---------------------------------------------------------------------------
// Scanner helpers
// ---------------------------------------------------------------------------

// readBracedBodyRaw reads a `{ ... }` block and returns the raw bytes between
// the braces (not including them), plus the line number of the opening '{'.
// The caller is responsible for consuming any trailing ';'.
func readBracedBodyRaw(lx *lexer, path string) ([]byte, int, error) {
	openTok := lx.next()
	if openTok.kind != tokenLBrace {
		return nil, 0, fmt.Errorf("%s:%d: expected '{', got %q", path, openTok.line, openTok.value)
	}
	startLine := openTok.line
	bodyStart := lx.pos
	// Track brace depth by TOKENS, not raw bytes: a '{' or '}' inside a comment
	// or quoted string must not affect nesting. lx.next() skips comments and
	// reads quoted strings whole, so only structural braces reach this loop (and
	// it keeps lx.line accurate across multi-line comments and strings).
	depth := 1
	for {
		tok := lx.next()
		switch tok.kind {
		case tokenEOF:
			return nil, 0, fmt.Errorf("%s:%d: unterminated block", path, openTok.line)
		case tokenLBrace:
			depth++
		case tokenRBrace:
			depth--
			if depth == 0 {
				// lx.pos now points just past the closing '}'; exclude it.
				return lx.input[bodyStart : lx.pos-1], startLine, nil
			}
		}
	}
}

// countLines counts the 1-based line number at a given byte offset in data.
func countLines(data []byte, start, end int) int {
	line := 1
	if end > len(data) {
		end = len(data)
	}
	for i := start; i < end; i++ {
		if data[i] == '\n' {
			line++
		}
	}
	return line
}
