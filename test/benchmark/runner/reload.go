package runner

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"syscall"
	"time"

	"github.com/chenwei791129/ShadowDNS/test/benchmark/dataset"
	"github.com/chenwei791129/ShadowDNS/test/benchmark/load"
	"github.com/chenwei791129/ShadowDNS/test/benchmark/observe"
	"github.com/chenwei791129/ShadowDNS/test/benchmark/probe"
	"github.com/chenwei791129/ShadowDNS/test/benchmark/stats"
)

const (
	reloadWindow = 100 * time.Millisecond
	reloadPoll   = 20 * time.Millisecond
)

type ReloadResult struct {
	Percent            int            `json:"change_percent"`
	ZoneFiles          int            `json:"zone_files"`
	Changed            int            `json:"changed_files"`
	ActualPercent      float64        `json:"actual_change_percent"`
	Verified           int            `json:"verified_files"`
	VerifiedChanged    int            `json:"verified_changed_files"`
	Successes          *int64         `json:"reload_success_delta"`
	Failures           *int64         `json:"reload_failure_delta"`
	Elapsed            *time.Duration `json:"signal_to_observation_ns"`
	PeakRSS            *uint64        `json:"sampled_peak_bytes"`
	Baseline           *ReloadSample  `json:"baseline"`
	PreSignalToSuccess *ReloadSample  `json:"last_pre_signal_scrape_to_first_success_observation_traffic"`
	BeforeSuccess      *ReloadSample  `json:"post_signal_pre_success_traffic"`
	During             []ReloadSample `json:"reload_windows"`
	After              *ReloadSample  `json:"after"`
	QPSDropPercent     *float64       `json:"max_response_qps_drop_percent"`
	PeakMeanNS         *float64       `json:"peak_window_mean_server_latency_ns"`
	PeakLatencyLowerNS *int64         `json:"peak_server_latency_lower_bound_ns"`
	Continuous         *bool          `json:"continuous"`
	ContinuityReason   string         `json:"continuity_reason,omitempty"`
	InvalidReasons     []string       `json:"invalid_reasons"`

	active   window
	event    window
	ecs      bool
	versions Versions
}

// ReloadSample uses server responses, not client attempts or round-trip latency.
type ReloadSample struct {
	Duration          time.Duration `json:"duration_ns"`
	Requests          int64         `json:"requests"`
	Responses         int64         `json:"responses"`
	ResponseQPS       float64       `json:"response_qps"`
	MeanNS            *float64      `json:"mean_server_latency_ns"`
	MaxLatencyLowerNS *int64        `json:"max_server_latency_lower_bound_ns"`
}

// Files are interleaved by view starting with the fallback. Even one change
// can be checked when the workload runs with ECS disabled.
func reloadFile(m dataset.Manifest, i int) (dataset.View, string, string) {
	v := m.Views[len(m.Views)-1-i%len(m.Views)]
	z := i / len(m.Views)
	return v, fmt.Sprintf("z%04d.example.test", z), fmt.Sprintf("reload-%04d", z)
}

// Prepare appends a distinct TXT owner per zone so a backup cannot inherit a
// passing answer from its root. The runner removes the whole generated tree.
func (r *ReloadResult) Prepare(ctx context.Context, dir string, m dataset.Manifest) error {
	if r.Percent != 0 && r.Percent != 1 && r.Percent != 100 {
		return errors.New("change percent must be 0, 1 or 100")
	}
	if m.Zones <= 0 || len(m.Views) == 0 {
		return errors.New("no zone files in dataset")
	}
	*r = ReloadResult{Percent: r.Percent, ZoneFiles: m.Zones * len(m.Views), InvalidReasons: []string{}}
	if r.Percent == 0 {
		return ctx.Err()
	}
	zones, err := os.OpenRoot(filepath.Join(dir, "zones"))
	if err != nil {
		return errors.New("cannot open generated zones directory")
	}
	defer func() { _ = zones.Close() }()
	count := (r.ZoneFiles*r.Percent + 99) / 100
	for i := range count {
		if err := ctx.Err(); err != nil {
			return err
		}
		v, zone, owner := reloadFile(m, i)
		file := v.Name + "-" + zone
		f, err := zones.OpenFile(file, os.O_APPEND|os.O_WRONLY, 0)
		if err != nil {
			return errors.New("cannot open generated zone file")
		}
		_, err = fmt.Fprintf(f, "%s IN TXT %q\n", owner, file)
		if closeErr := f.Close(); err != nil || closeErr != nil {
			return errors.New("cannot append reload marker")
		}
		r.Changed++
	}
	r.ActualPercent = 100 * float64(r.Changed) / float64(r.ZoneFiles)
	return ctx.Err()
}

// Verify runs only after the ordinary postflight counters have been captured.
func (r *ReloadResult) Verify(ctx context.Context, addr string, m dataset.Manifest) error {
	for i := range r.ZoneFiles {
		if !r.ecs && i%len(m.Views) != 0 {
			continue
		}
		v, zone, owner := reloadFile(m, i)
		changed := i < r.Changed
		err := probe.CheckReloadMarker(ctx, addr, zone, owner, v, r.ecs, changed)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err != nil {
			switch {
			case errors.Is(err, probe.ErrInvalidPrefix):
				return errors.New("invalid reload verification prefix")
			case errors.Is(err, probe.ErrInvalidAnswer):
				r.invalidate("reload_data_mismatch")
			default:
				r.invalidate("reload_verification_exchange_failed")
			}
			return nil
		}
		r.Verified++
		if changed {
			r.VerifiedChanged++
		}
	}
	return nil
}

func (r *ReloadResult) invalidate(reason string) {
	if !slices.Contains(r.InvalidReasons, reason) {
		r.InvalidReasons = append(r.InvalidReasons, reason)
	}
}

// The monitor can finish before the clients, so report deltas for the entire load.
func (r *ReloadResult) checkLoad(before, after observe.Snapshot) {
	if before.ReloadSuccess == nil || before.ReloadFailure == nil || after.ReloadSuccess == nil || after.ReloadFailure == nil {
		r.Successes, r.Failures = nil, nil
		r.invalidate("reload_counters_missing")
		return
	}
	r.Successes = new(*after.ReloadSuccess - *before.ReloadSuccess)
	r.Failures = new(*after.ReloadFailure - *before.ReloadFailure)
	if *r.Successes != 1 || *r.Failures != 0 {
		r.invalidate("reload_counter_mismatch")
	}
}

func (r *ReloadResult) checkClient(client stats.Summary) {
	if client.IOErrors > 0 {
		r.invalidate("reload_client_io_errors")
	}
	if client.IDMismatch > 0 || client.Responses == 0 {
		r.invalidate("reload_client_responses_unverified")
	}
	if r.After == nil || len(r.InvalidReasons) != 0 {
		return
	}
	if len(r.During) == 0 || r.BeforeSuccess == nil || r.BeforeSuccess.Requests == 0 || r.BeforeSuccess.Responses == 0 {
		r.ContinuityReason = "insufficient_traffic_evidence_before_reload_success"
		return
	}
	r.Continuous = new(true)
}

func (r *ReloadResult) finishRSS(readings []reading) {
	r.PeakRSS = r.event.peak(readings)
}

// Run makes no DNS probes. Stopping the observer with the clients bounds the
// evidence to the formal load even when the server reloads slowly.
func (r *ReloadResult) Run(ctx context.Context, cfg load.Config, pid int, url string) (load.Result, error) {
	if pid <= 0 {
		return load.Result{}, errors.New("invalid reload server PID")
	}
	r.ecs = len(cfg.Views) > 0
	before, err := observe.Scrape(ctx, url)
	if err != nil {
		return load.Result{}, errors.New("cannot scrape reload baseline")
	}
	watch, stop := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		r.monitor(watch, pid, url, before)
	}()
	r.active.start = time.Now()
	result, err := load.Run(ctx, cfg)
	r.active.end = time.Now()
	stop()
	<-done
	return result, err
}

func (r *ReloadResult) monitor(ctx context.Context, pid int, url string, before observe.Snapshot) {
	r.versions.add(before)
	if before.ReloadSuccess == nil || before.ReloadFailure == nil {
		r.invalidate("reload_counters_missing")
		return
	}
	next := func(delay time.Duration) (observe.Snapshot, bool) {
		select {
		case <-ctx.Done():
			r.invalidate("load_ended_before_reload_coverage")
			return observe.Snapshot{}, false
		case <-time.After(delay):
		}
		s, err := observe.Scrape(ctx, url)
		if err == nil {
			r.versions.add(s)
		}
		if ctx.Err() != nil {
			r.invalidate("load_ended_before_reload_coverage")
			return s, false
		}
		if err != nil {
			r.invalidate("reload_scrape_failed")
			return s, false
		}
		return s, r.checkCounters(before, s)
	}

	prev := before
	previousActive := false
	for r.Baseline == nil {
		s, ok := next(reloadWindow)
		if !ok {
			return
		}
		sample, err := reloadSample(prev, s)
		if err != nil {
			r.invalidate("reload_traffic_unavailable")
			return
		}
		// Discard the first active window: it includes process startup.
		active := sample.Requests > 0 && sample.Responses > 0 && sample.MeanNS != nil
		if previousActive && active {
			r.Baseline = &sample
		}
		previousActive = active
		prev = s
	}
	lastPreSignal := prev
	r.event.start = time.Now()
	if err := syscall.Kill(pid, syscall.SIGHUP); err != nil {
		r.invalidate("reload_signal_failed")
		return
	}
	var firstPostSignal observe.Snapshot
	var delay time.Duration
	for {
		s, ok := next(delay)
		if !ok {
			return
		}
		// Only traffic between two post-signal scrapes with success still
		// unchanged proves overlap. The first success scrape may be too late.
		if firstPostSignal.At.IsZero() {
			firstPostSignal = s
			prev = s
			delay = reloadPoll
		} else if r.event.end.IsZero() {
			pending, err := reloadSample(firstPostSignal, s)
			if err != nil {
				r.invalidate("reload_traffic_unavailable")
				return
			}
			r.BeforeSuccess = &pending
		}
		if !r.event.end.IsZero() && r.PreSignalToSuccess == nil {
			span, err := reloadSample(lastPreSignal, s)
			if err != nil {
				r.invalidate("reload_traffic_unavailable")
				return
			}
			r.PreSignalToSuccess = &span
		}
		if s.At.Sub(prev.At) < reloadWindow {
			continue
		}
		sample, err := reloadSample(prev, s)
		if err != nil {
			r.invalidate("reload_traffic_unavailable")
			return
		}
		if !r.event.end.IsZero() && !prev.At.Before(r.event.end) {
			r.After = &sample
			if sample.Requests == 0 || sample.Responses == 0 {
				r.invalidate("no_traffic_after_reload")
			}
			return
		}
		r.record(sample)
		prev = s
		if !r.event.end.IsZero() {
			delay = reloadWindow
		}
	}
}

func (r *ReloadResult) checkCounters(before, s observe.Snapshot) bool {
	if s.ReloadSuccess == nil || s.ReloadFailure == nil {
		r.invalidate("reload_counters_missing")
		return false
	}
	ok, failed := *s.ReloadSuccess-*before.ReloadSuccess, *s.ReloadFailure-*before.ReloadFailure
	if r.event.start.IsZero() {
		if ok != 0 || failed != 0 {
			r.invalidate("reload_before_signal")
			return false
		}
		return true
	}
	r.Successes, r.Failures = &ok, &failed
	if ok < 0 || failed < 0 || ok+failed > 1 || ok == 0 && !r.event.end.IsZero() {
		r.invalidate("reload_counter_mismatch")
		return false
	}
	if ok+failed == 1 && r.event.end.IsZero() {
		r.event.end = s.At
		r.Elapsed = new(r.event.end.Sub(r.event.start))
	}
	if failed > 0 {
		r.invalidate("reload_failed")
		return false
	}
	return true
}

func reloadSample(before, after observe.Snapshot) (ReloadSample, error) {
	d, err := after.Since(before)
	if err != nil || d.Requests == nil {
		return ReloadSample{}, errors.New("missing reload traffic counters")
	}
	s := ReloadSample{Duration: after.At.Sub(before.At), Requests: *d.Requests, Responses: total(d.RCodes)}
	s.ResponseQPS = float64(s.Responses) / s.Duration.Seconds()
	if d.Latency.Count > 0 {
		s.MeanNS = new(d.Latency.SumSeconds * float64(time.Second) / float64(d.Latency.Count))
		// The highest occupied bucket may be +Inf. Report only its lower bound.
		var lower int64
		for upper, count := range d.Latency.Buckets {
			if count < d.Latency.Count {
				lower = max(lower, upper)
			}
		}
		s.MaxLatencyLowerNS = &lower
	}
	return s, nil
}

func (r *ReloadResult) record(s ReloadSample) {
	r.During = append(r.During, s)
	if s.Requests == 0 || s.Responses == 0 {
		r.invalidate("reload_window_without_traffic")
	}
	drop := max(0, 100*(1-s.ResponseQPS/r.Baseline.ResponseQPS))
	if r.QPSDropPercent == nil || drop > *r.QPSDropPercent {
		r.QPSDropPercent = &drop
	}
	if s.MeanNS != nil && (r.PeakMeanNS == nil || *s.MeanNS > *r.PeakMeanNS) {
		r.PeakMeanNS = s.MeanNS
	}
	if s.MaxLatencyLowerNS != nil && (r.PeakLatencyLowerNS == nil || *s.MaxLatencyLowerNS > *r.PeakLatencyLowerNS) {
		r.PeakLatencyLowerNS = s.MaxLatencyLowerNS
	}
}
