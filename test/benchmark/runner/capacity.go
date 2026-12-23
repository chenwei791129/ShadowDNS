package runner

import (
	"context"
	"errors"
	"math/big"
	"strings"
	"time"

	"github.com/chenwei791129/ShadowDNS/test/benchmark/probe"
)

// CapacityResult reports a demonstrated lower bound, never a server ceiling.
type CapacityResult struct {
	MaxRate        int            `json:"max_target_qps"`
	Status         string         `json:"status"`
	LowerBoundQPS  *float64       `json:"lower_bound_qps"`
	Steps          []CapacityStep `json:"steps"`
	InvalidReasons []string       `json:"invalid_reasons"`
}

type CapacityStep struct {
	TargetQPS         int           `json:"target_qps"`
	ActualSentQPS     *float64      `json:"actual_sent_qps"` // Recorded attempts cannot establish wire sends.
	AttemptedQPS      *float64      `json:"attempted_qps"`
	ServerReceivedQPS *float64      `json:"server_received_qps"`
	SuccessfulQPS     *float64      `json:"successful_qps"`
	Status            string        `json:"status"`
	Reasons           []string      `json:"reasons"`
	Measurement       *Result       `json:"measurement,omitempty"`
	Reproduction      *Reproduction `json:"reproduction,omitempty"`
	FailedVersions    Versions      `json:"-"`
}

// Capacity runs independent throughput measurements, changing only the rate.
func Capacity(ctx context.Context, opts Options, cfg ThroughputOptions, maxRate int) (CapacityResult, error) {
	if cfg.Rate <= 0 || cfg.Rate > maxRate {
		return CapacityResult{}, errors.New("capacity requires 0 < --rate <= --max-rate")
	}
	if err := cfg.NormalizeFor(opts.Profile, false); err != nil {
		return CapacityResult{}, err
	}
	if opts.Binary == "" {
		return CapacityResult{}, errors.New("--binary is required")
	}
	return searchCapacity(ctx, cfg.Rate, maxRate, func(rate int) (Result, error) {
		cfg.Rate = rate
		return Throughput(ctx, opts, cfg)
	})
}

func searchCapacity(ctx context.Context, rate, maxRate int, measure func(int) (Result, error)) (CapacityResult, error) {
	r := CapacityResult{MaxRate: maxRate, Status: "INCONCLUSIVE", InvalidReasons: []string{}}
	low, high := 0, 0
	uncertain := false
	// Doubling is bounded by the integer width. Limit the more expensive fine search.
	remaining := 5
	if rate == maxRate {
		remaining = 0 // Explicit single-point measurement, even if delivery falls short.
	}
	for {
		if err := ctx.Err(); err != nil {
			return r, err
		}
		result, err := measure(rate)
		// Classify the completed step before stopping the search on shutdown failure.
		shutdown, _ := errors.AsType[*ShutdownError](err)
		if shutdown != nil && !errors.Is(err, probe.ErrInvalidAnswer) {
			err = nil
		}
		step, err := r.capacityStep(rate, &result, err)
		r.Steps = append(r.Steps, step)
		// A late cancellation must not hide invalid evidence needed for publication.
		if cancelErr := ctx.Err(); cancelErr != nil && step.Status != "INVALID" {
			return r, cancelErr
		}
		if shutdown != nil {
			err = shutdown
		}
		if step.Status == "INVALID" {
			r.Status, r.InvalidReasons = step.Status, step.Reasons
			return r, err
		}
		if err != nil {
			return r, err
		}
		if step.Status == "PASS" {
			if r.LowerBoundQPS == nil || *step.SuccessfulQPS > *r.LowerBoundQPS {
				r.LowerBoundQPS = step.SuccessfulQPS
			}
			low = rate
			if high == 0 && rate < maxRate {
				rate += min(rate, maxRate-rate)
				continue
			}
		} else {
			uncertain = uncertain || step.Status == "INCONCLUSIVE"
			high = rate
			if len(r.Steps) == 1 && result.Throughput.Scenario == "mixed" {
				low = len(result.Dataset.Views) - 1 // At least one QPS per view.
			}
		}
		if remaining == 0 || high-low <= 1 {
			break
		}
		rate = low + (high-low)/2
		remaining--
	}
	if r.LowerBoundQPS != nil && !uncertain {
		r.Status = "PASS"
	}
	return r, nil
}

func meetsCapacityDelivery(received *int64, elapsed time.Duration, rate int) bool {
	if received == nil || elapsed <= 0 {
		return false
	}
	// Cross-multiply in nanoseconds to keep the inclusive 98% boundary exact.
	actual := new(big.Int).Mul(big.NewInt(*received), big.NewInt(100*int64(time.Second)))
	target := new(big.Int).Mul(big.NewInt(int64(rate)), big.NewInt(elapsed.Nanoseconds()))
	target.Mul(target, big.NewInt(98))
	return actual.Cmp(target) >= 0
}

func (r *CapacityResult) capacityStep(rate int, result *Result, err error) (CapacityStep, error) {
	s := CapacityStep{TargetQPS: rate, Status: "PASS", Reasons: []string{}}
	if errors.Is(err, probe.ErrInvalidAnswer) {
		s.Status, s.Reasons = "INVALID", []string{InvalidAnswerReason(err)}
		s.Reproduction = result.Reproduction()
		s.FailedVersions = result.ServerVersions()
		return s, nil // Publish the evidence before the caller rejects the run.
	}
	if err != nil {
		s.Status, s.Reasons = "INCONCLUSIVE", []string{"measurement_error"}
		return s, errors.New("capacity throughput measurement failed")
	}
	t := result.Throughput
	t.Processes.Inputs = nil // Do not retain raw client reports across steps.
	if len(r.Steps) > 0 {
		first := r.Steps[0].Measurement
		if first.Dataset.ContentSHA256 != result.Dataset.ContentSHA256 || first.Throughput.QuerySHA256 != t.QuerySHA256 {
			t.invalidate("capacity_workload_changed")
		}
	}
	c := &t.Client
	s.Measurement, s.AttemptedQPS, s.ServerReceivedQPS = result, &c.AttemptedQPS, t.ServerReceivedQPS
	insufficientDelivery := !meetsCapacityDelivery(t.Server.Requests, t.Processes.Elapsed, rate)
	// With insufficient delivery, timeouts alone are not evidence of wrong answers.
	for _, reason := range t.InvalidReasons {
		kind, _, _ := strings.Cut(reason, ":")
		if !insufficientDelivery || kind != "no_matching_responses" {
			s.Status, s.Reasons = "INVALID", t.InvalidReasons
			return s, nil
		}
	}
	// Throughput has checked the scenario, including expected NXDOMAIN and NODATA.
	s.SuccessfulQPS = &c.CompletedQPS
	if c.P99NS == nil || *c.P99NS > int64(20*time.Millisecond) {
		s.Status = "FAIL"
		s.Reasons = append(s.Reasons, "p99_above_20ms_or_missing")
	}
	if c.IOErrors > c.Requests/1000 {
		s.Status = "FAIL"
		s.Reasons = append(s.Reasons, "io_errors_above_0.1_percent")
	}
	if insufficientDelivery {
		s.Status = "INCONCLUSIVE"
		s.Reasons = append(s.Reasons, "delivery_below_98_percent_or_unverified")
	}
	return s, nil
}
