package runner

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/chenwei791129/ShadowDNS/test/benchmark/dataset"
	"github.com/chenwei791129/ShadowDNS/test/benchmark/load"
	"github.com/chenwei791129/ShadowDNS/test/benchmark/probe"
	"github.com/chenwei791129/ShadowDNS/test/benchmark/stats"
)

func fakeClient(t *testing.T, in stats.Input) string {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "fake-client")
	script := fmt.Sprintf(`#!/bin/bash
set -eu
for arg in "$@"; do
  if [[ "${arg}" == --csv=* ]]; then
    printf '%%s' '%s' > "${arg#--csv=}"
  fi
done
printf '%%s' '%s'
`, in.CSV, in.JSON)
	if err := os.WriteFile(bin, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	return bin
}

func TestClientAnswerSurvivesFailedScrape(t *testing.T) {
	bin := fakeClient(t, servfailInput())
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if calls.Add(1) > 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		_, _ = fmt.Fprintln(w, `shadowdns_build_info{version="v1.2.3"} 1`)
	}))
	defer srv.Close()
	cfg := load.Config{Binary: bin, QueryFile: bin, Address: "127.0.0.1:53", Transport: "udp", QType: "A",
		Concurrency: 1, Duration: time.Second}
	r := Result{Throughput: &ThroughputResult{ThroughputOptions: ThroughputOptions{Scenario: "direct"}}}
	err := r.measureLoad(t.Context(), cfg, 0, srv.URL, &window{})
	if !errors.Is(err, probe.ErrInvalidAnswer) || errors.Is(err, ErrWarmupAnswer) || !strings.Contains(err.Error(), "503") {
		t.Fatalf("lost SERVFAIL on failed scrape: %v", err)
	}
}

func TestWarmupWrongAnswerStopsMeasurement(t *testing.T) {
	// Two workers can return 20 positives, but the second view's single
	// worker must have completed a block containing three negatives.
	bin := fakeClient(t, successInput(20))
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprintln(w, `shadowdns_build_info{version="v1.2.3"} 1`)
	}))
	defer srv.Close()
	cfg := load.Config{Binary: bin, QueryFile: bin, Address: "127.0.0.1:53", Transport: "udp", QType: "A",
		Concurrency: 3, Duration: time.Second, Views: []dataset.View{{ECS: "192.0.2.0/24"}, {ECS: "192.0.2.0/25"}}}
	r := Result{Throughput: &ThroughputResult{ThroughputOptions: ThroughputOptions{
		Scenario: "mixed", Warmup: time.Second, Concurrency: cfg.Concurrency,
	}}}
	var active window
	err := r.measureLoad(t.Context(), cfg, 0, srv.URL, &active)
	if !errors.Is(err, ErrWarmupAnswer) || !errors.Is(err, probe.ErrInvalidAnswer) || !active.start.IsZero() || r.Throughput.Processes.Inputs != nil {
		t.Fatalf("wrong warmup answer: err=%v, measurement started=%t", err, !active.start.IsZero())
	}
}

func TestWarmupClientAnswers(t *testing.T) {
	report := func(success, negative, mismatch, truncated int, codes string) stats.Input {
		n := success + negative
		return stats.Input{
			JSON: fmt.Appendf(nil, `{"totalRequests":%d,"totalSuccessResponses":%d,"totalNegativeResponses":%d,"totalErrorResponses":0,"totalIOErrors":0,"totalIDmismatch":%d,"totalTruncatedResponses":%d,"responseRcodes":{%s}}`,
				n+mismatch, success, negative, mismatch, truncated, codes),
			CSV: fmt.Appendf(nil, "From (ns),To (ns),Count\n1,1,%d\n", n),
		}
	}
	nx := report(0, 1, 0, 0, `"NXDOMAIN":1`)
	nodata := report(0, 1, 0, 0, `"NOERROR":1`)
	block := report(17, 3, 0, 0, `"NXDOMAIN":2,"NOERROR":18`)
	for _, tc := range []struct {
		name, scenario string
		inputs         []stats.Input
		wantErr        error
	}{
		{"expected NX", "nxdomain", []stats.Input{nx}, nil},
		{"expected NODATA", "nodata", []stats.Input{nodata}, nil},
		{"unexpected rcode", "nodata", []stats.Input{nx}, ErrWarmupAnswer},
		{"unexpected negative", "direct", []stats.Input{nodata}, ErrWarmupAnswer},
		{"unexpected positive", "nodata", []stats.Input{successInput(1)}, ErrWarmupAnswer},
		{"id mismatch only", "direct", []stats.Input{report(0, 0, 1, 0, "")}, ErrWarmupAnswer},
		{"truncated", "direct", []stats.Input{report(1, 0, 0, 1, `"NOERROR":1`)}, ErrWarmupAnswer},
		{"no replies", "direct", []stats.Input{timeoutInput()}, nil},
		{"mixed timeout", "mixed", []stats.Input{block, timeoutInput()}, nil},
		{"mixed worker tails", "mixed", []stats.Input{successInput(20), block}, nil},
		{"mixed complete", "mixed", []stats.Input{block, block}, nil},
		{"mixed impossible combination", "mixed", []stats.Input{report(19, 3, 0, 0, `"NOERROR":22`), block}, ErrWarmupAnswer},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := checkWarmup(ThroughputOptions{Scenario: tc.scenario, Concurrency: 3}, load.Result{Inputs: tc.inputs, Elapsed: time.Second})
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("want %v, got %v", tc.wantErr, err)
			}
		})
	}
}

func TestWarmupCapacityFailure(t *testing.T) {
	r, err := searchCapacity(t.Context(), 100, 500, func(rate int) (Result, error) {
		return capacityMeasurement(rate), ErrWarmupAnswer
	})
	if err != nil || r.Status != "INVALID" || len(r.Steps) != 1 || r.LowerBoundQPS != nil {
		t.Fatalf("unexpected capacity result: %+v (%v)", r, err)
	}
	step := r.Steps[0]
	if step.Measurement != nil || step.AttemptedQPS != nil || step.Reproduction == nil || step.Reproduction.Rate != 100 ||
		len(step.Reasons) != 1 || step.Reasons[0] != "warmup_invalid_answer" {
		t.Fatalf("unexpected warmup evidence: %+v", step)
	}
}
