package runner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/chenwei791129/ShadowDNS/test/benchmark/dataset"
	"github.com/chenwei791129/ShadowDNS/test/benchmark/load"
)

// Exercise load.Run without sending DNS. A second invocation fails the test.
func soakConfig(t *testing.T) load.Config {
	t.Helper()
	dir := t.TempDir()
	bin, queries := filepath.Join(dir, "client"), filepath.Join(dir, "queries")
	t.Setenv("SOAK_RUN", filepath.Join(dir, "started"))
	const client = `#!/bin/bash
set -euC
echo started > "${SOAK_RUN}"
for arg in --duration=1s --rate-limit=100 --ecs=192.0.2.0/28; do
  [[ " $* " == *" ${arg} "* ]] || exit 2
done
echo histogram > 0.csv
echo '{}'
`
	if err := os.WriteFile(bin, []byte(client), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(queries, []byte("example.test.\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return load.Config{Binary: bin, QueryFile: queries, Address: "127.0.0.1:5353", QType: "A",
		Transport: "udp", Concurrency: 1, Rate: 100, Duration: time.Second,
		Views: []dataset.View{{ECS: "192.0.2.0/28"}}}
}

func TestSoakShortRun(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/metrics" {
			t.Errorf("unexpected path %q", r.URL.Path)
		}
		n := calls.Add(1)
		_, _ = fmt.Fprintf(w, "# TYPE shadowdns_build_info gauge\nshadowdns_build_info{version=\"v1.2.%d\",goversion=\"go1.27.4\"} 1\n", n)
		_, _ = fmt.Fprintf(w, `process_cpu_seconds_total 1
# TYPE go_gc_duration_seconds summary
go_gc_duration_seconds_count %[1]d
go_gc_duration_seconds_sum %[1]d
go_memstats_heap_alloc_bytes %[1]d
go_goroutines %[2]d
`, n, 5-n)
	}))
	defer server.Close()
	cfg := soakConfig(t)
	var s SoakResult
	result, err := s.Run(t.Context(), cfg, os.Getpid(), server.URL+"/metrics")
	if err != nil || len(result.Inputs) != 1 || calls.Load() != 2 || s.SampleCount != 2 ||
		len(s.Samples) != 2 || s.IntervalMS != 5000 || s.RetainEvery != 1 || len(s.InvalidReasons) != 0 {
		t.Fatalf("short soak: %+v, %v", s, err)
	}
	r := Result{Soak: &s}
	versions := r.ServerVersions()
	if goVersion := versions.Go.Or(nil); versions.Server.Or(new("dev")) != nil || goVersion == nil || *goVersion != "go1.27.4" {
		t.Errorf("lost conflicting soak versions: %v", versions)
	}
	if peak := s.retainedPeakRSS(); peak != nil {
		t.Fatalf("endpoint-only soak reported an active peak of %d bytes", *peak)
	}
	first, last := s.Samples[0], s.Samples[1]
	if first.CPUCores != nil || last.CPUCores == nil || *last.CPUCores != 0 || last.Elapsed <= first.Elapsed || first.RSSBytes == nil || last.RSSBytes == nil {
		t.Fatalf("invalid samples: %+v", s.Samples)
	}
	want := SoakTrend{
		RSSBytes: new(float64(*last.RSSBytes) - float64(*first.RSSBytes)),
		GCCount:  new(1.0), GCPauseSeconds: new(1.0), HeapAllocBytes: new(1.0), Goroutines: new(-1.0),
	}
	if !reflect.DeepEqual(s.Trend, want) {
		t.Fatalf("invalid changes: %+v", s.Trend)
	}
}

func TestSoakPeakUsesLoadWindow(t *testing.T) {
	start := time.Now()
	end := start.Add(soakInterval)
	s := SoakResult{active: window{start, end}, Samples: []SoakSample{
		{RSSBytes: new(uint64(100)), rssRead: window{start.Add(-2 * time.Second), start.Add(-time.Second)}},
		{RSSBytes: new(uint64(90)), rssRead: window{start.Add(-time.Second), start}},
		{rssRead: window{start, start.Add(time.Second)}, Elapsed: 2 * soakInterval},
		{RSSBytes: new(uint64(70)), rssRead: window{end.Add(-time.Second), end}},
		{RSSBytes: new(uint64(110)), rssRead: window{end, end.Add(time.Second)}},
	}}
	if peak := s.retainedPeakRSS(); peak != nil {
		t.Fatalf("no valid retained reading, got %d bytes", *peak)
	}
	s.Samples[2].RSSBytes = new(uint64(20))
	if peak := s.retainedPeakRSS(); peak == nil || *peak != 20 {
		t.Fatalf("expected the in-load RSS despite a later scrape, got %v", peak)
	}
}

func TestSoakUnavailable(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "private detail", http.StatusServiceUnavailable)
	}))
	defer server.Close()
	var s SoakResult
	if _, err := s.Run(t.Context(), soakConfig(t), -1, server.URL+"/private"); err != nil {
		t.Fatal(err)
	}
	if s.ScrapeFailures != 2 || !slices.Equal(s.InvalidReasons, []string{"soak_scrape_failed"}) || s.Trend != (SoakTrend{}) {
		t.Fatalf("unexpected failure summary: %+v", s)
	}
	data, err := json.Marshal(s)
	if err != nil || strings.Contains(string(data), "private") || strings.Contains(string(data), server.URL) {
		t.Fatalf("unsafe report: %s, %v", data, err)
	}
	for _, key := range []string{"rss_bytes", "process_cpu_seconds_total", "interval_cpu_cores", "heap_alloc_bytes", "gc_count", "gc_pause_seconds_total", "goroutines"} {
		if strings.Count(string(data), `"`+key+`":null`) < 2 {
			t.Errorf("missing null for %s", key)
		}
	}
}

func TestSoakCancelScrape(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cancel()
		<-r.Context().Done()
	}))
	defer server.Close()
	var s SoakResult
	_, err := s.Run(ctx, soakConfig(t), -1, server.URL)
	if !errors.Is(err, context.Canceled) || s.ScrapeFailures != 0 || s.SampleCount != 0 {
		t.Fatalf("canceled scrape: %+v, %v", s, err)
	}
}

func TestSoakRequiresFixedRateMixedECS(t *testing.T) {
	views := []dataset.View{{ECS: "192.0.2.0/28"}}
	for _, invalid := range []load.Config{
		{Views: views, QType: "A"},
		{Rate: 100, QType: "A"},
		{Views: views, Rate: 100, QType: "TXT"},
	} {
		var s SoakResult
		if _, err := s.Run(t.Context(), invalid, -1, ""); err == nil || s.SampleCount != 0 {
			t.Fatal("expected invalid workload to be rejected before sampling")
		}
	}
}

func TestSoakBoundedSamples(t *testing.T) {
	s := SoakResult{RetainEvery: 2}
	s.record(SoakSample{}, true)
	for tick := 1; tick <= 3*maxSoakTicks; tick++ {
		s.record(SoakSample{Elapsed: time.Duration(tick) * soakInterval}, false)
	}
	s.record(SoakSample{Elapsed: 24 * time.Hour}, true)
	if len(s.Samples) != maxSoakTicks+2 || s.SampleCount != 3*maxSoakTicks+2 ||
		s.Samples[1].Elapsed != 2*soakInterval || s.Samples[len(s.Samples)-1].Elapsed != 24*time.Hour {
		t.Fatal("expected evenly spaced samples and both endpoints")
	}
}
