package workload_test

import (
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/chenwei791129/ShadowDNS/test/benchmark/dataset"
	"github.com/chenwei791129/ShadowDNS/test/benchmark/workload"
	"github.com/miekg/dns"
)

func read(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func prepare(t *testing.T, dir string, m dataset.Manifest, scenario, distribution, qtype string) string {
	t.Helper()
	path, got, err := workload.Prepare(dir, m, scenario, distribution)
	if err != nil {
		t.Fatal(err)
	}
	if !filepath.IsAbs(path) || got != qtype {
		t.Fatalf("%s: got path %q type %s, want absolute path and %s", scenario, path, got, qtype)
	}
	return read(t, path)
}

func TestMixed(t *testing.T) {
	for _, profile := range []string{"tiny", "small"} {
		t.Run(profile, func(t *testing.T) {
			alias, standalone := t.TempDir(), t.TempDir()
			m, err := dataset.Generate(t.Context(), alias, profile, "alias", 42)
			if err != nil {
				t.Fatal(err)
			}
			s, err := dataset.Generate(t.Context(), standalone, profile, "standalone", 42)
			if err != nil {
				t.Fatal(err)
			}
			weights := map[string]int{"direct": 6, "cname": 7, "multi": 3, "nxdomain": 2, "nodata": 1, "wildcard": 1}
			source := make(map[string]string)
			for scenario := range weights {
				for name := range strings.FieldsSeq(read(t, filepath.Join(alias, "queries", scenario+".txt"))) {
					source[name] = scenario
				}
			}
			config := read(t, filepath.Join(alias, "shadowdns.yaml"))
			uniform := prepare(t, alias, m, "mixed", "uniform", "A")
			hotspot := prepare(t, alias, m, "mixed", "hotspot", "A")
			for distribution, data := range map[string]string{"uniform": uniform, "hotspot": hotspot} {
				if data != prepare(t, standalone, s, "mixed", distribution, "A") {
					t.Fatalf("%s differs across modes", distribution)
				}
				if data == "" {
					t.Fatal("empty workload")
				}
				for batch := range slices.Chunk(strings.Fields(data), 20) {
					got := make(map[string]int)
					for _, name := range batch {
						got[source[name]]++
					}
					if !maps.Equal(got, weights) {
						t.Fatalf("%s: wrong block weights: %v", distribution, got)
					}
				}
			}
			for scenario := range weights {
				checkPools(t, config, uniform, hotspot, func(name string) bool { return source[name] == scenario })
			}
		})
	}
}

// Classify actual zones from the alias config, independently of the input order.
func checkPools(t *testing.T, config, uniform, hotspot string, include func(string) bool) {
	t.Helper()
	var selected map[bool]map[string]int
	for distribution, data := range []string{uniform, hotspot} {
		counts := map[bool]map[string]int{true: {}, false: {}}
		roots, total := 0, 0
		for name := range strings.FieldsSeq(data) {
			if !include(name) {
				continue
			}
			start, _ := dns.PrevLabel(name, 3)
			root := !strings.Contains(config, "      - "+strings.TrimSuffix(name[start:], ".")+"\n")
			counts[root][name]++
			total++
			if root {
				roots++
			}
		}
		if total == 0 || roots*10 != total*3 {
			t.Fatalf("got %d/%d roots, want 30%%", roots, total)
		}
		for root, pool := range counts {
			freq := slices.Sorted(maps.Values(pool))
			if distribution == 0 {
				if freq[0] != freq[len(freq)-1] {
					t.Fatalf("root=%t: uneven uniform sample: %v", root, freq)
				}
				continue
			}
			if !maps.EqualFunc(pool, selected[root], func(int, int) bool { return true }) {
				t.Fatalf("root=%t: different names across distributions", root)
			}
			hot, all := 0, 0
			for i, n := range freq {
				all += n
				if i >= len(freq)-(len(freq)+2)/5 {
					hot += n
				}
			}
			if hot*5 != all*4 {
				t.Fatalf("root=%t: got %d/%d hot queries, want 80%%", root, hot, all)
			}
		}
		selected = counts
	}
}

func TestIndividualScenarios(t *testing.T) {
	dir := t.TempDir()
	m, err := dataset.Generate(t.Context(), dir, "tiny", "alias", 42)
	if err != nil {
		t.Fatal(err)
	}
	config := read(t, filepath.Join(dir, "shadowdns.yaml"))
	for scenario, qtype := range map[string]string{
		"direct": "A", "cname": "A", "multi": "A", "nxdomain": "A", "nodata": "A", "wildcard": "A",
		"aaaa": "AAAA", "txt": "TXT", "mx": "MX", "ns": "NS", "soa": "SOA",
	} {
		t.Run(scenario, func(t *testing.T) {
			path := filepath.Join(dir, "queries", scenario+".txt")
			source := read(t, path)
			uniform := prepare(t, dir, m, scenario, "uniform", qtype)
			hotspot := prepare(t, dir, m, scenario, "hotspot", qtype)
			if read(t, path) != source || !slices.Equal(slices.Sorted(strings.FieldsSeq(source)), slices.Sorted(strings.FieldsSeq(uniform))) {
				t.Fatal("changed input or uniform name set")
			}
			checkPools(t, config, uniform, hotspot, func(string) bool { return true })
		})
	}
}

func TestInvalidInputs(t *testing.T) {
	dir := t.TempDir()
	m, err := dataset.Generate(t.Context(), dir, "tiny", "alias", 42)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "queries/direct.txt"), []byte("example.test.\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range [][2]string{{"unknown", "uniform"}, {"cname", "unknown"}, {"direct", "uniform"}, {"mixed", "hotspot"}} {
		if _, _, err := workload.Prepare(dir, m, tc[0], tc[1]); err == nil {
			t.Fatalf("accepted %v", tc)
		}
	}
}
