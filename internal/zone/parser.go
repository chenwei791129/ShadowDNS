package zone

import (
	"bufio"
	"bytes"
	"cmp"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"codeberg.org/miekg/dns"
	"codeberg.org/miekg/dns/svcb"
	"codeberg.org/miekg/dns/svcb/svcbutil"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"

	"github.com/chenwei791129/ShadowDNS/internal/dnsutil"
)

// msgDiscardDuplicate is the per-duplicate DEBUG message emitted for each
// byte-identical RR dropped at load. msgDuplicateSummary is the per-zone WARN
// aggregate. Held as consts so ParseFile and its tests reference the same
// strings.
const (
	msgDiscardDuplicate = "zone load: discarding duplicate record"
	msgDuplicateSummary = "zone load: duplicate record summary"
)

// ParseFile parses a single RFC 1035 zone file and returns the parsed Zone.
// Out-of-zone owner names are logged as warnings and skipped, matching
// BIND 9's behaviour. Syntax errors are still fatal.
//
// MUST NOT panic on any input.
func ParseFile(path string, origin string, logger *zap.Logger) (*Zone, error) {
	return ParseFileIncludes(path, origin, nil, logger)
}

// ParseFileIncludes is ParseFile with a hook: onInclude, when not nil, receives
// the absolute path of every $INCLUDE file, nested ones too, before that file is
// read. An error it returns fails the parse.
func ParseFileIncludes(path string, origin string, onInclude func(path string) error, logger *zap.Logger) (*Zone, error) {
	if logger == nil {
		logger = zap.NewNop()
	}

	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("zone: open %q: %w", path, err)
	}
	defer func() { _ = f.Close() }()

	// Lowercase-fold the origin: it is used as the zone's lookup-comparison
	// anchor (z.Origin keying, IsInZone bailiwick checks) and as the
	// parser's default origin for relative owner names. Per RFC 4343, comparisons are
	// case-insensitive, so storing the fold is canonical. Owner-name case in
	// the zone file is still preserved on the stored RR by the parser.
	canonOrigin := dnsutil.LookupKey(origin)

	z := &Zone{
		Origin:  canonOrigin,
		Path:    path,
		Records: make(map[string]*qtypeStore),
	}

	zReader, err := normalizeDirectives(f)
	if err != nil {
		return nil, fmt.Errorf("zone: read %q: %w", path, err)
	}

	// The parser resolves $INCLUDE paths against this name, and includeFS needs
	// them absolute.
	absPath, err := filepath.Abs(path)
	if err != nil {
		return nil, fmt.Errorf("zone: resolve %q: %w", path, err)
	}
	zp := dns.NewZoneParser(zReader, canonOrigin, absPath)
	zp.SetDefaultTTL(0)
	// Real BIND deployments split zones across $INCLUDE-d fragments in any
	// directory; the library's default only allows a subtree. Zone files come
	// from trusted operator config, not network input.
	zp.IncludeAllowFunc = func(string, string) bool { return true }
	zp.IncludeFS = includeFS{onOpen: onInclude}

	// Tally byte-identical RRs that AddRR discards, mirroring the backup-override
	// drop-summary shape (classify.go): per-duplicate DEBUG plus one per-zone
	// WARN aggregate. dupHist reuses dropHistogram for grep-stable, alphabetic
	// serialization. The DEBUG level is checked once and the per-record call is
	// skipped when disabled — at production scale a single zone-view can carry
	// thousands of duplicates and zap evaluates field args at the call site
	// even for a filtered entry.
	dupHist := dropHistogram{}
	debugEnabled := logger.Core().Enabled(zapcore.DebugLevel)

	for rr, ok := zp.Next(); ok; rr, ok = zp.Next() {
		if name := dnsutil.UnfinishedName(rr); name != "" {
			return nil, fmt.Errorf("zone: parse %q: relative name %q ends with an escaped dot; write it as an absolute name", path, name)
		}
		// ownerName is a local lowercase fold used solely for the IsInZone
		// bailiwick check and the warn log; the RR itself is passed to
		// AddRR unmodified, so rr.Header().Name retains its zone-file case
		// for on-wire transmission (per the AddRR case-preservation invariant).
		ownerName := strings.ToLower(rr.Header().Name)
		if !dnsutil.IsInZone(ownerName, canonOrigin) {
			attrs := []any{"file", path, "owner", ownerName, "zone", canonOrigin}
			if line := findOwnerLine(path, ownerName); line > 0 {
				attrs = append(attrs, "line", line)
			}
			logger.Sugar().Warnw("ignoring out-of-zone data", attrs...)
			continue
		}
		prepareRDATA(rr)
		if !z.AddRR(rr) {
			rrtype := dns.TypeToString[dns.RRToType(rr)]
			dupHist[rrtype]++
			if debugEnabled {
				logger.Debug(msgDiscardDuplicate,
					zap.String("zone", canonOrigin),
					zap.String("owner", ownerName),
					zap.String("type", rrtype),
				)
			}
		}
	}

	if err := zp.Err(); err != nil {
		return nil, fmt.Errorf("zone: parse %q: %w", path, err)
	}

	dupTotal := 0
	for _, n := range dupHist {
		dupTotal += n
	}
	if dupTotal > 0 {
		logger.Warn(msgDuplicateSummary,
			zap.String("zone", canonOrigin),
			zap.Int("count", dupTotal),
			zap.Object("duplicates", dupHist),
		)
	}

	return z, nil
}

// prepareRDATA turns parsed text into what the library packs correctly. It decodes
// the escapes in the CAA value and the URI target, which are packed as is, and
// sorts service parameters.
func prepareRDATA(rr dns.RR) {
	switch v := rr.(type) {
	case *dns.CAA:
		v.Value = dnsutil.Unescape(v.Value)
	case *dns.URI:
		v.Target = dnsutil.Unescape(v.Target)
	case *dns.SVCB:
		sortSVCBPairs(v.Value)
	case *dns.HTTPS:
		sortSVCBPairs(v.Value)
	}
}

// sortSVCBPairs orders the parameters of an SVCB or HTTPS record, and the keys
// listed in its mandatory parameter, by key number. Zone files may list them
// freely, but the library requires wire order (RFC 9460 section 2.2).
func sortSVCBPairs(pairs []svcb.Pair) {
	for _, pair := range pairs {
		if m, ok := pair.(*svcb.MANDATORY); ok {
			slices.Sort(m.Key)
		}
	}
	slices.SortStableFunc(pairs, func(a, b svcb.Pair) int {
		return cmp.Compare(svcbutil.PairToKey(a), svcbutil.PairToKey(b))
	})
}

// includeFS opens $INCLUDE targets for the zone parser, which strips the leading
// slash of the absolute path, and passes them through normalizeDirectives.
type includeFS struct {
	onOpen func(path string) error // may be nil
}

func (i includeFS) Open(name string) (fs.File, error) {
	path := "/" + name
	if i.onOpen != nil {
		if err := i.onOpen(path); err != nil {
			return nil, err
		}
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	r, err := normalizeDirectives(f)
	if err != nil {
		_ = f.Close()
		return nil, err
	}
	return includeFile{File: f, r: r}, nil
}

// includeFile is an open file with its content replaced.
type includeFile struct {
	fs.File
	r io.Reader
}

func (f includeFile) Read(p []byte) (int, error) { return f.r.Read(p) }

// normalizeDirectives rewrites BIND idioms the zone parser rejects or misreads.
// Existing text never moves within its line, so the parser's error line:col
// positions match the original file (off by one column for the last case):
//   - directives in lower or mixed case (`$include`, `$ttl`) become upper case
//   - the double quotes around a $INCLUDE path become spaces
//   - `\$` in a $GENERATE line, a literal dollar sign, becomes `$$`
//   - a record without an owner before any owner was given gets the root as owner
//
// A relative origin that is also a class or type name, like `$ORIGIN in`, is an
// error: the parser takes it for a keyword, and for $INCLUDE it would silently load
// the file under the wrong origin.
//
// A $INCLUDE line with an unquoted path, or an opening `"` without a matching
// closing `"` on the same line, keeps its path as is so that the parser can
// report any error. A quoted path containing whitespace still fails: the parser
// takes the path as a single token.
func normalizeDirectives(r io.Reader) (io.Reader, error) {
	src, err := io.ReadAll(r)
	if err != nil {
		return nil, err
	}

	out := make([]byte, 0, len(src))
	ownerSeen := false
	lineNo := 0
	for offset := 0; offset < len(src); {
		nl := bytes.IndexByte(src[offset:], '\n')
		var line []byte
		hasNL := nl >= 0
		if hasNL {
			line = src[offset : offset+nl]
			offset += nl + 1
		} else {
			line = src[offset:]
			offset = len(src)
		}

		if !ownerSeen {
			trimmed := bytes.TrimLeft(line, " \t\r")
			ownerSeen = len(trimmed) > 0 && trimmed[0] != ';' && trimmed[0] != '$'
			if ownerSeen && len(trimmed) < len(line) {
				// The parser rejects an omitted owner with nothing to inherit.
				out = append(out, '.')
			}
		}
		lineNo++
		line = normalizeDirectiveLine(line)
		if name := keywordOrigin(line); name != "" {
			return nil, fmt.Errorf("line %d: origin %q is also a class or type name; write it as an absolute name", lineNo, name)
		}
		out = append(out, line...)
		if hasNL {
			out = append(out, '\n')
		}
	}

	return bytes.NewReader(out), nil
}

// keywordOrigin returns the origin argument of a normalized $ORIGIN or $INCLUDE
// line when it is relative and the parser would read it as a class or type.
func keywordOrigin(line []byte) string {
	line, _, _ = bytes.Cut(line, []byte{';'})
	fields := bytes.Fields(line)
	var name string
	switch {
	case len(fields) >= 2 && string(fields[0]) == "$ORIGIN":
		name = string(fields[1])
	case len(fields) >= 3 && string(fields[0]) == "$INCLUDE":
		name = string(fields[2])
	default:
		return ""
	}
	upper := strings.ToUpper(name)
	if _, ok := dns.StringToType[upper]; ok {
		return name
	}
	if _, ok := dns.StringToClass[upper]; ok {
		return name
	}
	return ""
}

// normalizeDirectiveLine applies normalizeDirectives to one line. It returns line
// itself when there is nothing to change.
func normalizeDirectiveLine(line []byte) []byte {
	i := 0
	for i < len(line) && (line[i] == ' ' || line[i] == '\t') {
		i++
	}
	if i == len(line) || line[i] != '$' {
		return line
	}
	// The directive must be followed by whitespace.
	j := i
	for j < len(line) && line[j] != ' ' && line[j] != '\t' {
		j++
	}
	if j == len(line) {
		return line
	}
	directive := string(bytes.ToUpper(line[i:j]))
	switch directive {
	case "$TTL", "$ORIGIN", "$INCLUDE", "$GENERATE":
	default:
		return line
	}
	line = bytes.Clone(line)
	copy(line[i:], directive)
	switch directive {
	case "$GENERATE":
		for k := j; k < len(line)-1; k++ {
			if line[k] == '\\' {
				if line[k+1] == '$' {
					line[k] = '$'
				}
				k++
			}
		}
		return line
	case "$TTL", "$ORIGIN":
		return line
	}

	// Skip whitespace between directive and path token.
	for j < len(line) && (line[j] == ' ' || line[j] == '\t') {
		j++
	}

	// Need an opening quote — bare paths are already accepted.
	if j >= len(line) || line[j] != '"' {
		return line
	}

	openQuote := j
	closeQuote := -1
	for k := j + 1; k < len(line); k++ {
		if line[k] == '"' {
			closeQuote = k
			break
		}
	}
	if closeQuote == -1 {
		// Unmatched quote — let the parser report the error.
		return line
	}

	// Replace both quotes with spaces; preserves length and column alignment.
	line[openQuote] = ' '
	line[closeQuote] = ' '
	return line
}

// findOwnerLine returns the 1-based line number of the first record whose
// owner token matches name, or 0 if not found.
func findOwnerLine(path, name string) int {
	// Best-effort: if the file vanished between the initial parse and this
	// re-scan, return 0 and let the caller omit the line number.
	f, err := os.Open(path)
	if err != nil {
		return 0
	}
	defer func() { _ = f.Close() }()

	needle := strings.TrimSuffix(strings.ToLower(name), ".")
	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 0, 4096), 1<<20)

	lineNo := 0
	for scanner.Scan() {
		lineNo++
		raw := scanner.Text()
		if raw == "" || raw[0] == ' ' || raw[0] == '\t' {
			continue
		}
		if i := strings.IndexByte(raw, ';'); i >= 0 {
			raw = raw[:i]
		}
		fields := strings.Fields(raw)
		if len(fields) == 0 {
			continue
		}
		if strings.TrimSuffix(strings.ToLower(fields[0]), ".") == needle {
			return lineNo
		}
	}
	return 0
}
