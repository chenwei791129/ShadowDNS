package runner

import (
	"context"
	"errors"
	"time"

	"github.com/chenwei791129/ShadowDNS/test/benchmark/load"
	"github.com/chenwei791129/ShadowDNS/test/benchmark/observe"
)

const (
	soakInterval = 5 * time.Second
	maxSoakTicks = 4096 // Retain both endpoints in addition to periodic samples.
)

type SoakResult struct {
	IntervalMS     int64        `json:"sample_interval_ms"`
	SampleCount    int          `json:"sample_count"`
	RetainEvery    int          `json:"retain_every_n_ticks"`
	ScrapeFailures int          `json:"scrape_failures"`
	Samples        []SoakSample `json:"samples"`
	Trend          SoakTrend    `json:"endpoint_change"`
	InvalidReasons []string     `json:"invalid_reasons"`

	active   window
	versions Versions
}

type SoakSample struct {
	Elapsed        time.Duration `json:"elapsed_ns"`
	RSSBytes       *uint64       `json:"rss_bytes"`
	CPUSeconds     *float64      `json:"process_cpu_seconds_total"`
	CPUCores       *float64      `json:"interval_cpu_cores"`
	HeapAllocBytes *float64      `json:"heap_alloc_bytes"`
	GCCount        *uint64       `json:"gc_count"`
	GCPauseSeconds *float64      `json:"gc_pause_seconds_total"`
	Goroutines     *float64      `json:"goroutines"`

	rssRead window
}

// SoakTrend describes changes between the two endpoints, not evidence of a leak.
type SoakTrend struct {
	RSSBytes       *float64 `json:"rss_bytes"`
	HeapAllocBytes *float64 `json:"heap_alloc_bytes"`
	GCCount        *float64 `json:"gc_count"`
	GCPauseSeconds *float64 `json:"gc_pause_seconds"`
	Goroutines     *float64 `json:"goroutines"`
}

// Run brackets a single continuous mixed load, even when shorter than one tick.
func (s *SoakResult) Run(ctx context.Context, cfg load.Config, pid int, url string) (load.Result, error) {
	if cfg.Rate <= 0 || cfg.QType != "A" || len(cfg.Views) == 0 {
		return load.Result{}, errors.New("soak requires mixed ECS queries and a positive rate")
	}
	if cause := context.Cause(ctx); cause != nil {
		return load.Result{}, cause
	}
	*s = SoakResult{
		IntervalMS:     soakInterval.Milliseconds(),
		RetainEvery:    max(1, (int(cfg.Duration/soakInterval)+maxSoakTicks-1)/maxSoakTicks),
		InvalidReasons: []string{},
	}
	start := time.Now()
	var previous observe.Snapshot
	sample := func(ctx context.Context, endpoint bool) {
		read := window{start: time.Now()}
		rss, rssErr := observe.RSS(ctx, pid)
		read.end = time.Now()
		snap, err := observe.Scrape(ctx, url)
		if err == nil {
			s.versions.add(snap)
		}
		if ctx.Err() != nil {
			return // Stopping the sampler is not a failed scrape.
		}
		if err != nil {
			s.ScrapeFailures++
			if s.ScrapeFailures == 1 {
				s.InvalidReasons = append(s.InvalidReasons, "soak_scrape_failed")
			}
		}
		point := SoakSample{
			Elapsed: time.Since(start), CPUSeconds: snap.CPUSeconds, CPUCores: cpuCores(previous, snap),
			HeapAllocBytes: snap.HeapAllocBytes, GCCount: snap.GCCount,
			GCPauseSeconds: snap.GCPauseSeconds, Goroutines: snap.Goroutines,
		}
		if rssErr == nil {
			point.RSSBytes = &rss
			point.rssRead = read
		}
		previous = snap
		s.record(point, endpoint)
	}
	sample(ctx, true)
	sampling, stop := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		tick := time.NewTicker(soakInterval)
		defer tick.Stop()
		for {
			select {
			case <-sampling.Done():
				return
			case <-tick.C:
				sample(sampling, false)
			}
		}
	}()
	s.active.start = time.Now()
	result, err := load.Run(ctx, cfg)
	s.active.end = time.Now()
	stop()
	<-done
	if err != nil {
		return result, err
	}
	sample(ctx, true)
	if cause := context.Cause(ctx); cause != nil {
		return result, cause
	}
	first, last := s.Samples[0], s.Samples[len(s.Samples)-1]
	s.Trend = SoakTrend{
		RSSBytes:       soakDelta(first.RSSBytes, last.RSSBytes),
		HeapAllocBytes: soakDelta(first.HeapAllocBytes, last.HeapAllocBytes),
		GCCount:        soakDelta(first.GCCount, last.GCCount),
		GCPauseSeconds: soakDelta(first.GCPauseSeconds, last.GCPauseSeconds),
		Goroutines:     soakDelta(first.Goroutines, last.Goroutines),
	}
	return result, nil
}

func (s *SoakResult) record(point SoakSample, endpoint bool) {
	s.SampleCount++
	// The first sample precedes tick one; client reporting can overrun the requested duration.
	if endpoint || ((s.SampleCount-1)%s.RetainEvery == 0 && len(s.Samples) <= maxSoakTicks) {
		s.Samples = append(s.Samples, point)
	}
}

func soakDelta[T uint64 | float64](first, last *T) *float64 {
	if first == nil || last == nil {
		return nil
	}
	return new(float64(*last) - float64(*first))
}
