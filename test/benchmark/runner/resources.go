package runner

import (
	"context"
	"time"

	"github.com/chenwei791129/ShadowDNS/test/benchmark/observe"
)

const sampleInterval = 10 * time.Millisecond

// Memory reports sampled peaks, not kernel high-water marks. A null value
// means no successful reading fell inside that window.
type Memory struct {
	IntervalMS int64   `json:"sample_interval_ms"`
	Startup    *uint64 `json:"startup_sampled_peak_bytes"`
	Idle       *uint64 `json:"idle_last_bytes"`
	Active     *uint64 `json:"checks_sampled_peak_bytes"`
	LastError  string  `json:"last_error,omitempty"`
}

type reading struct {
	rssRead window
	bytes   uint64
	err     error
}

func startRSS(ctx context.Context, pid int) func() []reading {
	ctx, stop := context.WithCancel(ctx)
	done := make(chan []reading, 1)
	go func() { done <- sampleRSS(ctx, pid) }()
	return func() []reading {
		stop()
		return <-done
	}
}

func sampleRSS(ctx context.Context, pid int) []reading {
	tick := time.NewTicker(sampleInterval)
	defer tick.Stop()
	var samples []reading
	for {
		read := window{start: time.Now()}
		n, err := observe.RSS(ctx, pid)
		read.end = time.Now()
		if ctx.Err() != nil {
			return samples
		}
		samples = append(samples, reading{read, n, err})
		select {
		case <-ctx.Done():
			return samples
		case <-tick.C:
		}
	}
}

// A long soak may retain only a subset of periodic samples.
func (s *SoakResult) retainedPeakRSS() *uint64 {
	var peak *uint64
	for _, point := range s.Samples {
		// A tick can race load.Run on either side, independently of the metrics scrape.
		if !s.active.containsRead(point.rssRead) {
			continue
		}
		if n := point.RSSBytes; n != nil && (peak == nil || *n > *peak) {
			peak = n
		}
	}
	return peak
}

type window struct {
	start, end time.Time
}

func (w window) contains(at time.Time) bool {
	return !at.IsZero() && !at.Before(w.start) && at.Before(w.end)
}

// A ps invocation can straddle SIGHUP even if it returns during reload.
func (w window) containsRead(read window) bool {
	return w.contains(read.start) && w.contains(read.end)
}

func (w window) peak(samples []reading) *uint64 {
	var peak *uint64
	for _, s := range samples {
		if s.err == nil && w.containsRead(s.rssRead) && (peak == nil || s.bytes > *peak) {
			peak = &s.bytes
		}
	}
	return peak
}

func summarize(samples []reading, ready time.Time, preflight, idle, postflight window) Memory {
	m := Memory{IntervalMS: sampleInterval.Milliseconds()}
	startup := window{end: ready}
	for _, s := range samples {
		switch {
		case s.err != nil:
			m.LastError = "server RSS sample unavailable"
		case startup.containsRead(s.rssRead):
			if m.Startup == nil || s.bytes > *m.Startup {
				m.Startup = &s.bytes
			}
		case idle.containsRead(s.rssRead):
			m.Idle = &s.bytes
		case preflight.containsRead(s.rssRead) || postflight.containsRead(s.rssRead):
			if m.Active == nil || s.bytes > *m.Active {
				m.Active = &s.bytes
			}
		}
	}
	return m
}

func (r *Result) calculateCPU() {
	r.PreflightCPUCores = cpuCores(r.Ready, r.Preflight)
	r.IdleCPUCores = cpuCores(r.Preflight, r.Idle)
	before := r.Idle
	if t := r.Throughput; t != nil {
		t.ServerCPUCores = cpuCores(t.Before, t.After)
		before = t.After
	}
	r.PostflightCPUCores = cpuCores(before, r.Postflight)
}

func cpuCores(before, after observe.Snapshot) *float64 {
	seconds := after.At.Sub(before.At).Seconds()
	if before.CPUSeconds == nil || after.CPUSeconds == nil || seconds <= 0 || *after.CPUSeconds < *before.CPUSeconds {
		return nil
	}
	cores := (*after.CPUSeconds - *before.CPUSeconds) / seconds
	return &cores
}
