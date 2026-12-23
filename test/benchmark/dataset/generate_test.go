package dataset

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/miekg/dns"
)

func TestScale(t *testing.T) {
	for _, want := range []struct {
		profile             string
		zones, views, total int
	}{
		{"tiny", 10, 1, 10000},
		{"small", 100, 3, 300000},
		{"medium", 1000, 5, 5000000},
		{"large", 5000, 7, 42000000},
		{"xlarge", 10000, 7, 84000000},
	} {
		if views, err := ViewCount(want.profile); err != nil || views != want.views {
			t.Errorf("ViewCount(%q) = %d, %v; want %d", want.profile, views, err, want.views)
		}
		p := profiles[want.profile]
		zones := p.layout(42)
		total, roots := 0, 0
		for _, z := range zones {
			total += z.count * p.views
			if z.name == z.root {
				roots++
			}
		}
		if want.profile != "tiny" && roots*100 != want.zones*13 {
			t.Errorf("%s: got %d roots, want 13%%", want.profile, roots)
		}
		if len(zones) != want.zones || p.views != want.views || total != want.total {
			t.Errorf("%s: got %d zones, %d views, %d RR", want.profile, len(zones), p.views, total)
		}
	}
}

func TestUnknownProfile(t *testing.T) {
	_, err := ViewCount("unknown")
	_, genErr := Generate(t.Context(), "", "unknown", "alias", 42)
	if err == nil || genErr == nil || err.Error() != genErr.Error() {
		t.Fatalf("ViewCount: %v, Generate: %v", err, genErr)
	}
}

func readFile(t *testing.T, dir, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(dir, path))
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func tiny(t *testing.T, mode string, seed int64) (string, Manifest) {
	t.Helper()
	dir := t.TempDir()
	m, err := Generate(t.Context(), dir, "tiny", mode, seed)
	if err != nil {
		t.Fatal(err)
	}
	return dir, m
}

func TestGenerateCanceled(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	dir := t.TempDir()
	if _, err := Generate(ctx, dir, "tiny", "alias", 42); !errors.Is(err, context.Canceled) {
		t.Fatalf("Generate: %v", err)
	}
	files := make(checksums)
	if err := files.writeZones(ctx, dir, profiles["tiny"].layout(42), 1, &Manifest{}); !errors.Is(err, context.Canceled) {
		t.Fatalf("writeZones: %v", err)
	}
	if entries, err := os.ReadDir(dir); err != nil || len(entries) != 0 {
		t.Fatalf("wrote after cancellation: %v (%v)", entries, err)
	}
}

func TestGenerateSymlinkParent(t *testing.T) {
	bench, runs := t.TempDir(), t.TempDir()
	v1 := filepath.Join(runs, "v1")
	unrelated := filepath.Join(bench, "next")
	for _, dir := range []string{v1, unrelated} {
		if err := os.Mkdir(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(unrelated, "named.conf"), []byte("keep"), 0o644); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(bench, "current")
	if err := os.Symlink(v1, link); err != nil {
		t.Fatal(err)
	}

	out := link + "/../next" // Join would remove the symlink before traversal.
	if _, err := Generate(t.Context(), out, "tiny", "alias", 42); err != nil {
		t.Fatal(err)
	}
	if string(readFile(t, unrelated, "named.conf")) != "keep" {
		t.Fatal("overwrote the unrelated named.conf")
	}
	actual := filepath.Join(runs, "next")
	before := readFile(t, actual, "named.conf")
	if _, err := Generate(t.Context(), out, "tiny", "standalone", 42); err == nil || err.Error() != "output directory is not empty" {
		t.Fatalf("expected non-empty output rejection, got %v", err)
	}
	if !bytes.Equal(readFile(t, actual, "named.conf"), before) {
		t.Error("rejected generation changed the output named.conf")
	}
	if string(readFile(t, unrelated, "named.conf")) != "keep" {
		t.Error("rejected generation changed the unrelated named.conf")
	}
}

func TestReproducible(t *testing.T) {
	a, first := tiny(t, "alias", 42)
	b, second := tiny(t, "alias", 42)
	_, other := tiny(t, "alias", 43)
	if first.ContentSHA256 != second.ContentSHA256 || first.ContentSHA256 == other.ContentSHA256 {
		t.Fatal("dataset digest is not reproducible or does not depend on the seed")
	}
	h := sha256.New()
	err := fs.WalkDir(os.DirFS(a), ".", func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		data := readFile(t, a, path)
		if !bytes.Equal(data, readFile(t, b, path)) {
			t.Errorf("different bytes for %s", path)
		}
		if path != "manifest.json" {
			_, _ = fmt.Fprintf(h, "%x  %s\n", sha256.Sum256(data), path)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := fmt.Sprintf("%x", h.Sum(nil)); got != first.ContentSHA256 {
		t.Fatalf("digest of generated files %s != manifest %s", got, first.ContentSHA256)
	}
}

func parseZone(t *testing.T, dir, file, origin string) map[string]dns.RR {
	t.Helper()
	path := "zones/view0-" + file
	parser := dns.NewZoneParser(bytes.NewReader(readFile(t, dir, path)), origin+".", path)
	records := make(map[string]dns.RR)
	for rr, ok := parser.Next(); ok; rr, ok = parser.Next() {
		h := rr.Header()
		key := h.Name + " " + dns.TypeToString[h.Rrtype]
		if _, ok := dns.IsDomainName(h.Name); !ok || !dns.IsSubDomain(origin+".", h.Name) || records[key] != nil {
			t.Fatalf("invalid owner or duplicate: %s", key)
		}
		records[key] = rr
	}
	if err := parser.Err(); err != nil {
		t.Fatal(err)
	}
	return records
}

func TestTinyEquivalent(t *testing.T) {
	alias, a := tiny(t, "alias", 42)
	standalone, s := tiny(t, "standalone", 42)
	if a.Roots != 3 || s.Roots != 10 || a.LogicalRR != 10000 || s.LogicalRR != a.LogicalRR ||
		a.SourceRR != 3607 || s.SourceRR != s.LogicalRR {
		t.Fatalf("unexpected counts: %+v %+v", a, s)
	}
	all := make(map[string]dns.RR)
	zones := profiles["tiny"].layout(42)
	for _, z := range zones {
		// Parse the root relative to the requested origin to model the
		// in-bailiwick rewrite, then apply the only permitted input delta.
		got := parseZone(t, alias, z.root, z.name)
		if z.name != z.root {
			overrides := parseZone(t, alias, z.name, z.name)
			key := z.name + ". TXT"
			if len(overrides) != 1 || overrides[key] == nil || overrides[key].String() == got[key].String() {
				t.Fatalf("expected one distinct TXT override in %s", z.name)
			}
			got[key] = overrides[key]
		}
		want := parseZone(t, standalone, z.name, z.name)
		if len(got) != z.count || len(want) != z.count {
			t.Fatalf("%s: got %d alias and %d standalone RR, want %d", z.name, len(got), len(want), z.count)
		}
		for key, rr := range want {
			if got[key] == nil || got[key].String() != rr.String() {
				t.Fatalf("alias %v != standalone %v", got[key], rr)
			}
			all[key] = rr
		}
	}
	checkDistribution(t, all, a.Zones)
	checkQueries(t, alias, standalone, zones, all)
}

func TestSmallDistribution(t *testing.T) {
	alias, standalone := t.TempDir(), t.TempDir()
	m, err := Generate(t.Context(), alias, "small", "alias", 42)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Generate(t.Context(), standalone, "small", "standalone", 42); err != nil {
		t.Fatal(err)
	}
	config := string(readFile(t, alias, "shadowdns.yaml"))
	if strings.Count(config, "members:") != 7 || strings.Count(config, "      - ") != 87 {
		t.Fatal("expected seven nonempty groups and six independent roots")
	}
	zones := profiles["small"].layout(42)
	all := make(map[string]dns.RR)
	for _, z := range zones {
		maps.Copy(all, parseZone(t, standalone, z.name, z.name))
		if z.name != z.root {
			continue
		}
		base := readFile(t, alias, "zones/view0-"+z.name)
		for _, v := range m.Views[1:] {
			want := bytes.Replace(base, []byte("probe IN A "+m.Views[0].ProbeA), []byte("probe IN A "+v.ProbeA), 1)
			if !bytes.Equal(want, readFile(t, alias, "zones/"+v.Name+"-"+z.name)) {
				t.Fatalf("unexpected view difference in %s / %s", v.Name, z.name)
			}
		}
	}
	if len(all)*len(m.Views) != m.LogicalRR {
		t.Fatalf("got %d records per view", len(all))
	}
	checkDistribution(t, all, m.Zones)
	checkQueries(t, alias, standalone, zones, all)
}

func checkDistribution(t *testing.T, records map[string]dns.RR, zones int) {
	t.Helper()
	counts := make(map[uint16]int)
	for _, rr := range records {
		counts[rr.Header().Rrtype]++
	}
	n := len(records)
	cname, a, aaaa := counts[dns.TypeCNAME], counts[dns.TypeA], counts[dns.TypeAAAA]
	t.Logf("%d RR: CNAME=%d A=%d AAAA=%d", n, cname, a, aaaa)
	if cname*1000 < 975*n || cname*1000 > 985*n || a*1000 < 10*n || a*1000 > 15*n || aaaa != zones {
		t.Error("unexpected RR distribution")
	}
}

func checkQueries(t *testing.T, alias, standalone string, zones []zone, records map[string]dns.RR) {
	t.Helper()
	isRoot := make(map[string]bool)
	for _, z := range zones {
		isRoot[z.name+"."] = z.name == z.root
	}
	for _, scenario := range []string{"direct", "cname", "multi", "nxdomain", "nodata", "wildcard", "aaaa", "txt", "mx", "ns", "soa"} {
		path := "queries/" + scenario + ".txt"
		data := readFile(t, alias, path)
		if len(data) == 0 || !bytes.Equal(data, readFile(t, standalone, path)) {
			t.Fatalf("empty or inconsistent %s", path)
		}
		seen := make(map[string]bool)
		roots := 0
		for name := range strings.FieldsSeq(string(data)) {
			if _, ok := dns.IsDomainName(name); !ok || !dns.IsFqdn(name) || seen[name] {
				t.Fatalf("invalid or duplicate %s query name %q", scenario, name)
			}
			seen[name] = true
			start, _ := dns.PrevLabel(name, 3)
			if root, ok := isRoot[name[start:]]; !ok {
				t.Fatalf("unknown zone for %s", name)
			} else if root {
				roots++
			}
			qtype := strings.ToUpper(scenario)
			switch scenario {
			case "nxdomain":
				if !strings.HasPrefix(name, "missing") || records[name+" A"] != nil {
					t.Fatalf("expected absent name %s", name)
				}
				continue
			case "nodata":
				if records[name+" A"] != nil {
					t.Fatalf("unexpected A for %s", name)
				}
				qtype = "AAAA"
			case "wildcard":
				_, suffix, _ := strings.Cut(name, ".")
				name, qtype = "*."+suffix, "A"
			case "direct", "cname", "multi":
				hops := 0
				for records[name+" CNAME"] != nil && hops < 4 {
					name = records[name+" CNAME"].(*dns.CNAME).Target
					hops++
				}
				if scenario == "direct" && hops != 0 || scenario == "cname" && hops != 1 || scenario == "multi" && hops < 2 {
					t.Fatalf("%s: unexpected chain depth %d", scenario, hops)
				}
				qtype = "A"
			}
			if records[name+" "+qtype] == nil {
				t.Fatalf("%s: missing %s %s", scenario, name, qtype)
			}
		}
		if roots*10 != len(seen)*3 {
			t.Fatalf("%s: %d/%d root queries, want 30%%", scenario, roots, len(seen))
		}
	}
}
