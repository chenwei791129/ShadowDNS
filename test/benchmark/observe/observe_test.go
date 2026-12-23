package observe

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/chenwei791129/ShadowDNS/test/benchmark/dataset"
)

func TestRSS(t *testing.T) {
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		t.Skip("unsupported platform")
	}
	if n, err := RSS(t.Context(), os.Getpid()); err != nil || n < 1<<20 {
		t.Fatalf("RSS(self) = %d bytes, %v", n, err)
	}
	if _, err := RSS(t.Context(), 0); err == nil {
		t.Fatal("accepted PID 0")
	}
}

func TestDarwinRSSDeadline(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("only Darwin samples with ps")
	}
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "ps"), []byte("#!/bin/bash\nexec /bin/sleep 10\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := RSS(ctx, os.Getpid()); !errors.Is(err, context.Canceled) {
		t.Fatalf("ps ignored cancellation: %v", err)
	}
	ctx, stop := context.WithTimeout(t.Context(), 3*time.Second)
	defer stop()
	if _, err := RSS(ctx, os.Getpid()); !errors.Is(err, context.DeadlineExceeded) || ctx.Err() != nil {
		t.Fatalf("ps did not enforce its own timeout: %v (parent: %v)", err, ctx.Err())
	}
}

func metricsURL(t *testing.T, status int, body string) string {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/metrics" {
			http.NotFound(w, r)
			return
		}
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(server.Close)
	return server.URL + "/metrics"
}

func TestScrape(t *testing.T) {
	url := metricsURL(t, 200, `# TYPE process_cpu_seconds_total counter
process_cpu_seconds_total 1.5
# TYPE go_memstats_heap_alloc_bytes gauge
go_memstats_heap_alloc_bytes 4096
# TYPE go_gc_duration_seconds summary
go_gc_duration_seconds{quantile="0.5"} 0.001
go_gc_duration_seconds_sum 0.02
go_gc_duration_seconds_count 3
# TYPE go_goroutines gauge
go_goroutines 11
# TYPE shadowdns_zones_loaded gauge
shadowdns_zones_loaded{view="first"} 3
shadowdns_zones_loaded{view="last"} 3
# TYPE shadowdns_zones_backup gauge
shadowdns_zones_backup{view="first"} 7
shadowdns_zones_backup{view="last"} 7
# TYPE shadowdns_dns_view_selected_total counter
shadowdns_dns_view_selected_total{ecs_geo="false",view="last"} 45
shadowdns_dns_view_selected_total{view="first",ecs_geo="true"} 44
shadowdns_dns_view_selected_total{ecs_geo="true",view="last"} 44
# TYPE shadowdns_dns_ecs_queries_total counter
shadowdns_dns_ecs_queries_total{family="ipv4",status="valid"} 88
shadowdns_dns_ecs_queries_total{family="ipv4",status="malformed"} 4
shadowdns_dns_ecs_queries_total{family="ipv6",status="valid"} 6
`)
	s, err := Scrape(t.Context(), url)
	if err != nil {
		t.Fatal(err)
	}
	if s.At.IsZero() || s.CPUSeconds == nil || *s.CPUSeconds != 1.5 || s.HeapAllocBytes == nil || *s.HeapAllocBytes != 4096 ||
		s.GCCount == nil || *s.GCCount != 3 || s.GCPauseSeconds == nil || *s.GCPauseSeconds != 0.02 || s.Goroutines == nil || *s.Goroutines != 11 {
		t.Fatalf("unexpected runtime metrics: %+v", s)
	}
	if s.ECSIPv4Valid == nil || *s.ECSIPv4Valid != 88 || s.ViewSelected["last"] != 45 || s.ViewSelectedECS["last"] != 44 {
		t.Fatalf("unexpected ECS metrics: %+v", s)
	}
	m := dataset.Manifest{Zones: 10, Roots: 3, Views: []dataset.View{{Name: "first"}, {Name: "last"}}}
	before := Snapshot{
		ViewSelected:    map[string]float64{"last": 23},
		ViewSelectedECS: map[string]float64{"first": 22, "last": 22},
		ECSIPv4Valid:    new(44.0),
	}
	if err := s.Validate(before, m, true, 22); err != nil {
		t.Fatal(err)
	}
	ready := Snapshot{ViewSelected: map[string]float64{"last": 1}}
	before.ZonesLoaded, before.ZonesBackup = s.ZonesLoaded, s.ZonesBackup
	if err := before.Validate(ready, m, true, 22); err != nil {
		t.Fatalf("first check with lazy ECS counters: %v", err)
	}
	if err := before.Validate(before, m, true, 0); err != nil {
		t.Fatalf("idle: %v", err)
	}
	for name, change := range map[string]func(*Snapshot){
		"wrong roots":       func(s *Snapshot) { s.ZonesLoaded["first"]++ },
		"wrong backups":     func(s *Snapshot) { s.ZonesBackup["last"]-- },
		"extra view":        func(s *Snapshot) { s.ZonesLoaded["other"] = 3 },
		"no fallback":       func(s *Snapshot) { delete(s.ViewSelected, "last") },
		"missing ECS hit":   func(s *Snapshot) { delete(s.ViewSelectedECS, "last") },
		"no ECS counter":    func(s *Snapshot) { s.ECSIPv4Valid = nil },
		"stale fallback":    func(s *Snapshot) { s.ViewSelected["last"] = 23 },
		"partial fallback":  func(s *Snapshot) { s.ViewSelected["last"]-- },
		"stale ECS view":    func(s *Snapshot) { s.ViewSelectedECS["first"] = 22 },
		"partial ECS view":  func(s *Snapshot) { s.ViewSelectedECS["last"]-- },
		"stale valid ECS":   func(s *Snapshot) { s.ECSIPv4Valid = new(44.0) },
		"partial valid ECS": func(s *Snapshot) { (*s.ECSIPv4Valid)-- },
	} {
		t.Run(name, func(t *testing.T) {
			s, err := Scrape(t.Context(), url)
			if err != nil {
				t.Fatal(err)
			}
			change(&s)
			if err := s.Validate(before, m, true, 22); err == nil {
				t.Fatal("accepted invalid snapshot")
			}
		})
	}
}

func TestFallbackAndMissingMetrics(t *testing.T) {
	url := metricsURL(t, 200, `process_cpu_seconds_total NaN
# TYPE go_gc_duration_seconds summary
go_gc_duration_seconds_count 0
shadowdns_zones_loaded{view="a"} 10
shadowdns_zones_loaded{view="b"} 10
shadowdns_zones_backup{view="a"} 0
shadowdns_zones_backup{view="b"} 0
shadowdns_dns_view_selected_total{view="b",ecs_geo="false"} 23
`)
	s, err := Scrape(t.Context(), url)
	if err != nil {
		t.Fatal(err)
	}
	m := dataset.Manifest{Zones: 10, Roots: 10, Views: []dataset.View{{Name: "a"}, {Name: "b"}}}
	before := Snapshot{ViewSelected: map[string]float64{"b": 1}}
	if err := s.Validate(before, m, false, 22); err != nil {
		t.Fatal(err)
	}
	b, err := json.Marshal(s)
	if err != nil || !strings.Contains(string(b), `"process_cpu_seconds_total":null`) || s.HeapAllocBytes != nil ||
		s.GCCount == nil || *s.GCCount != 0 || s.GCPauseSeconds != nil || s.Goroutines != nil || s.ECSIPv4Valid != nil {
		t.Fatalf("missing metrics must not be reported as zero: %s, %v", b, err)
	}
	delete(s.ZonesBackup, "a")
	if err := s.Validate(before, m, false, 22); err == nil {
		t.Fatal("missing backup gauge counted as zero")
	}
}

func TestScrapeServerVersion(t *testing.T) {
	const header = "# TYPE shadowdns_build_info gauge\n"
	const dev = "shadowdns_build_info{version=\"dev\",goversion=\"go1.27.4\"} 1\n"
	const release = "shadowdns_build_info{version=\"v1.2.3\"} 1\n"
	for _, tc := range []struct{ body, want, wantGo string }{
		{header + dev, "dev", "go1.27.4"},
		{header + release, "v1.2.3", ""},
		{header + "shadowdns_build_info{version=\"v1.2.3-rc.1\"} 1\n", "v1.2.3-rc.1", ""},
		{"", "", ""},
		{dev, "", ""},
		{header + dev + release, "", ""},
		{header + "shadowdns_build_info{version=\"dev\",goversion=\"go1.27.4\"} 0\n", "", ""},
		{header + "shadowdns_build_info{version=\"v1.2.3-private.example\",goversion=\"go1.27.4\"} 1\n", "", "go1.27.4"},
		{header + "shadowdns_build_info{version=\"v0.0.0-20261222123456-0123456789ab\"} 1\n", "", ""},
	} {
		s, err := Scrape(t.Context(), metricsURL(t, 200, tc.body))
		if err != nil || s.ServerVersion != tc.want || s.GoVersion != tc.wantGo {
			t.Errorf("scrape %q: got %q/%q, %v; want %q/%q", tc.body, s.ServerVersion, s.GoVersion, err, tc.want, tc.wantGo)
		}
	}
}

func TestReloadCounters(t *testing.T) {
	const success = "shadowdns_reload_total{result=\"success\"} 3\n"
	s, err := Scrape(t.Context(), metricsURL(t, 200, success+"shadowdns_reload_total{result=\"failure\"} 0\n"))
	if err != nil || s.ReloadSuccess == nil || *s.ReloadSuccess != 3 || s.ReloadFailure == nil || *s.ReloadFailure != 0 {
		t.Fatal("missing reload observations")
	}
	s, err = Scrape(t.Context(), metricsURL(t, 200, success))
	if err != nil || s.ReloadFailure != nil {
		t.Fatal("absent reload failure series counted as zero")
	}
	if _, err = Scrape(t.Context(), metricsURL(t, 200, "shadowdns_reload_total{result=\"success\"} 1.5\n")); err == nil {
		t.Fatal("accepted fractional reload counter")
	}
}

func TestScrapeErrors(t *testing.T) {
	for _, url := range []string{metricsURL(t, 503, ""), metricsURL(t, 200, "not a metric\n")} {
		if _, err := Scrape(t.Context(), url); err == nil {
			t.Fatal("expected scrape error")
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := Scrape(ctx, metricsURL(t, 200, "")); !errors.Is(err, context.Canceled) {
		t.Fatalf("got %v, want context cancellation", err)
	}
}
