package compare

import (
	"encoding/json"
	"math"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/chenwei791129/ShadowDNS/test/benchmark/dataset"
	"github.com/chenwei791129/ShadowDNS/test/benchmark/runner"
	"github.com/chenwei791129/ShadowDNS/test/benchmark/stats"
)

var direct = Group{"direct", "alias"}

func measurements(g Group) []Pair {
	result := func() *runner.Result {
		return &runner.Result{
			Dataset:    dataset.Manifest{Version: 1, Profile: "medium", Mode: g.Mode, Seed: 42, ContentSHA256: "data"},
			GOMAXPROCS: 4, ECS: g.Scenario == "mixed", StartupNS: 100,
			RSS: runner.Memory{IntervalMS: 10, Idle: new(uint64(100))},
			Throughput: &runner.ThroughputResult{
				ThroughputOptions: runner.ThroughputOptions{Scenario: g.Scenario, Distribution: "uniform", Transport: "udp",
					Concurrency: 16, Duration: time.Minute, Warmup: 30 * time.Second},
				QType: "A", QuerySHA256: g.Scenario, Delivery: "unlimited",
				Client:         stats.Summary{Requests: 6000, Responses: 6000, CompletedQPS: 100, P99NS: new(int64(100))},
				ServerCPUCores: new(1.0), ServerPeakRSS: new(uint64(100)),
			},
		}
	}
	var pairs []Pair
	for i, order := range []string{"AB", "BA", "AB"} {
		pairs = append(pairs, Pair{Round: i + 1, Scenario: g.Scenario, Mode: g.Mode, Order: order,
			Baseline: result(), Candidate: result()})
	}
	return pairs
}

func evaluate(t *testing.T, pairs []Pair, want string) Summary {
	t.Helper()
	d := Evaluate(pairs, []Group{direct}, 3, true)
	if d.Verdict != want || len(d.Summaries) != 1 || d.Summaries[0].Verdict != want ||
		(want != "PASS" && (len(d.Reasons) == 0 || len(d.Summaries[0].Reasons) == 0)) {
		t.Fatalf("want %s, got %+v", want, d)
	}
	return d.Summaries[0]
}

func TestPairedChanges(t *testing.T) {
	pairs := measurements(direct)
	// Independent QPS medians are both 200. Paired changes are -6%, 0%, -6%.
	for i, p := range pairs {
		p.Baseline.Throughput.Client.CompletedQPS = float64(100 * (i + 1))
		p.Candidate.Throughput.Client.CompletedQPS = []float64{94, 200, 282}[i]
		p.Candidate.Throughput.Client.AttemptedQPS = 400
		p.Candidate.Throughput.Client.P99NS = new([]int64{98, 101, 104}[i])
		p.Candidate.RSS.Idle = new(uint64(101))
		p.Candidate.RSS.Active = new(uint64(999))
		p.Candidate.Throughput.ServerPeakRSS = new(uint64(98))
		p.Candidate.IdleCPUCores = new(9.0)
		p.Candidate.Throughput.ServerCPUCores = new(1.03)
		p.Candidate.StartupNS = 96
	}
	s := evaluate(t, pairs, "FAIL")
	if *s.QPSPercent != -6 || *s.QPSRangePP != 6 || *s.P99Percent != 1 || *s.P99RangePP != 6 ||
		*s.IdleRSSPercent != 1 || *s.ActiveRSSPercent != -2 || *s.CPUPercent != 3 || *s.StartupPercent != -4 {
		t.Fatalf("unexpected paired changes: %+v", s)
	}
}

func TestStrictThresholds(t *testing.T) {
	for _, tc := range []struct {
		name, want string
		change     func(*runner.Result)
	}{
		{"equal", "PASS", func(r *runner.Result) {
			r.Throughput.Client.CompletedQPS = 95
			r.Throughput.Client.P99NS = new(int64(115))
			r.Throughput.ServerCPUCores = new(1.1)
			r.RSS.Idle, r.Throughput.ServerPeakRSS = new(uint64(110)), new(uint64(110))
			r.StartupNS = 110
		}},
		{"qps", "FAIL", func(r *runner.Result) { r.Throughput.Client.CompletedQPS = math.Nextafter(95, 0) }},
		{"p99", "FAIL", func(r *runner.Result) { r.Throughput.Client.P99NS = new(int64(116)) }},
		{"idle rss", "WARN", func(r *runner.Result) { r.RSS.Idle = new(uint64(111)) }},
		{"active rss", "WARN", func(r *runner.Result) { r.Throughput.ServerPeakRSS = new(uint64(111)) }},
		{"cpu", "WARN", func(r *runner.Result) { r.Throughput.ServerCPUCores = new(math.Nextafter(1.1, 2)) }},
		{"startup", "WARN", func(r *runner.Result) { r.StartupNS = 111 }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pairs := measurements(direct)
			for _, p := range pairs {
				tc.change(p.Candidate)
			}
			evaluate(t, pairs, tc.want)
		})
	}
}

func TestSpread(t *testing.T) {
	pairs := measurements(direct)
	for i, p := range pairs {
		p.Candidate.Throughput.Client.CompletedQPS = []float64{95, 95, 105}[i]
		p.Candidate.Throughput.Client.P99NS = new([]int64{85, 115, 115}[i])
	}
	s := evaluate(t, pairs, "PASS")
	if *s.QPSRangePP != 10 || *s.P99RangePP != 30 {
		t.Fatal("wrong ranges at boundary")
	}
	pairs[2].Candidate.Throughput.Client.CompletedQPS = math.Nextafter(105, 106)
	evaluate(t, pairs, "INCONCLUSIVE")
	pairs[2].Candidate.Throughput.Client.CompletedQPS = 105
	pairs[0].Candidate.Throughput.Client.P99NS = new(int64(84))
	evaluate(t, pairs, "INCONCLUSIVE")
	pairs[1].Candidate.Throughput.Client.CompletedQPS = 80
	pairs[0].Candidate.Throughput.Client.CompletedQPS = 80
	evaluate(t, pairs, "INCONCLUSIVE")
	pairs[1].Baseline.Throughput.InvalidReasons = []string{"postflight_invalid_answer"}
	evaluate(t, pairs, "FAIL")
}

func TestMissingMetrics(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*runner.Result)
	}{
		{"qps", func(r *runner.Result) { r.Throughput.Client.CompletedQPS = 0 }},
		{"p99", func(r *runner.Result) { r.Throughput.Client.P99NS = nil }},
		{"idle_rss", func(r *runner.Result) { r.RSS.Idle = nil }},
		{"active_rss", func(r *runner.Result) { r.Throughput.ServerPeakRSS = nil }},
		{"cpu", func(r *runner.Result) { r.Throughput.ServerCPUCores = new(0.0) }},
		{"cpu", func(r *runner.Result) { r.Throughput.ServerCPUCores = nil }},
		{"startup", func(r *runner.Result) { r.StartupNS = 0 }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pairs := measurements(direct)
			tc.change(pairs[1].Baseline)
			s := evaluate(t, pairs, "INCONCLUSIVE")
			data, err := json.Marshal(s)
			if err != nil || !strings.Contains(string(data), `"`+tc.name+`_percent":null`) ||
				!slices.Contains(s.Reasons, tc.name+"_unavailable") || (tc.name != "qps" && s.QPSPercent == nil) {
				t.Fatalf("missing metric not preserved: %s (%v)", data, err)
			}
		})
	}
}

func TestIncomparable(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*Pair)
	}{
		{"missing baseline", func(p *Pair) { p.Baseline = nil }},
		{"missing throughput", func(p *Pair) { p.Candidate.Throughput = nil }},
		{"duplicate round", func(p *Pair) { p.Round = 1 }},
		{"wrong order", func(p *Pair) { p.Order = "AB" }},
		{"io", func(p *Pair) { p.Candidate.Throughput.Client.IOErrors = 1 }},
		{"no answers", func(p *Pair) { p.Candidate.Throughput.InvalidReasons = []string{"no_matching_responses:a"} }},
		{"counts", func(p *Pair) { p.Baseline.Throughput.InvalidReasons = []string{"server_request_count_mismatch"} }},
		{"invalid pair", func(p *Pair) { p.InvalidReasons = []string{"measurement_error"} }},
		{"delivery", func(p *Pair) { p.Candidate.Throughput.Delivery = "below_target" }},
		{"dataset hash", func(p *Pair) { p.Baseline.Dataset.ContentSHA256 = "changed" }},
		{"missing query hash", func(p *Pair) { p.Candidate.Throughput.QuerySHA256 = "" }},
		{"query drift across rounds", func(p *Pair) {
			p.Candidate.Throughput.QuerySHA256, p.Baseline.Throughput.QuerySHA256 = "other", "other"
		}},
		{"seed", func(p *Pair) { p.Baseline.Dataset.Seed++ }},
		{"parallelism", func(p *Pair) { p.Candidate.GOMAXPROCS++ }},
		{"ecs", func(p *Pair) { p.Candidate.ECS = true }},
		{"concurrency", func(p *Pair) { p.Candidate.Throughput.Concurrency++ }},
		{"duration", func(p *Pair) { p.Baseline.Throughput.Duration++ }},
		{"warmup", func(p *Pair) { p.Candidate.Throughput.Warmup++ }},
		{"distribution", func(p *Pair) { p.Candidate.Throughput.Distribution = "hotspot" }},
		{"transport", func(p *Pair) { p.Candidate.Throughput.Transport = "tcp" }},
		{"scenario", func(p *Pair) { p.Candidate.Throughput.Scenario = "cname" }},
		{"mode", func(p *Pair) { p.Candidate.Dataset.Mode = "standalone" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pairs := measurements(direct)
			tc.change(&pairs[1])
			s := evaluate(t, pairs, "INCONCLUSIVE")
			if s.QPSPercent != nil || s.P99RangePP != nil {
				t.Fatal("reported incomparable measurements")
			}
		})
	}
	pairs := measurements(direct)
	pairs[0].Baseline = nil
	evaluate(t, pairs, "INCONCLUSIVE")
	pairs = measurements(direct)
	for _, p := range pairs {
		for _, r := range []*runner.Result{p.Baseline, p.Candidate} {
			r.Throughput.Rate, r.Throughput.Delivery = 100, "target_reached"
		}
	}
	evaluate(t, pairs, "INCONCLUSIVE")
}

func TestGroupsAndShortRuns(t *testing.T) {
	other := Group{"direct", "standalone"}
	groups := []Group{direct, other}
	pairs := measurements(direct)
	evaluate(t, pairs[:2], "INCONCLUSIVE")
	for _, n := range []int{1, 3} {
		d := Evaluate(pairs[:n], groups[:1], n, false)
		if d.Verdict != "INCONCLUSIVE" || d.Summaries[0].QPSPercent == nil {
			t.Fatalf("informal: %+v", d)
		}
	}
	if d := Evaluate(pairs[:1], groups[:1], 1, true); d.Verdict != "INCONCLUSIVE" {
		t.Fatalf("single round: %+v", d)
	}
	if d := Evaluate(pairs, groups, 3, true); d.Verdict != "INCONCLUSIVE" || len(d.Summaries) != 2 || d.Summaries[1].QPSPercent != nil {
		t.Fatalf("missing group: %+v", d)
	}
	more := measurements(other)
	for _, p := range more {
		p.Candidate.StartupNS = 120
	}
	d := Evaluate(append(pairs, more...), groups, 3, true)
	if d.Verdict != "WARN" || d.Summaries[0].Verdict != "PASS" || d.Summaries[1].Verdict != "WARN" {
		t.Fatalf("groups: %+v", d)
	}
	for _, p := range pairs {
		p.Candidate.Throughput.Client.CompletedQPS = 80
	}
	if d := Evaluate(append(pairs, more...), groups, 3, true); d.Verdict != "FAIL" {
		t.Fatalf("warning masked failure: %+v", d)
	}
}

func TestUnexpectedGroup(t *testing.T) {
	if d := Evaluate(nil, nil, 3, true); d.Verdict != "INCONCLUSIVE" {
		t.Fatalf("empty comparison: %+v", d)
	}
	pairs := append(measurements(direct), measurements(Group{"mixed", "alias"})...)
	if d := Evaluate(pairs, []Group{direct}, 3, true); d.Verdict != "INCONCLUSIVE" {
		t.Fatalf("unexpected group: %+v", d)
	}
	pairs[3].InvalidReasons = []string{"invalid_probe_answer"}
	if d := Evaluate(pairs, []Group{direct}, 3, true); d.Verdict != "FAIL" {
		t.Fatalf("unexpected group hid wrong answer: %+v", d)
	}
}

func TestMixedViewAccounting(t *testing.T) {
	g := Group{"mixed", "alias"}
	pairs := measurements(g)
	tr := pairs[0].Candidate.Throughput
	for _, reasons := range [][]string{
		{"view_count_mismatch:a", "view_count_mismatch:b"},
		{"rcode_count_mismatch", "mixed_server_nxdomain_mismatch"},
		{"view_count_mismatch:a", "mixed_server_nxdomain_mismatch"},
		{"rcode_count_mismatch", "unexpected_server_rcode"},
	} {
		tr.InvalidReasons = reasons
		if d := Evaluate(pairs, []Group{g}, 3, true); d.Verdict != "INCONCLUSIVE" {
			t.Errorf("%v alone does not prove a wrong answer: %s", reasons, d.Verdict)
		}
		for _, reason := range []string{"mixed_client_distribution_mismatch:a", "mixed_too_many_nodata:b", "unexpected_rcode"} {
			tr.InvalidReasons = append(reasons, reason)
			if d := Evaluate(pairs, []Group{g}, 3, true); d.Verdict != "FAIL" {
				t.Errorf("%v hid %s: %s", reasons, reason, d.Verdict)
			}
		}
	}
}

func TestWrongAnswerOverridesIncompleteRun(t *testing.T) {
	for _, reason := range []string{"id_mismatch", "truncated", "unexpected_rcode", "expected_negative", "unexpected_negative",
		"postflight_invalid_answer", "mixed_too_few_negative:a", "mixed_too_many_nodata:b", "mixed_client_distribution_mismatch:a"} {
		pairs := measurements(direct)[:1]
		pairs[0].Candidate = nil
		pairs[0].Baseline.Throughput.InvalidReasons = []string{"no_matching_responses", reason}
		evaluate(t, pairs, "FAIL")
	}
	for _, reason := range []string{"wrong_answer", "invalid_probe_answer"} {
		p := Pair{Round: 1, Scenario: "direct", Mode: "alias", Order: "AB", FailedSide: "baseline",
			Reproduction: &runner.Reproduction{GOMAXPROCS: 4}, InvalidReasons: []string{reason}}
		d := Evaluate([]Pair{p}, []Group{direct, {"mixed", "alias"}}, 1, false)
		if d.Verdict != "FAIL" || d.Summaries[0].Verdict != "FAIL" || d.Summaries[0].QPSPercent != nil {
			t.Fatalf("lost early failure: %+v", d)
		}
		data, err := json.Marshal(p)
		if err != nil || !strings.Contains(string(data), `"failed_side":"baseline"`) ||
			!strings.Contains(string(data), `"reproduction":{`) || !strings.Contains(string(data), `"baseline":null`) {
			t.Fatalf("unexpected early evidence: %s (%v)", data, err)
		}
	}
}
