package runner

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"
	"time"
)

func TestSuiteConfiguration(t *testing.T) {
	cfg := ThroughputOptions{DNSPyre: os.Args[0], Scenario: "mixed", Transport: "udp", Concurrency: 16, Rate: 100, Duration: time.Second}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	opts := Options{Binary: os.Args[0], Profile: "small"}
	for _, p := range []int{0, 1, 100} {
		r, err := Reload(ctx, opts, cfg, p)
		if !errors.Is(err, context.Canceled) || r.Reload == nil || r.Reload.Percent != p || r.Soak != nil || r.Throughput.Distribution != "hotspot" {
			t.Fatalf("reload %d: %+v (%v)", p, r, err)
		}
	}
	r, err := Soak(ctx, opts, cfg)
	if !errors.Is(err, context.Canceled) || r.Soak == nil || r.Reload != nil || r.Throughput.Distribution != "hotspot" {
		t.Fatalf("soak: %+v (%v)", r, err)
	}
}

func TestReloadRequiresMixedAcrossViews(t *testing.T) {
	cfg := ThroughputOptions{DNSPyre: os.Args[0], Scenario: "direct", Transport: "udp", Concurrency: 1, Duration: time.Second}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	opts := Options{Binary: os.Args[0], Profile: "small"}
	if _, err := Reload(ctx, opts, cfg, 0); err == nil || !strings.Contains(err.Error(), "--scenario mixed") {
		t.Fatalf("multi-view direct reload: %v", err)
	}
	opts.Profile = "tiny"
	if _, err := Reload(ctx, opts, cfg, 0); !errors.Is(err, context.Canceled) {
		t.Fatalf("single-view direct reload: %v", err)
	}
}

func TestRetainedSoakPeak(t *testing.T) {
	start := time.Now()
	s := SoakResult{Samples: []SoakSample{
		{RSSBytes: new(uint64(23)), rssRead: window{start, start.Add(time.Second)}},
		{RSSBytes: new(uint64(99))},
		{rssRead: window{start.Add(2 * time.Second), start.Add(3 * time.Second)}},
		{RSSBytes: new(uint64(7)), rssRead: window{start.Add(4 * time.Second), start.Add(5 * time.Second)}},
	}}
	if s.retainedPeakRSS() != nil {
		t.Fatal("reported an RSS peak without a load window")
	}
	s.active = window{start, start.Add(6 * time.Second)}
	if peak := s.retainedPeakRSS(); peak == nil || *peak != 23 {
		t.Fatalf("wrong retained peak: %v", peak)
	}
}
