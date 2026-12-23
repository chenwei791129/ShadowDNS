package zone

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"codeberg.org/miekg/dns"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"

	"github.com/chenwei791129/ShadowDNS/internal/logging"
)

// writeZoneFile writes content to a temp file and returns its path.
func writeZoneFile(t *testing.T, content string) string {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "test.zone")
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("writeZoneFile: %v", err)
	}
	return path
}

func TestParseFile_SOAMultiLine(t *testing.T) {
	content := `$TTL 3600
@ IN SOA ns1.root.com. root.ns1.root.com. (
	4230120512 ; serial
	300        ; refresh
	120        ; retry
	86400      ; expire
	3600       ; minimum
)
@ IN NS ns1.root.com.
`
	path := writeZoneFile(t, content)
	z, err := ParseFile(path, "root.com.", nil)
	if err != nil {
		t.Fatalf("ParseFile error: %v", err)
	}

	soaRRs := z.Lookup("root.com.", dns.TypeSOA)
	if len(soaRRs) != 1 {
		t.Fatalf("expected 1 SOA record, got %d", len(soaRRs))
	}
	soa, ok := soaRRs[0].(*dns.SOA)
	if !ok {
		t.Fatal("record is not *dns.SOA")
	}
	if soa.Serial != 4230120512 {
		t.Errorf("Serial: got %d, want 4230120512", soa.Serial)
	}
	if soa.Refresh != 300 {
		t.Errorf("Refresh: got %d, want 300", soa.Refresh)
	}
	if soa.Retry != 120 {
		t.Errorf("Retry: got %d, want 120", soa.Retry)
	}
	if soa.Expire != 86400 {
		t.Errorf("Expire: got %d, want 86400", soa.Expire)
	}
	if soa.Minttl != 3600 {
		t.Errorf("Minttl: got %d, want 3600", soa.Minttl)
	}
	if soa.Ns != "ns1.root.com." {
		t.Errorf("MNAME: got %q, want %q", soa.Ns, "ns1.root.com.")
	}
	if soa.Mbox != "root.ns1.root.com." {
		t.Errorf("RNAME: got %q, want %q", soa.Mbox, "root.ns1.root.com.")
	}
}

func TestParseFile_AtShorthand_NS(t *testing.T) {
	content := `$TTL 3600
@ IN SOA ns1.root.com. root.ns1.root.com. ( 1 300 120 86400 3600 )
@ IN NS ns1.root.com.
`
	path := writeZoneFile(t, content)
	z, err := ParseFile(path, "root.com.", nil)
	if err != nil {
		t.Fatalf("ParseFile error: %v", err)
	}

	nsRRs := z.Lookup("root.com.", dns.TypeNS)
	if len(nsRRs) != 1 {
		t.Fatalf("expected 1 NS record, got %d", len(nsRRs))
	}
	ns, ok := nsRRs[0].(*dns.NS)
	if !ok {
		t.Fatal("record is not *dns.NS")
	}
	if ns.Ns != "ns1.root.com." {
		t.Errorf("NS target: got %q, want %q", ns.Ns, "ns1.root.com.")
	}
}

func TestParseFile_BlankAndCommentLines_Skipped(t *testing.T) {
	content := `$TTL 3600
@ IN SOA ns1.root.com. root.ns1.root.com. ( 1 300 120 86400 3600 )

; this is a comment line

@ IN NS ns1.root.com.
`
	path := writeZoneFile(t, content)
	z, err := ParseFile(path, "root.com.", nil)
	if err != nil {
		t.Fatalf("ParseFile error: %v", err)
	}

	// Only SOA and NS should be present — no phantom records from blank/comment lines.
	total := 0
	for _, s := range z.Records {
		s.Each(func(_ uint16, rrs []dns.RR) { total += len(rrs) })
	}
	if total != 2 {
		t.Errorf("expected 2 total records (SOA + NS), got %d", total)
	}
}

func TestParseFile_CommentedOutRecord_NotEmitted(t *testing.T) {
	content := `$TTL 3600
@ IN SOA ns1.root.com. root.ns1.root.com. ( 1 300 120 86400 3600 )
;@ IN A 1.2.3.4
@ IN NS ns1.root.com.
`
	path := writeZoneFile(t, content)
	z, err := ParseFile(path, "root.com.", nil)
	if err != nil {
		t.Fatalf("ParseFile error: %v", err)
	}

	aRRs := z.Lookup("root.com.", dns.TypeA)
	if len(aRRs) != 0 {
		t.Errorf("expected no A records, got %d", len(aRRs))
	}
}

func TestParseFile_ParseError_IncludesFilePath(t *testing.T) {
	// Intentionally malformed zone content.
	content := `$TTL 3600
@ IN SOA ns1.root.com. root.ns1.root.com. ( 1 300 120 86400 3600 )
@ IN NOTAREALTYPE foobar
`
	path := writeZoneFile(t, content)
	_, err := ParseFile(path, "root.com.", nil)
	if err == nil {
		t.Fatal("expected error for malformed zone, got nil")
	}
	if !strings.Contains(err.Error(), path) {
		t.Errorf("error %q does not mention file path %q", err.Error(), path)
	}
}

// TestParseFile_OutOfZoneOwner_Skipped verifies that out-of-zone records are
// silently skipped (matching BIND 9 behaviour) rather than causing a fatal
// error. The zone should load successfully without the offending record.
func TestParseFile_OutOfZoneOwner_Skipped(t *testing.T) {
	content := `$TTL 3600
@ IN SOA ns1.root.com. root.ns1.root.com. ( 1 300 120 86400 3600 )
@ IN NS  ns1.root.com.
example.org. IN A 1.2.3.4
www          IN A 192.0.2.1
`
	var buf bytes.Buffer
	cfg := logging.BaseEncoderConfig()
	cfg.EncodeLevel = zapcore.CapitalLevelEncoder
	logger := zap.New(zapcore.NewCore(zapcore.NewConsoleEncoder(cfg), zapcore.AddSync(&buf), zapcore.DebugLevel))

	path := writeZoneFile(t, content)
	z, err := ParseFile(path, "root.com.", logger)
	if err != nil {
		t.Fatalf("ParseFile should succeed with out-of-zone record, got: %v", err)
	}

	// The out-of-zone record must NOT be in the zone.
	if rrs := z.Lookup("example.org.", dns.TypeA); len(rrs) != 0 {
		t.Errorf("out-of-zone record should be skipped, got %d records", len(rrs))
	}

	// Good records must still be loaded.
	if rrs := z.Lookup("www.root.com.", dns.TypeA); len(rrs) != 1 {
		t.Errorf("expected 1 A record for www.root.com., got %d", len(rrs))
	}

	// A warning must have been logged.
	if !strings.Contains(buf.String(), "out-of-zone") {
		t.Errorf("expected warning log with 'out-of-zone', got: %s", buf.String())
	}
}

// writeZoneWithFragment writes a CNAME fragment file plus a main zone file
// that wires it in via buildIncludeLine. Returns the path of the main file.
// The main file always starts at line 1 with $TTL and ends with the include
// line, so callers can append further malformed lines via buildIncludeLine
// when testing line-number preservation.
func writeZoneWithFragment(t *testing.T, buildIncludeLine func(fragmentPath string) string) string {
	t.Helper()
	dir := t.TempDir()

	fragmentPath := filepath.Join(dir, "fragment.zone")
	fragment := "alias IN CNAME target.example.com.\n"
	if err := os.WriteFile(fragmentPath, []byte(fragment), 0o600); err != nil {
		t.Fatalf("write fragment: %v", err)
	}

	main := `$TTL 3600
@ IN SOA ns1.example.com. root.ns1.example.com. ( 1 300 120 86400 3600 )
@ IN NS  ns1.example.com.
` + buildIncludeLine(fragmentPath) + "\n"
	mainPath := filepath.Join(dir, "main.zone")
	if err := os.WriteFile(mainPath, []byte(main), 0o600); err != nil {
		t.Fatalf("write main: %v", err)
	}
	return mainPath
}

// TestParseFile_QuotedInclude_DirectiveVariants exercises the four
// equivalent ways an operator may spell the $INCLUDE directive: lowercase
// quoted, uppercase quoted, bare (the pre-existing form), and quoted with
// a trailing comment. All four must load the same fragment and produce
// the same CNAME record.
func TestParseFile_QuotedInclude_DirectiveVariants(t *testing.T) {
	cases := []struct {
		name      string
		directive func(p string) string
	}{
		{"lowercase quoted", func(p string) string { return `$include "` + p + `"` }},
		{"uppercase quoted", func(p string) string { return `$INCLUDE "` + p + `"` }},
		{"bare path regression", func(p string) string { return `$include ` + p }},
		{"trailing comment", func(p string) string { return `$include "` + p + `" ; generated by zone-tool` }},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			mainPath := writeZoneWithFragment(t, tc.directive)

			z, err := ParseFile(mainPath, "example.com.", nil)
			if err != nil {
				t.Fatalf("ParseFile error: %v", err)
			}

			cnames := z.Lookup("alias.example.com.", dns.TypeCNAME)
			if len(cnames) != 1 {
				t.Fatalf("expected 1 CNAME for alias.example.com., got %d", len(cnames))
			}
			cname, ok := cnames[0].(*dns.CNAME)
			if !ok {
				t.Fatal("record is not *dns.CNAME")
			}
			if cname.Target != "target.example.com." {
				t.Errorf("CNAME target: got %q, want %q", cname.Target, "target.example.com.")
			}
		})
	}
}

// TestParseFile_TXTQuotedString_Unaffected verifies that quoted strings
// in TXT record rdata (which are not on a $INCLUDE line) are not touched
// by the BIND-compat rewrite layer.
func TestParseFile_TXTQuotedString_Unaffected(t *testing.T) {
	content := `$TTL 3600
@ IN SOA ns1.example.com. root.ns1.example.com. ( 1 300 120 86400 3600 )
@ IN NS  ns1.example.com.
@ IN TXT "v=spf1 -all"
`
	path := writeZoneFile(t, content)
	z, err := ParseFile(path, "example.com.", nil)
	if err != nil {
		t.Fatalf("ParseFile error: %v", err)
	}

	txts := z.Lookup("example.com.", dns.TypeTXT)
	if len(txts) != 1 {
		t.Fatalf("expected 1 TXT record, got %d", len(txts))
	}
	txt, ok := txts[0].(*dns.TXT)
	if !ok {
		t.Fatal("record is not *dns.TXT")
	}
	if len(txt.Txt) != 1 || txt.Txt[0] != "v=spf1 -all" {
		t.Errorf("TXT value: got %v, want [\"v=spf1 -all\"]", txt.Txt)
	}
}

// TestParseFile_UnmatchedQuote_PassedThrough verifies that an opening `"`
// without a matching closing `"` on the same $INCLUDE line is left
// unchanged so that miekg surfaces the syntax error rather than the
// rewrite layer silently swallowing it.
func TestParseFile_UnmatchedQuote_PassedThrough(t *testing.T) {
	content := `$TTL 3600
@ IN SOA ns1.example.com. root.ns1.example.com. ( 1 300 120 86400 3600 )
@ IN NS  ns1.example.com.
$include "/no/closing/quote
`
	path := writeZoneFile(t, content)
	_, err := ParseFile(path, "example.com.", nil)
	if err == nil {
		t.Fatal("expected parse error for unmatched quote, got nil")
	}
	// miekg's scanner reports an error referencing the quote token.
	// We don't bind to its exact wording, but the line must still come
	// through to the parser unmodified.
	if !strings.Contains(err.Error(), `"`) && !strings.Contains(err.Error(), "INCLUDE") {
		t.Errorf("expected error to surface the malformed $INCLUDE line; got: %v", err)
	}
}

// TestParseFile_LineNumberPreserved verifies Decision 3: replacing the
// path-wrapping quotes with spaces (rather than deleting them) keeps the
// original line numbering intact, so error messages from miekg point at
// the right line in the operator's source file.
func TestParseFile_LineNumberPreserved(t *testing.T) {
	mainPath := writeZoneWithFragment(t, func(p string) string {
		// Two quoted includes followed by a malformed record on line 6.
		return `$include "` + p + `"
$include "` + p + `"
@ IN NOTAREALTYPE foobar`
	})

	_, err := ParseFile(mainPath, "example.com.", nil)
	if err == nil {
		t.Fatal("expected parse error on malformed line, got nil")
	}
	if !strings.Contains(err.Error(), "line: 6") {
		t.Errorf("expected error to cite line 6 of the original file; got: %v", err)
	}
}

func TestParseFile_UnknownRRType_Error(t *testing.T) {
	// Feed a record type that miekg/dns does not recognize.
	content := `$TTL 3600
@ IN SOA ns1.root.com. root.ns1.root.com. ( 1 300 120 86400 3600 )
@ IN NOTAREALTYPE foobar
`
	path := writeZoneFile(t, content)
	_, err := ParseFile(path, "root.com.", nil)
	if err == nil {
		t.Fatal("expected error for unknown RR type, got nil")
	}
	if !strings.Contains(err.Error(), path) {
		t.Errorf("error %q does not mention file path %q", err.Error(), path)
	}
}

// TestParseFile_MixedCaseOwner_Preserved asserts the case-preservation
// invariant: an owner name written in mixed case in the zone file is
// stored with byte-for-byte identical case on the RR, while still being
// reachable via a lowercase-folded Lookup key (RFC 4343).
func TestParseFile_MixedCaseOwner_Preserved(t *testing.T) {
	content := `$TTL 3600
@ IN SOA ns1.root.com. root.ns1.root.com. ( 1 300 120 86400 3600 )
@ IN NS  ns1.root.com.
Service.Root.Com. IN A 1.2.3.4
`
	path := writeZoneFile(t, content)
	z, err := ParseFile(path, "root.com.", nil)
	if err != nil {
		t.Fatalf("ParseFile error: %v", err)
	}

	rrs := z.Lookup("service.root.com.", dns.TypeA)
	if len(rrs) != 1 {
		t.Fatalf("expected 1 A record under lowercase key, got %d", len(rrs))
	}
	if got := rrs[0].Header().Name; got != "Service.Root.Com." {
		t.Errorf("stored owner case: got %q, want %q (byte-for-byte)",
			got, "Service.Root.Com.")
	}
}

// TestParseFile_MixedCaseCNAMETarget_Preserved asserts that a CNAME's
// RDATA target is stored byte-for-byte as written in the zone file.
// CNAME targets feed Answer-section RDATA on the wire, and downstream
// resolvers using DNS-0x20 case-randomization expect the case the
// authoritative server emits to round-trip cleanly.
func TestParseFile_MixedCaseCNAMETarget_Preserved(t *testing.T) {
	content := `$TTL 3600
@ IN SOA ns1.root.com. root.ns1.root.com. ( 1 300 120 86400 3600 )
@ IN NS  ns1.root.com.
www IN CNAME Target.Example.Com.
`
	path := writeZoneFile(t, content)
	z, err := ParseFile(path, "root.com.", nil)
	if err != nil {
		t.Fatalf("ParseFile error: %v", err)
	}

	rrs := z.Lookup("www.root.com.", dns.TypeCNAME)
	if len(rrs) != 1 {
		t.Fatalf("expected 1 CNAME record, got %d", len(rrs))
	}
	cname, ok := rrs[0].(*dns.CNAME)
	if !ok {
		t.Fatalf("record is not *dns.CNAME: %T", rrs[0])
	}
	if cname.Target != "Target.Example.Com." {
		t.Errorf("CNAME target case: got %q, want %q (byte-for-byte)",
			cname.Target, "Target.Example.Com.")
	}
}

// TestParseFile_LookupLowercaseQname_ReturnsMixedCaseRR asserts the round
// trip: zone file written with mixed-case owner, queried via lowercase
// fold, returns the original-case RR. This is the integration of
// AddRR's case-preservation invariant with miekg's parser output.
func TestParseFile_LookupLowercaseQname_ReturnsMixedCaseRR(t *testing.T) {
	content := `$TTL 3600
@ IN SOA ns1.root.com. root.ns1.root.com. ( 1 300 120 86400 3600 )
@ IN NS  ns1.root.com.
WwW.RoOt.CoM. IN A 192.0.2.1
`
	path := writeZoneFile(t, content)
	z, err := ParseFile(path, "root.com.", nil)
	if err != nil {
		t.Fatalf("ParseFile error: %v", err)
	}

	// Caller must pre-fold per Lookup's contract.
	rrs := z.Lookup("www.root.com.", dns.TypeA)
	if len(rrs) != 1 {
		t.Fatalf("Lookup with folded key: got %d records, want 1", len(rrs))
	}
	if got := rrs[0].Header().Name; got != "WwW.RoOt.CoM." {
		t.Errorf("Lookup returned owner case: got %q, want %q",
			got, "WwW.RoOt.CoM.")
	}
}

// TestParseFile_WildcardOwnerName verifies that the parser correctly stores
// wildcard owner names in the zone's Records map, acting as a regression guard
// for wildcard support.
func TestParseFile_WildcardOwnerName(t *testing.T) {
	t.Run("bare wildcard A record stored under *.example.com.", func(t *testing.T) {
		// Scenario (a): bare "*" owner with A record, must be keyed as *.example.com.
		content := `$TTL 3600
@ IN SOA ns1.example.com. root.ns1.example.com. ( 1 300 120 86400 3600 )
@ IN NS  ns1.example.com.
* IN A   1.2.3.4
`
		path := writeZoneFile(t, content)
		z, err := ParseFile(path, "example.com.", nil)
		if err != nil {
			t.Fatalf("ParseFile error: %v", err)
		}

		const wantKey = "*.example.com."
		rrs := z.Lookup(wantKey, dns.TypeA)
		if len(rrs) != 1 {
			t.Fatalf("expected 1 record at %q, got %d", wantKey, len(rrs))
		}
		a, ok := rrs[0].(*dns.A)
		if !ok {
			t.Fatal("record is not *dns.A")
		}
		if a.A.String() != "1.2.3.4" {
			t.Errorf("A rdata: got %q, want %q", a.A.String(), "1.2.3.4")
		}
	})

	t.Run("sub-label wildcard CNAME stored under *.sub.example.com.", func(t *testing.T) {
		// Scenario (b): "*.sub" owner with CNAME record, must be keyed as *.sub.example.com.
		content := `$TTL 3600
@ IN SOA ns1.example.com. root.ns1.example.com. ( 1 300 120 86400 3600 )
@ IN NS  ns1.example.com.
*.sub IN CNAME target.
`
		path := writeZoneFile(t, content)
		z, err := ParseFile(path, "example.com.", nil)
		if err != nil {
			t.Fatalf("ParseFile error: %v", err)
		}

		const wantKey = "*.sub.example.com."
		rrs := z.Lookup(wantKey, dns.TypeCNAME)
		if len(rrs) != 1 {
			t.Fatalf("expected 1 record at %q, got %d", wantKey, len(rrs))
		}
		cname, ok := rrs[0].(*dns.CNAME)
		if !ok {
			t.Fatal("record is not *dns.CNAME")
		}
		if cname.Target != "target." {
			t.Errorf("CNAME target: got %q, want %q", cname.Target, "target.")
		}
	})

	t.Run("multiple A records at same wildcard owner are all stored", func(t *testing.T) {
		// Scenario (c): two A records under the same wildcard owner must both be appended.
		content := `$TTL 3600
@ IN SOA ns1.example.com. root.ns1.example.com. ( 1 300 120 86400 3600 )
@ IN NS  ns1.example.com.
* IN A   1.2.3.4
* IN A   5.6.7.8
`
		path := writeZoneFile(t, content)
		z, err := ParseFile(path, "example.com.", nil)
		if err != nil {
			t.Fatalf("ParseFile error: %v", err)
		}

		const wantKey = "*.example.com."
		rrs := z.Lookup(wantKey, dns.TypeA)
		if len(rrs) != 2 {
			t.Fatalf("expected 2 records at %q, got %d", wantKey, len(rrs))
		}

		// Collect both RDATA values and verify both addresses are present.
		seen := make(map[string]bool)
		for _, rr := range rrs {
			a, ok := rr.(*dns.A)
			if !ok {
				t.Fatalf("record is not *dns.A: %T", rr)
			}
			seen[a.A.String()] = true
		}
		for _, addr := range []string{"1.2.3.4", "5.6.7.8"} {
			if !seen[addr] {
				t.Errorf("expected A record with rdata %q, not found in %v", addr, seen)
			}
		}
	})
}

// ---------------------------------------------------------------------------
// Resource-record deduplication logging at load
// ---------------------------------------------------------------------------

// writeZonePlusFragment writes a fragment file and a main zone file that
// declares inlineBody and then $INCLUDEs the fragment, so records appearing in
// both bodies reach the parser twice. Returns the main file path.
func writeZonePlusFragment(t *testing.T, inlineBody, fragmentBody string) string {
	t.Helper()
	dir := t.TempDir()

	fragmentPath := filepath.Join(dir, "fragment.zone")
	if err := os.WriteFile(fragmentPath, []byte(fragmentBody), 0o600); err != nil {
		t.Fatalf("write fragment: %v", err)
	}

	main := `$TTL 3600
@ IN SOA ns1.example.com. root.ns1.example.com. ( 1 300 120 86400 3600 )
@ IN NS  ns1.example.com.
` + inlineBody + `$include "` + fragmentPath + `"
`
	mainPath := filepath.Join(dir, "main.zone")
	if err := os.WriteFile(mainPath, []byte(main), 0o600); err != nil {
		t.Fatalf("write main: %v", err)
	}
	return mainPath
}

// TestParseFile_DuplicateInclude_CollapsedAndLogged: a CNAME declared inline
// and again via $INCLUDE collapses to a length-1 RRset; with DEBUG enabled a
// per-record DEBUG (zone/owner/type) and exactly one WARN summary are emitted.
func TestParseFile_DuplicateInclude_CollapsedAndLogged(t *testing.T) {
	line := "alias IN CNAME target.example.com.\n"
	path := writeZonePlusFragment(t, line, line)

	logger, obs := newObserverLogger() // DEBUG enabled
	z, err := ParseFile(path, "example.com.", logger)
	if err != nil {
		t.Fatalf("ParseFile error: %v", err)
	}

	if rrs := z.Lookup("alias.example.com.", dns.TypeCNAME); len(rrs) != 1 {
		t.Fatalf("CNAME RRset length: got %d, want 1", len(rrs))
	}

	// One WARN summary: zone origin, total count 1, histogram {CNAME: 1}.
	summaries := obs.FilterMessage(msgDuplicateSummary).All()
	if len(summaries) != 1 {
		t.Fatalf("summary entries: got %d, want exactly 1", len(summaries))
	}
	entry := summaries[0]
	if entry.Level != zapcore.WarnLevel {
		t.Errorf("summary level: got %v, want WarnLevel", entry.Level)
	}
	fields := entry.ContextMap()
	if got, want := fields["zone"], "example.com."; got != want {
		t.Errorf("summary zone: got %v, want %v", got, want)
	}
	if got := fields["count"]; got != int64(1) {
		t.Errorf("summary count: got %v, want 1", got)
	}
	hist, ok := fields["duplicates"].(map[string]any)
	if !ok {
		t.Fatalf("summary duplicates field: got %#v, want map[string]any", fields["duplicates"])
	}
	if got := hist["CNAME"]; got != int64(1) {
		t.Errorf("duplicates[CNAME]: got %v, want 1", got)
	}

	// Exactly one per-record DEBUG with zone/owner/type.
	debugs := obs.FilterMessage(msgDiscardDuplicate).FilterLevelExact(zapcore.DebugLevel).All()
	if len(debugs) != 1 {
		t.Fatalf("per-record DEBUG entries: got %d, want 1", len(debugs))
	}
	dfields := debugs[0].ContextMap()
	if got, want := dfields["zone"], "example.com."; got != want {
		t.Errorf("DEBUG zone: got %v, want %v", got, want)
	}
	if got, want := dfields["owner"], "alias.example.com."; got != want {
		t.Errorf("DEBUG owner: got %v, want %v", got, want)
	}
	if got, want := dfields["type"], "CNAME"; got != want {
		t.Errorf("DEBUG type: got %v, want %v", got, want)
	}
}

// TestParseFile_DuplicateDebugSkippedWhenDisabled: when DEBUG is disabled, no
// per-record DEBUG is emitted, but the aggregated WARN summary still fires.
func TestParseFile_DuplicateDebugSkippedWhenDisabled(t *testing.T) {
	line := "alias IN CNAME target.example.com.\n"
	path := writeZonePlusFragment(t, line, line)

	core, obs := observer.New(zapcore.WarnLevel) // DEBUG disabled
	logger := zap.New(core)
	if _, err := ParseFile(path, "example.com.", logger); err != nil {
		t.Fatalf("ParseFile error: %v", err)
	}

	if n := obs.FilterMessage(msgDiscardDuplicate).Len(); n != 0 {
		t.Errorf("per-record DEBUG entries with DEBUG disabled: got %d, want 0", n)
	}
	if n := obs.FilterMessage(msgDuplicateSummary).Len(); n != 1 {
		t.Errorf("WARN summary entries: got %d, want 1", n)
	}
}

// TestParseFile_DuplicateSummaryHistogram: 3 duplicate A records and 1
// duplicate CNAME at various owners produce one WARN summary with count 4 and
// histogram {A: 3, CNAME: 1}.
func TestParseFile_DuplicateSummaryHistogram(t *testing.T) {
	body := `a1 IN A 192.0.2.1
a2 IN A 192.0.2.2
a3 IN A 192.0.2.3
alias IN CNAME target.example.com.
`
	path := writeZonePlusFragment(t, body, body)

	logger, obs := newObserverLogger()
	if _, err := ParseFile(path, "example.com.", logger); err != nil {
		t.Fatalf("ParseFile error: %v", err)
	}

	summaries := obs.FilterMessage(msgDuplicateSummary).All()
	if len(summaries) != 1 {
		t.Fatalf("summary entries: got %d, want exactly 1", len(summaries))
	}
	fields := summaries[0].ContextMap()
	if got := fields["count"]; got != int64(4) {
		t.Errorf("summary count: got %v, want 4", got)
	}
	hist, ok := fields["duplicates"].(map[string]any)
	if !ok {
		t.Fatalf("summary duplicates field: got %#v, want map[string]any", fields["duplicates"])
	}
	if got := hist["A"]; got != int64(3) {
		t.Errorf("duplicates[A]: got %v, want 3", got)
	}
	if got := hist["CNAME"]; got != int64(1) {
		t.Errorf("duplicates[CNAME]: got %v, want 1", got)
	}
}

// TestParseFile_NoDuplicates_NoSummary: a duplicate-free zone emits neither a
// summary nor any per-record DEBUG.
func TestParseFile_NoDuplicates_NoSummary(t *testing.T) {
	content := `$TTL 3600
@ IN SOA ns1.example.com. root.ns1.example.com. ( 1 300 120 86400 3600 )
@ IN NS  ns1.example.com.
a1 IN A 192.0.2.1
a2 IN A 192.0.2.2
`
	path := writeZoneFile(t, content)

	logger, obs := newObserverLogger()
	if _, err := ParseFile(path, "example.com.", logger); err != nil {
		t.Fatalf("ParseFile error: %v", err)
	}

	if n := obs.FilterMessage(msgDuplicateSummary).Len(); n != 0 {
		t.Errorf("summary entries for duplicate-free zone: got %d, want 0", n)
	}
	if n := obs.FilterMessage(msgDiscardDuplicate).Len(); n != 0 {
		t.Errorf("per-record DEBUG for duplicate-free zone: got %d, want 0", n)
	}
}

// TestParseFile_BindIdiomsInNestedInclude covers what the zone parser itself
// rejects: lower-case directives, also inside included files, an include from a
// sibling directory, and SvcParams listed out of key order.
func TestParseFile_BindIdiomsInNestedInclude(t *testing.T) {
	dir := t.TempDir()
	write := func(name, content string) {
		t.Helper()
		path := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("shared/inner.zone", "$ttl 60\nsvc IN HTTPS 1 . port=8443 alpn=h2 mandatory=port,alpn\n")
	write("shared/outer.zone", "$origin sub.example.com.\n$include \"inner.zone\"\nplain IN A 192.0.2.7\n")
	write("zones/main.zone", "$ttl 300\n@ IN SOA ns1 admin 1 2 3 4 5\n$include \"../shared/outer.zone\" ; comment\n")

	z, err := ParseFile(filepath.Join(dir, "zones/main.zone"), "example.com.", nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := z.Lookup("plain.sub.example.com.", dns.TypeA); len(got) != 1 || got[0].Header().TTL != 300 {
		t.Errorf("plain.sub = %v, want one A with the outer TTL 300", got)
	}
	svc := z.Lookup("svc.sub.example.com.", dns.TypeHTTPS)
	if len(svc) != 1 || svc[0].Header().TTL != 60 {
		t.Fatalf("svc.sub = %v, want one HTTPS with TTL 60", svc)
	}
	if err := (&dns.Msg{Answer: svc}).Pack(); err != nil {
		t.Errorf("record cannot be served: %v", err)
	}
	if got, want := svc[0].Data().String(), `1 . mandatory="alpn,port" alpn="h2" port="8443"`; got != want {
		t.Errorf("RDATA = %s, want %s", got, want)
	}
}
