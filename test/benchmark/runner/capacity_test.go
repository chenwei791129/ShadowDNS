package runner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/chenwei791129/ShadowDNS/test/benchmark/dataset"
	"github.com/chenwei791129/ShadowDNS/test/benchmark/load"
	"github.com/chenwei791129/ShadowDNS/test/benchmark/observe"
	"github.com/chenwei791129/ShadowDNS/test/benchmark/probe"
	"github.com/chenwei791129/ShadowDNS/test/benchmark/stats"
)

func setCapacityReceived(m *ThroughputResult, received *int64, elapsed time.Duration) {
	m.Server.Requests, m.Processes.Elapsed = received, elapsed
	m.ServerReceivedQPS = nil
	if received != nil {
		m.ServerReceivedQPS = new(float64(*received) / elapsed.Seconds())
	}
}

func capacityMeasurement(rate int) Result {
	qps := float64(rate)
	m := &ThroughputResult{
		ThroughputOptions: ThroughputOptions{Rate: rate, Scenario: "nxdomain"},
		Client: stats.Summary{Requests: 1000, Responses: 1000, Negative: 1000, RCodes: map[string]int64{"NXDOMAIN": 1000},
			AttemptedQPS: qps, CompletedQPS: qps, P99NS: new(int64(20 * time.Millisecond))},
	}
	setCapacityReceived(m, new(int64(rate)), time.Second)
	return Result{Throughput: m}
}

func TestCapacityDeliveryBoundary(t *testing.T) {
	for _, tc := range []struct {
		received int64
		elapsed  time.Duration
		status   string
	}{
		{539, 1100 * time.Millisecond, "PASS"},
		{539, 1100*time.Millisecond + time.Nanosecond, "INCONCLUSIVE"},
		// Both products exceed int64, and float64 QPS loses the extra nanosecond.
		{49_000_000_000, 100_000_000 * time.Second, "PASS"},
		{49_000_000_000, 100_000_000*time.Second + time.Nanosecond, "INCONCLUSIVE"},
	} {
		r, err := searchCapacity(t.Context(), 500, 500, func(rate int) (Result, error) {
			result := capacityMeasurement(rate)
			setCapacityReceived(result.Throughput, &tc.received, tc.elapsed)
			return result, nil
		})
		if err != nil || r.Status != tc.status || len(r.Steps) != 1 || r.Steps[0].Status != tc.status {
			t.Fatalf("%d requests in %v: want %s, got %+v (%v)", tc.received, tc.elapsed, tc.status, r, err)
		}
	}
}

func TestCapacitySinglePoint(t *testing.T) {
	for _, tc := range []struct {
		name, status string
		change       func(*ThroughputResult)
	}{
		{"inclusive thresholds", "PASS", func(m *ThroughputResult) {
			m.Client.Requests, m.Client.IOErrors = 1000, 1
			m.Client.Responses, m.Client.Negative, m.Client.RCodes["NXDOMAIN"] = 999, 999, 999
			setCapacityReceived(m, new(int64(98)), time.Second)
			m.Client.AttemptedQPS, m.Client.CompletedQPS = 98, 97.902
		}},
		{"slow", "FAIL", func(m *ThroughputResult) { *m.Client.P99NS++ }},
		{"missing percentile", "FAIL", func(m *ThroughputResult) { m.Client.P99NS = nil }},
		{"excess IO", "FAIL", func(m *ThroughputResult) { m.Client.IOErrors = 2 }},
		{"attempts are not sends", "INCONCLUSIVE", func(m *ThroughputResult) {
			setCapacityReceived(m, new(int64(97_999)), 1000*time.Second)
		}},
		{"missing counter", "INCONCLUSIVE", func(m *ThroughputResult) { setCapacityReceived(m, nil, time.Second) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, err := searchCapacity(t.Context(), 100, 100, func(rate int) (Result, error) {
				result := capacityMeasurement(rate)
				tc.change(result.Throughput)
				result.Throughput.checkAnswers()
				return result, nil
			})
			if err != nil || len(r.Steps) != 1 || r.Steps[0].Status != tc.status || len(r.InvalidReasons) != 0 {
				t.Fatalf("unexpected single point: %+v (%v)", r, err)
			}
			if tc.status != "PASS" {
				if r.LowerBoundQPS != nil || r.Status != "INCONCLUSIVE" {
					t.Fatalf("unverified lower bound: %+v", r)
				}
				return
			}
			if r.Status != "PASS" || r.LowerBoundQPS == nil || *r.LowerBoundQPS != 97.902 {
				t.Fatalf("expected negatives should count: %+v", r)
			}
			data, err := json.Marshal(r.Steps[0])
			if err != nil || !strings.Contains(string(data), `"actual_sent_qps":null`) {
				t.Fatalf("wire sends must be unknown: %s (%v)", data, err)
			}
		})
	}
}

func TestCapacityNoMatchingResponses(t *testing.T) {
	for _, tc := range []struct {
		name, status string
		received     *int64
		extra        string
	}{
		{"no delivery", "INCONCLUSIVE", new(int64(0)), ""},
		{"unverified delivery", "INCONCLUSIVE", nil, ""},
		{"wrong answer", "INVALID", new(int64(0)), "postflight_invalid_answer"},
		{"inconsistent counts", "INVALID", new(int64(0)), "server_request_count_mismatch"},
		{"verified delivery", "INVALID", new(int64(2)), ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, err := searchCapacity(t.Context(), 2, 4, func(rate int) (Result, error) {
				result := capacityMeasurement(rate)
				m := result.Throughput
				m.Scenario = "direct"
				m.Client.Negative, m.Client.RCodes = 0, map[string]int64{"NOERROR": 1000}
				if rate == 2 {
					setCapacityReceived(m, tc.received, time.Second)
					m.Client = stats.Summary{Requests: 1000, IOErrors: 1000, AttemptedQPS: 2}
				}
				m.checkAnswers()
				if tc.extra != "" {
					m.invalidate(tc.extra)
				}
				return result, nil
			})
			if err != nil || r.Status != tc.status || r.Steps[0].Status != tc.status {
				t.Fatalf("unexpected timeout verdict: %+v (%v)", r, err)
			}
			if tc.status == "INVALID" {
				want := []string{"no_matching_responses"}
				if tc.extra != "" {
					want = append(want, tc.extra)
				}
				if len(r.Steps) != 1 || !slices.Equal(r.InvalidReasons, want) {
					t.Fatalf("lost invalid evidence: %+v", r)
				}
				return
			}
			if len(r.InvalidReasons) != 0 || len(r.Steps) != 2 || r.LowerBoundQPS == nil || *r.LowerBoundQPS != 1 {
				t.Fatalf("expected a lower verified rate after timeouts: %+v", r)
			}
		})
	}
}

func TestCapacityMixedTimeouts(t *testing.T) {
	m := dataset.Manifest{Views: []dataset.View{{Name: "a"}, {Name: "b"}}}
	for _, tc := range []struct {
		name, status, issue string
		server              observe.Interval
	}{
		{"zero delivery", "INCONCLUSIVE", "", observe.Interval{Requests: new(int64(0)), ECSIPv4Valid: new(int64(0))}},
		{"unknown requests", "INCONCLUSIVE", "", observe.Interval{ECSIPv4Valid: new(int64(0))}},
		{"inconsistent ECS", "INVALID", "ecs_count_mismatch", observe.Interval{Requests: new(int64(0)), ECSIPv4Valid: new(int64(1))}},
		{"only one view hit", "INCONCLUSIVE", "", observe.Interval{
			Requests: new(int64(1)), ECSIPv4Valid: new(int64(1)), ViewSelectedECS: map[string]int64{"a": 1},
			RCodes: map[string]int64{"NOERROR": 1}, Latency: observe.Latency{Count: 1},
		}},
		{"unknown view hit", "INVALID", "unexpected_ecs_view", observe.Interval{
			Requests: new(int64(1)), ECSIPv4Valid: new(int64(1)), ViewSelectedECS: map[string]int64{"other": 1},
			RCodes: map[string]int64{"NOERROR": 1}, Latency: observe.Latency{Count: 1},
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, err := searchCapacity(t.Context(), 2, 2, func(rate int) (Result, error) {
				tr := &ThroughputResult{
					ThroughputOptions: ThroughputOptions{Scenario: "mixed", Rate: rate, Concurrency: 2},
					Processes:         load.Result{Inputs: []stats.Input{timeoutInput(), timeoutInput()}, Elapsed: time.Second},
					Server:            tc.server,
				}
				var err error
				tr.Client, err = stats.Merge(tr.Processes.Inputs, tr.Processes.Elapsed)
				if err != nil {
					t.Fatal(err)
				}
				return Result{Dataset: m, Throughput: tr}, tr.validate(m)
			})
			if err != nil || r.Status != tc.status || r.Steps[0].Status != tc.status || r.LowerBoundQPS != nil {
				t.Fatalf("unexpected mixed timeout verdict: %+v (%v)", r, err)
			}
			if tc.issue != "" && !slices.Contains(r.InvalidReasons, tc.issue) {
				t.Fatalf("missing %s: %v", tc.issue, r.InvalidReasons)
			}
		})
	}
}

func TestCapacityMixedPartialDelivery(t *testing.T) {
	r, err := searchCapacity(t.Context(), 6, 12, func(rate int) (Result, error) {
		inputs := []stats.Input{successInput(1), successInput(1), successInput(1)}
		hits := map[string]int64{"a": 1, "b": 1, "c": 1}
		if rate == 6 {
			inputs[1] = timeoutInput()
			delete(hits, "b")
		}
		return mixedMeasurement(t, rate, 3*time.Second/time.Duration(rate), inputs, hits), nil
	})
	if err != nil || r.Status != "INCONCLUSIVE" || len(r.Steps) != 3 || r.Steps[0].Status != "INCONCLUSIVE" ||
		*r.Steps[0].ServerReceivedQPS != 4 || r.Steps[1].TargetQPS != 4 || r.LowerBoundQPS == nil || *r.LowerBoundQPS != 5 {
		t.Fatalf("did not refine below the incomplete step: %+v (%v)", r, err)
	}
}

func TestCapacityMixedTimeoutWithContradiction(t *testing.T) {
	r, err := searchCapacity(t.Context(), 6, 12, func(rate int) (Result, error) {
		inputs := []stats.Input{successInput(1), timeoutInput(), successInput(1)}
		return mixedMeasurement(t, rate, time.Second/2, inputs, map[string]int64{"a": 1, "b": 1}), nil
	})
	if err != nil || r.Status != "INVALID" || len(r.Steps) != 1 || !slices.Contains(r.InvalidReasons, "view_count_mismatch:c") {
		t.Fatalf("response without a server hit: %+v (%v)", r, err)
	}
}

func TestCapacityMixedMissingViewAtTarget(t *testing.T) {
	complete := stats.Input{
		JSON: []byte(`{"totalRequests":500,"totalSuccessResponses":425,"totalNegativeResponses":75,"totalErrorResponses":0,"totalIOErrors":0,"totalIDmismatch":0,"totalTruncatedResponses":0,"responseRcodes":{"NOERROR":450,"NXDOMAIN":50}}`),
		CSV:  []byte("From (ns),To (ns),Count\n1,1,500\n"),
	}
	// Aggregate delivery and I/O pass, but view b has no evidence.
	r, err := searchCapacity(t.Context(), 1000, 1000, func(rate int) (Result, error) {
		inputs := []stats.Input{complete, timeoutInput(), complete}
		return mixedMeasurement(t, rate, time.Second, inputs, map[string]int64{"a": 500, "c": 500}), nil
	})
	if err != nil || r.Status != "INVALID" || r.LowerBoundQPS != nil || !slices.Equal(r.InvalidReasons, []string{"no_matching_responses:b"}) {
		t.Fatalf("missing view evidence at target: %+v (%v)", r, err)
	}
}

func TestCapacityRefinement(t *testing.T) {
	for _, limited := range []bool{false, true} {
		var rates []int
		r, err := searchCapacity(t.Context(), 100, 500, func(rate int) (Result, error) {
			rates = append(rates, rate)
			result := capacityMeasurement(rate)
			m := result.Throughput
			switch {
			case limited && rate == 400:
				setCapacityReceived(m, new(int64(300)), time.Second)
				m.Client.CompletedQPS = 300
			case rate > 260:
				*m.Client.P99NS++
			case rate == 250:
				setCapacityReceived(m, new(int64(253)), time.Second)
				m.Client.AttemptedQPS, m.Client.CompletedQPS = 253, 253
			case rate == 256:
				setCapacityReceived(m, new(int64(251)), time.Second)
				m.Client.AttemptedQPS, m.Client.CompletedQPS = 251, 251
			}
			return result, nil
		})
		want := "PASS"
		if limited {
			want = "INCONCLUSIVE"
		}
		if err != nil || r.Status != want || r.LowerBoundQPS == nil || *r.LowerBoundQPS != 253 || len(r.InvalidReasons) != 0 {
			t.Fatalf("lost best verified rate or delivery uncertainty: %+v (%v)", r, err)
		}
		if !slices.Equal(rates, []int{100, 200, 400, 300, 250, 275, 262, 256}) || len(r.Steps) != len(rates) {
			t.Fatalf("unexpected search: %v, retained %d steps", rates, len(r.Steps))
		}
	}
}

func TestCapacityValidatesBeforeSearch(t *testing.T) {
	cfg := ThroughputOptions{DNSPyre: os.Args[0], Scenario: "mixed", Transport: "udp", Concurrency: 2, Rate: 3, Duration: time.Second}
	r, err := Capacity(t.Context(), Options{Profile: "small"}, cfg, 10)
	if err == nil || !strings.Contains(err.Error(), "--concurrency") || !strings.Contains(err.Error(), "at least 3") || len(r.Steps) != 0 {
		t.Fatalf("expected the mixed concurrency error before measurement: %+v (%v)", r, err)
	}
	cfg.Concurrency = 3
	r, err = Capacity(t.Context(), Options{Profile: "small"}, cfg, 10)
	if err == nil || err.Error() != "--binary is required" || len(r.Steps) != 0 {
		t.Fatalf("expected the missing binary error before measurement: %+v (%v)", r, err)
	}
}

func TestCapacityBounds(t *testing.T) {
	for _, rate := range []int{-1, 0, 11} {
		if _, err := Capacity(t.Context(), Options{}, ThroughputOptions{Rate: rate}, 10); err == nil || !strings.Contains(err.Error(), "--rate") {
			t.Fatalf("invalid initial rate %d: %v", rate, err)
		}
	}
	r, err := searchCapacity(t.Context(), math.MaxInt-1, math.MaxInt, func(rate int) (Result, error) {
		return capacityMeasurement(rate), nil
	})
	if err != nil || len(r.Steps) != 2 || r.Steps[1].TargetQPS != math.MaxInt || r.Status != "PASS" {
		t.Fatalf("did not stop at cap: %+v (%v)", r, err)
	}
	r, err = searchCapacity(t.Context(), 5, 10, func(rate int) (Result, error) {
		result := capacityMeasurement(rate)
		result.Throughput.Scenario = "mixed"
		result.Dataset.Views = make([]dataset.View, 3)
		setCapacityReceived(result.Throughput, nil, time.Second)
		return result, nil
	})
	if err != nil || len(r.Steps) != 2 || r.Steps[1].TargetQPS != 3 || r.LowerBoundQPS != nil {
		t.Fatalf("invalid mixed search: %+v (%v)", r, err)
	}
}

func TestCapacityInvalidEvidence(t *testing.T) {
	for _, reason := range []string{"unexpected_rcode", "postflight_invalid_answer", "invalid_probe_answer", "capacity_workload_changed"} {
		r, err := searchCapacity(t.Context(), 100, 500, func(rate int) (Result, error) {
			result := capacityMeasurement(rate)
			if rate != 100 {
				switch reason {
				case "invalid_probe_answer":
					return result, fmt.Errorf("private detail: %w", probe.ErrInvalidAnswer)
				case "capacity_workload_changed":
					result.Throughput.QuerySHA256 = "different"
				case "unexpected_rcode":
					result.Throughput.Client.RCodes = map[string]int64{"SERVFAIL": 1000}
					result.Throughput.checkAnswers()
				default:
					result.Throughput.invalidate(reason)
				}
			}
			return result, nil
		})
		if err != nil || r.Status != "INVALID" || !slices.Contains(r.InvalidReasons, reason) || len(r.Steps) != 2 ||
			r.Steps[1].SuccessfulQPS != nil || r.LowerBoundQPS == nil || *r.LowerBoundQPS != 100 {
			t.Fatalf("lost %s evidence: %+v (%v)", reason, r, err)
		}
		step := r.Steps[1]
		if r.Steps[0].Reproduction != nil || (step.Reproduction != nil) != (reason == "invalid_probe_answer") {
			t.Fatalf("unexpected reproduction inputs for %s: %+v", reason, r.Steps)
		}
		if in := step.Reproduction; in != nil && (in.ThroughputOptions == nil || in.Rate != step.TargetQPS) {
			t.Fatalf("lost failed step rate: %+v", step)
		}
		data, err := json.Marshal(r)
		if err != nil || strings.Contains(string(data), "private detail") || reason == "unexpected_rcode" && !strings.Contains(string(data), "SERVFAIL") {
			t.Fatalf("unexpected report for %s: %s (%v)", reason, data, err)
		}
	}
}

func TestCapacityFirstProbeFailure(t *testing.T) {
	r, err := searchCapacity(t.Context(), 100, 500, func(rate int) (Result, error) {
		result := capacityMeasurement(rate)
		result.Dataset = dataset.Manifest{Profile: "tiny", Seed: 37, ContentSHA256: "dataset-hash"}
		result.GOMAXPROCS = 7
		result.Ready.ServerVersion = "v1.2.3"
		result.Ready.GoVersion = "go1.27.4"
		result.Throughput.DNSPyre = "/private/client"
		result.Throughput.QType, result.Throughput.QuerySHA256 = "A", "query-hash"
		result.Throughput.Client.AttemptedQPS = math.NaN()
		return result, probe.ErrInvalidAnswer
	})
	if err != nil || r.Status != "INVALID" || len(r.Steps) != 1 || r.LowerBoundQPS != nil {
		t.Fatalf("unexpected capacity result: %+v (%v)", r, err)
	}
	versions := r.Steps[0].FailedVersions
	server, goVersion := versions.Server.Or(nil), versions.Go.Or(nil)
	if server == nil || *server != "v1.2.3" || goVersion == nil || *goVersion != "go1.27.4" {
		t.Fatal("lost ready server version on failed capacity step")
	}
	data, err := json.Marshal(r.Steps[0])
	if text := string(data); err != nil || strings.Contains(text, "private") ||
		strings.Contains(text, "v1.2.3") || strings.Contains(text, "go1.27.4") || strings.Contains(text, `"measurement"`) {
		t.Fatalf("published private or incomplete measurement: %s (%v)", data, err)
	}
	var step struct {
		Reproduction *Reproduction `json:"reproduction"`
	}
	if err := json.Unmarshal(data, &step); err != nil {
		t.Fatal(err)
	}
	in := step.Reproduction
	if in == nil || in.Dataset.ContentSHA256 != "dataset-hash" || in.GOMAXPROCS != 7 || in.ThroughputOptions == nil ||
		in.Rate != 100 || in.Scenario != "nxdomain" || in.QType != "A" || in.QuerySHA256 != "query-hash" {
		t.Fatalf("lost failed step inputs: %s", data)
	}
}

func TestCapacityShutdown(t *testing.T) {
	for _, tc := range []struct {
		reason   string
		canceled bool
	}{
		{"postflight_invalid_answer", false},
		{"postflight_invalid_answer", true},
		{"invalid_probe_answer", false},
		{"invalid_probe_answer", true},
		{"", false},
		{"", true},
	} {
		reason := tc.reason
		ctx, cancel := context.WithCancel(t.Context())
		waitErr := errors.New("exit status 17")
		r, err := searchCapacity(ctx, 100, 500, func(rate int) (Result, error) {
			result := capacityMeasurement(rate)
			switch rate {
			case 100:
				return result, nil
			case 200:
				if tc.canceled {
					cancel()
				}
				if reason == "invalid_probe_answer" {
					return Result{}, afterShutdown(probe.ErrInvalidAnswer, waitErr)
				}
				if reason != "" {
					result.Throughput.invalidate(reason)
				}
				return result, afterShutdown(nil, waitErr)
			default:
				t.Fatalf("continued search after shutdown failure: %d", rate)
				return Result{}, nil
			}
		})
		cancel()
		if tc.canceled && reason == "" {
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("expected cancellation without invalid evidence: %v", err)
			}
		} else if _, ok := errors.AsType[*ShutdownError](err); !ok || !errors.Is(err, waitErr) || errors.Is(err, probe.ErrInvalidAnswer) {
			t.Fatalf("lost shutdown failure for %+v: %v", tc, err)
		}
		if len(r.Steps) != 2 || r.LowerBoundQPS == nil || *r.LowerBoundQPS != 100 {
			t.Fatalf("lost previous step: %+v", r)
		}
		if reason == "" {
			if r.Status != "INCONCLUSIVE" || len(r.InvalidReasons) != 0 {
				t.Fatalf("shutdown alone is not a wrong answer: %+v", r)
			}
			continue
		}
		step := r.Steps[1]
		if r.Status != "INVALID" || !slices.Equal(r.InvalidReasons, []string{reason}) ||
			step.Status != "INVALID" || step.SuccessfulQPS != nil || (step.Measurement == nil) != (reason == "invalid_probe_answer") {
			t.Fatalf("incorrect %s evidence: %+v", reason, r)
		}
	}
}

func TestCapacityCanceledAfterWrongAnswer(t *testing.T) {
	for _, tc := range []struct {
		reason string
		answer error
	}{
		{"warmup_invalid_answer", ErrWarmupAnswer},
		{"wrong_answer", errLoadAnswer},
		{"unexpected_rcode", nil}, // Completed measurement, not a reproduction-only failure.
	} {
		t.Run(tc.reason, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			r, err := searchCapacity(ctx, 100, 500, func(rate int) (Result, error) {
				result := capacityMeasurement(rate)
				if rate == 100 {
					return result, nil
				}
				cancel()
				if tc.answer != nil {
					return result, errors.Join(tc.answer, ctx.Err())
				}
				result.Throughput.invalidate(tc.reason)
				return result, nil
			})
			if err != nil || r.Status != "INVALID" || !slices.Equal(r.InvalidReasons, []string{tc.reason}) ||
				len(r.Steps) != 2 || r.LowerBoundQPS == nil || *r.LowerBoundQPS != 100 {
				t.Fatalf("cancellation hid invalid evidence: status=%s reasons=%v err=%v", r.Status, r.InvalidReasons, err)
			}
			step := r.Steps[1]
			wantMeasurement, wantReproduction := tc.answer == nil, tc.answer != nil
			if step.Status != "INVALID" || step.SuccessfulQPS != nil ||
				(step.Measurement != nil) != wantMeasurement || (step.Reproduction != nil) != wantReproduction {
				t.Fatalf("wrong evidence for canceled step: %+v", step)
			}
		})
	}
}

func TestCapacityInterrupted(t *testing.T) {
	for _, interrupt := range []bool{false, true} {
		ctx, cancel := context.WithCancel(t.Context())
		r, err := searchCapacity(ctx, 100, 500, func(rate int) (Result, error) {
			if rate == 100 {
				return capacityMeasurement(rate), nil
			}
			if interrupt {
				cancel()
			}
			return Result{}, errors.New("private detail")
		})
		cancel()
		if err == nil || strings.Contains(err.Error(), "private detail") || errors.Is(err, context.Canceled) != interrupt ||
			r.Status != "INCONCLUSIVE" || len(r.Steps) != 2 || r.LowerBoundQPS == nil || *r.LowerBoundQPS != 100 {
			t.Fatalf("failed to stop with prior evidence: %+v (%v)", r, err)
		}
	}
}
