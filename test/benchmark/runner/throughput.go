package runner

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"time"

	"github.com/chenwei791129/ShadowDNS/test/benchmark/dataset"
	"github.com/chenwei791129/ShadowDNS/test/benchmark/load"
	"github.com/chenwei791129/ShadowDNS/test/benchmark/observe"
	"github.com/chenwei791129/ShadowDNS/test/benchmark/stats"
	"github.com/chenwei791129/ShadowDNS/test/benchmark/workload"
)

// ThroughputResult reports end-to-end process rates, not wire timings. The
// server snapshots bracket the load; their CPU interval excludes both probes.
type ThroughputResult struct {
	ThroughputOptions
	QType          string           `json:"qtype"`
	QuerySHA256    string           `json:"query_sha256"`
	RateWindow     string           `json:"rate_window"`
	Processes      load.Result      `json:"client_processes"`
	Client         stats.Summary    `json:"client"`
	Before         observe.Snapshot `json:"server_before"`
	After          observe.Snapshot `json:"server_after"`
	Server         observe.Interval `json:"server"`
	ServerCPUCores *float64         `json:"server_cpu_cores"`
	// Soak uses retained samples only; null means no valid reading.
	ServerPeakRSS     *uint64  `json:"server_active_sampled_peak_bytes"`
	ServerReceivedQPS *float64 `json:"server_received_qps"`
	Delivery          string   `json:"delivery"`
	InvalidReasons    []string `json:"invalid_reasons"`
}

func Throughput(ctx context.Context, opts Options, cfg ThroughputOptions) (Result, error) {
	return runLoad(ctx, opts, cfg, Result{})
}

func (t *ThroughputResult) prepare(dir string, m dataset.Manifest) (load.Config, error) {
	var views []dataset.View
	if t.Scenario == "mixed" {
		views = m.Views
		if t.Concurrency < len(views) || (t.Rate > 0 && t.Rate < len(views)) {
			return load.Config{}, fmt.Errorf("mixed: --concurrency and nonzero --rate must each be at least %d (one per view)", len(views))
		}
	}
	path, qtype, err := workload.Prepare(dir, m, t.Scenario, t.Distribution)
	if err != nil {
		return load.Config{}, err
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return load.Config{}, errors.New("cannot read prepared query list")
	}
	t.QuerySHA256 = fmt.Sprintf("%x", sha256.Sum256(data))
	t.QType = qtype
	return load.Config{Binary: t.DNSPyre, QueryFile: path, QType: qtype, Transport: t.Transport,
		Views: views, Concurrency: t.Concurrency, Rate: t.Rate, Duration: t.Duration}, nil
}

func (r *Result) measureLoad(ctx context.Context, cfg load.Config, pid int, url string, active *window) error {
	t := r.Throughput
	if t.Warmup > 0 {
		warm := cfg
		warm.Duration = t.Warmup
		result, err := load.Run(ctx, warm)
		if err != nil {
			err = fmt.Errorf("warmup: %w", err)
			if len(result.Inputs) == 0 {
				return err
			}
		}
		if err := errors.Join(err, checkWarmup(t.ThroughputOptions, result)); err != nil {
			return err
		}
	}
	var err error
	t.Before, err = observe.Scrape(ctx, url)
	if err != nil {
		return err
	}
	switch {
	case r.Reload != nil:
		t.Processes, err = r.Reload.Run(ctx, cfg, pid, url)
		*active = r.Reload.active
	case r.Soak != nil:
		t.Processes, err = r.Soak.Run(ctx, cfg, pid, url)
	default:
		active.start = time.Now()
		t.Processes, err = load.Run(ctx, cfg)
		active.end = time.Now()
	}
	if err == nil {
		t.After, err = observe.Scrape(ctx, url)
	}
	if err == nil && r.Reload != nil {
		r.Reload.checkLoad(t.Before, t.After)
	}
	return t.withAnswerEvidence(err)
}

// Recheck independent evidence only when the aggregates cannot be published.
func (t *ThroughputResult) withAnswerEvidence(err error) error {
	if err == nil || t == nil {
		return err
	}
	if errors.Is(checkClientReports(t.ThroughputOptions, t.Processes), errLoadAnswer) {
		return errors.Join(err, errLoadAnswer)
	}
	return err
}

// Check aggregates, not individual answers. An I/O failure may occur either
// before or after the server has seen the request.
func (t *ThroughputResult) check(m dataset.Manifest) error {
	t.RateWindow = "client_process_wall_including_setup_and_reporting"
	var err error
	t.Server, err = t.After.Since(t.Before)
	if err == nil {
		t.Client, err = stats.Merge(t.Processes.Inputs, t.Processes.Elapsed)
	}
	if err == nil {
		err = t.validate(m)
	}
	return t.withAnswerEvidence(err)
}

func (t *ThroughputResult) invalidate(reason string) {
	t.InvalidReasons = append(t.InvalidReasons, reason)
}

func (t *ThroughputResult) checkAnswers() {
	c := t.Client
	if c.Responses == 0 {
		t.invalidate("no_matching_responses")
	}
	if c.IDMismatch > 0 {
		t.invalidate("id_mismatch")
	}
	if c.Truncated > 0 {
		t.invalidate("truncated")
	}
	if unexpected(t.Scenario, c.RCodes) {
		t.invalidate("unexpected_rcode")
	} else if unexpected(t.Scenario, t.Server.RCodes) {
		t.invalidate("unexpected_server_rcode")
	}
	switch t.Scenario {
	case "mixed": // Check the mix separately for each process.
	case "nodata", "nxdomain":
		if c.Negative != c.Responses {
			t.invalidate("expected_negative")
		}
	default:
		if c.Negative != 0 {
			t.invalidate("unexpected_negative")
		}
	}
}

func (t *ThroughputResult) validate(m dataset.Manifest) error {
	c, s := t.Client, t.Server
	t.InvalidReasons = []string{}
	responses := total(s.RCodes)
	for code, n := range c.RCodes {
		if n > s.RCodes[code] {
			t.invalidate("rcode_count_mismatch")
			break
		}
	}
	if uint64(responses) != s.Latency.Count || responses < c.Responses || responses > c.Requests {
		t.invalidate("server_response_count_mismatch")
	}
	clients, err := t.checkViews(m, responses)
	if err != nil {
		return err
	}
	if s.Requests != nil {
		t.ServerReceivedQPS = new(float64(*s.Requests) / t.Processes.Elapsed.Seconds())
		if *s.Requests != responses {
			t.invalidate("server_request_count_mismatch")
		}
	}
	switch {
	case t.Rate == 0:
		t.Delivery = "unlimited"
	case s.Requests == nil || len(t.InvalidReasons) != 0:
		t.Delivery = "unverified"
	case *t.ServerReceivedQPS < float64(t.Rate):
		t.Delivery = "below_target"
	default:
		t.Delivery = "target_reached"
	}
	// Receiving the requested load does not imply correct answers.
	t.checkAnswers()
	if t.Scenario == "mixed" {
		t.checkMixedViews(m.Views, clients)
	}
	return nil
}

func total(counts map[string]int64) int64 {
	var n int64
	for _, v := range counts {
		n += v
	}
	return n
}

func unexpected(scenario string, codes map[string]int64) bool {
	switch scenario {
	case "nxdomain":
		return total(codes) != codes["NXDOMAIN"]
	case "mixed":
		return total(codes) != codes["NOERROR"]+codes["NXDOMAIN"]
	default:
		return total(codes) != codes["NOERROR"]
	}
}

const mixedBlockSize = 20

// Each worker may start with all matching slots. In each subsequent block,
// the upper bound counts nonmatching slots first, then matching slots.
func maxMixed(requests, workers, slots int64) int64 {
	if workers > requests/slots {
		return requests
	}
	initial := workers * slots
	rest := requests - initial
	blocks, tail := rest/mixedBlockSize, rest%mixedBlockSize
	return initial + blocks*slots + max(0, tail-(mixedBlockSize-slots))
}

func (t *ThroughputResult) checkMixedViews(views []dataset.View, clients []stats.Summary) {
	var minNX, maxNX int64
	var impossible bool
	for i, client := range clients {
		workers := load.Share(t.Concurrency, i, len(clients))
		lo, hi := t.checkMixed(client, int64(workers), views[i].Name)
		if lo > hi {
			impossible = true // Another view's slack cannot fill an empty interval.
			continue
		}
		minNX += lo
		maxNX += hi
	}
	if nx := t.Server.RCodes["NXDOMAIN"]; !impossible && (nx < minNX || nx > maxNX) {
		t.invalidate("mixed_server_nxdomain_mismatch")
	}
}

// checkMixed validates client replies and returns this view's server NXDOMAIN bounds.
func (t *ThroughputResult) checkMixed(c stats.Summary, workers int64, view string) (int64, int64) {
	nx := c.RCodes["NXDOMAIN"]
	nodata, positive := c.Negative-nx, c.Responses-c.Negative
	lo, hi := mixedAttemptNX(c.Requests, workers, nx, nodata, positive)
	if lo <= hi {
		hits := t.Server.ViewSelectedECS[view]
		if hits < c.Responses || hits > c.Requests {
			// checkViews flagged the counter; only client replies and attempts bound this view.
			return nx, hi
		}
		// Undelivered queries can remove NXDOMAINs; only lost replies can add
		// server NXDOMAINs beyond those the client saw.
		undelivered, lostReplies := c.Requests-hits, hits-c.Responses
		return max(nx, lo-undelivered), min(hi, nx+lostReplies)
	}

	// Preserve specific diagnostics when a single category explains the mismatch.
	before := len(t.InvalidReasons)
	check := func(kind string, got, slots int64) {
		matches := maxMixed(c.Requests, workers, slots)
		others := maxMixed(c.Requests, workers, mixedBlockSize-slots)
		switch {
		case got > matches:
			t.invalidate("mixed_too_many_" + kind + ":" + view)
		case c.Responses-got > others:
			t.invalidate("mixed_too_few_" + kind + ":" + view)
		}
	}
	check("nxdomain", nx, 2)
	check("nodata", nodata, 1)
	check("negative", c.Negative, 3)
	if len(t.InvalidReasons) == before {
		t.invalidate("mixed_client_distribution_mismatch:" + view)
	}
	return lo, hi
}

// Each worker contributes whole blocks and at most one shuffled tail. For b
// whole blocks, a category with s slots can occupy s*b through s*(b+workers)
// attempts. The three counts must sum to n and cover all observed replies.
func mixedAttemptNX(n, workers, nx, nodata, positive int64) (int64, int64) {
	lo, hi := n, int64(-1)
	// Tails total less than one block per worker. Allowing a full tail
	// below is equivalent to counting it as another whole block.
	last := n / mixedBlockSize
	for b := max(0, last-workers+1); b <= last; b++ {
		capacity := b + workers
		if nodata > capacity || positive > 17*capacity {
			continue
		}
		lower := max(nx, 2*b, n-18*capacity)
		upper := min(2*capacity, n-max(nodata, b)-max(positive, 17*b))
		if lower <= upper {
			// Feasible block counts are consecutive. Adjacent intervals overlap:
			// the next block count's category minima fit the previous maxima.
			lo, hi = min(lo, lower), max(hi, upper)
		}
	}
	return lo, hi
}

func (t *ThroughputResult) checkViews(m dataset.Manifest, responses int64) ([]stats.Summary, error) {
	s := t.Server
	ecsHits, nonECSHits := total(s.ViewSelectedECS), total(s.ViewSelected)
	if t.Scenario != "mixed" {
		fallback := m.Views[len(m.Views)-1].Name
		if ecsHits != 0 || nonECSHits != responses || s.ViewSelected[fallback] != responses || (s.ECSIPv4Valid != nil && *s.ECSIPv4Valid != 0) {
			t.invalidate("fallback_count_mismatch")
		}
		return nil, nil
	}
	if nonECSHits != 0 || ecsHits != responses || s.ECSIPv4Valid == nil || *s.ECSIPv4Valid != ecsHits {
		t.invalidate("ecs_count_mismatch")
	}
	if len(t.Processes.Inputs) != len(m.Views) {
		return nil, errors.New("missing per-view client report")
	}
	clients := make([]stats.Summary, len(m.Views))
	var knownHits int64
	for i, v := range m.Views {
		client, err := stats.Merge(t.Processes.Inputs[i:i+1], t.Processes.Elapsed)
		if err != nil {
			return nil, err
		}
		clients[i] = client
		hits := s.ViewSelectedECS[v.Name]
		knownHits += hits
		switch {
		case hits < client.Responses || hits > client.Requests:
			t.invalidate("view_count_mismatch:" + v.Name)
		case client.IOErrors == client.Requests:
			// Timeouts can occur on either side of the server, but cannot verify this view.
			t.invalidate("no_matching_responses:" + v.Name)
		}
	}
	if knownHits != ecsHits {
		t.invalidate("unexpected_ecs_view")
	}
	return clients, nil
}
