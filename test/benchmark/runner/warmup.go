package runner

import (
	"errors"
	"fmt"

	"github.com/chenwei791129/ShadowDNS/test/benchmark/load"
	"github.com/chenwei791129/ShadowDNS/test/benchmark/probe"
	"github.com/chenwei791129/ShadowDNS/test/benchmark/stats"
)

// ErrWarmupAnswer follows the same reproduction-only path as an invalid probe.
var ErrWarmupAnswer = fmt.Errorf("warmup: %w", probe.ErrInvalidAnswer)

var errLoadAnswer = fmt.Errorf("load: %w", probe.ErrInvalidAnswer)

// InvalidAnswerReason labels early failures without publishing raw errors.
func InvalidAnswerReason(err error) string {
	if errors.Is(err, ErrWarmupAnswer) {
		return "warmup_invalid_answer"
	}
	if errors.Is(err, errLoadAnswer) {
		return "wrong_answer"
	}
	return "invalid_probe_answer"
}

func checkWarmup(opts ThroughputOptions, result load.Result) error {
	err := checkClientReports(opts, result)
	if errors.Is(err, errLoadAnswer) {
		return ErrWarmupAnswer
	}
	if err == nil && len(result.Inputs) != 1 {
		// Also reject missing reports and aggregate counter overflow.
		_, err = stats.Merge(result.Inputs, result.Elapsed)
	}
	if err != nil {
		return fmt.Errorf("warmup: %w", err)
	}
	return nil
}

// Check each complete report independently: a broken peer cannot disprove a
// wrong answer. Neither warmup nor a failed measurement needs server counters.
func checkClientReports(opts ThroughputOptions, result load.Result) error {
	var reportErr error
	for i := range result.Inputs {
		c, err := stats.Merge(result.Inputs[i:i+1], result.Elapsed)
		if err != nil {
			reportErr = err
			continue
		}
		if c.IOErrors == c.Requests {
			continue // Timeouts alone do not establish a wrong answer.
		}
		view := ThroughputResult{ThroughputOptions: opts, Client: c}
		view.checkAnswers()
		if len(view.InvalidReasons) != 0 {
			return errLoadAnswer
		}
		if opts.Scenario == "mixed" {
			workers := load.Share(opts.Concurrency, i, len(result.Inputs))
			nx := c.RCodes["NXDOMAIN"]
			lo, hi := mixedAttemptNX(c.Requests, int64(workers), nx, c.Negative-nx, c.Responses-c.Negative)
			if lo > hi {
				return errLoadAnswer
			}
		}
	}
	return reportErr
}
