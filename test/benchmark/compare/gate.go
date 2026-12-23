// Package compare evaluates paired ShadowDNS benchmark measurements.
package compare

import (
	"fmt"
	"math/big"
	"reflect"
	"slices"
	"strings"

	"github.com/chenwei791129/ShadowDNS/test/benchmark/runner"
)

type Pair struct {
	Round          int                  `json:"round"`
	Scenario       string               `json:"scenario"`
	Mode           string               `json:"mode"`
	Order          string               `json:"order"`
	Baseline       *runner.Result       `json:"baseline"`
	Candidate      *runner.Result       `json:"candidate"`
	InvalidReasons []string             `json:"invalid_reasons"`
	FailedSide     string               `json:"failed_side,omitempty"`
	Reproduction   *runner.Reproduction `json:"reproduction,omitempty"`
}

type Group struct {
	Scenario string `json:"scenario"`
	Mode     string `json:"mode"`
}

type Decision struct {
	Verdict   string    `json:"verdict"`
	Reasons   []string  `json:"reasons"`
	Summaries []Summary `json:"summaries"`
}

// Summary reports signed median changes in percent and ranges in percentage points.
// A null metric means no complete set of comparable pairs was available.
type Summary struct {
	Scenario         string   `json:"scenario"`
	Mode             string   `json:"mode"`
	Verdict          string   `json:"verdict"`
	Reasons          []string `json:"reasons"`
	QPSPercent       *float64 `json:"qps_percent"`
	P99Percent       *float64 `json:"p99_percent"`
	IdleRSSPercent   *float64 `json:"idle_rss_percent"`
	ActiveRSSPercent *float64 `json:"active_rss_percent"`
	CPUPercent       *float64 `json:"cpu_percent"`
	StartupPercent   *float64 `json:"startup_percent"`
	QPSRangePP       *float64 `json:"qps_range_pp"`
	P99RangePP       *float64 `json:"p99_range_pp"`
}

const (
	pass         = "PASS"
	warn         = "WARN"
	inconclusive = "INCONCLUSIVE"
	fail         = "FAIL"
)

// Evaluate keeps the requested groups, including those with no measurements.
// A confirmed wrong answer is decisive even if the run stopped early.
func Evaluate(pairs []Pair, groups []Group, rounds int, formal bool) Decision {
	byGroup := make(map[Group][]Pair)
	for _, p := range pairs {
		g := Group{p.Scenario, p.Mode}
		byGroup[g] = append(byGroup[g], p)
	}
	severity := map[string]int{pass: 0, warn: 1, inconclusive: 2, fail: 3}
	d := Decision{Verdict: pass, Reasons: []string{}, Summaries: []Summary{}}
	for _, g := range groups {
		s := summarize(g, byGroup[g], rounds, formal)
		delete(byGroup, g)
		d.Summaries = append(d.Summaries, s)
		for _, reason := range s.Reasons {
			d.Reasons = append(d.Reasons, g.Scenario+"/"+g.Mode+": "+reason)
		}
		if severity[s.Verdict] > severity[d.Verdict] {
			d.Verdict = s.Verdict
		}
	}
	if len(groups) == 0 || len(byGroup) != 0 {
		d.Reasons = append(d.Reasons, "missing_or_unexpected_group")
		if d.Verdict != fail {
			d.Verdict = inconclusive
		}
		for _, extra := range byGroup {
			if slices.ContainsFunc(extra, wrongAnswer) {
				d.Verdict = fail
				d.Reasons = append(d.Reasons, "wrong_answer")
				break
			}
		}
	}
	return d
}

func wrongAnswer(p Pair) bool {
	if slices.ContainsFunc(p.InvalidReasons, answerError) {
		return true
	}
	for _, r := range []*runner.Result{p.Baseline, p.Candidate} {
		if r != nil && r.Throughput != nil && slices.ContainsFunc(r.Throughput.InvalidReasons, answerError) {
			return true
		}
	}
	return false
}

// Count discrepancies and missing responses alone do not establish a wrong answer.
func answerError(reason string) bool {
	kind, _, _ := strings.Cut(reason, ":")
	switch kind {
	case "wrong_answer", "invalid_probe_answer", "postflight_invalid_answer", "id_mismatch", "truncated",
		"unexpected_rcode", "expected_negative", "unexpected_negative", "mixed_client_distribution_mismatch",
		"mixed_too_many_nxdomain", "mixed_too_many_nodata", "mixed_too_many_negative",
		"mixed_too_few_nxdomain", "mixed_too_few_nodata", "mixed_too_few_negative":
		return true
	}
	return false
}

func summarize(g Group, pairs []Pair, rounds int, formal bool) Summary {
	s := Summary{Scenario: g.Scenario, Mode: g.Mode, Verdict: inconclusive, Reasons: []string{}}
	if slices.ContainsFunc(pairs, wrongAnswer) {
		s.Verdict = fail
		s.Reasons = append(s.Reasons, "wrong_answer")
		return s
	}
	if reason := comparablePairs(g, pairs, rounds); reason != "" {
		s.Reasons = append(s.Reasons, reason)
		return s
	}
	s.QPSPercent, s.QPSRangePP = paired(pairs, func(r *runner.Result) *float64 { return &r.Throughput.Client.CompletedQPS })
	s.P99Percent, s.P99RangePP = paired(pairs, func(r *runner.Result) *int64 { return r.Throughput.Client.P99NS })
	s.IdleRSSPercent, _ = paired(pairs, func(r *runner.Result) *uint64 { return r.RSS.Idle })
	s.ActiveRSSPercent, _ = paired(pairs, func(r *runner.Result) *uint64 { return r.Throughput.ServerPeakRSS })
	s.CPUPercent, _ = paired(pairs, func(r *runner.Result) *float64 { return r.Throughput.ServerCPUCores })
	s.StartupPercent, _ = paired(pairs, func(r *runner.Result) *int64 { return &r.StartupNS })

	s.judge(formal && rounds == 3)
	return s
}

func (s *Summary) judge(formal bool) {
	if !formal {
		s.Reasons = append(s.Reasons, "not_formal_three_round_comparison")
	}
	if s.QPSRangePP != nil && *s.QPSRangePP > 10 {
		s.Reasons = append(s.Reasons, "qps_range_above_10_pp")
	}
	if s.P99RangePP != nil && *s.P99RangePP > 30 {
		s.Reasons = append(s.Reasons, "p99_range_above_30_pp")
	}
	resources := []struct {
		name   string
		change *float64
	}{
		{"idle_rss", s.IdleRSSPercent}, {"active_rss", s.ActiveRSSPercent},
		{"cpu", s.CPUPercent}, {"startup", s.StartupPercent},
	}
	if s.QPSPercent == nil {
		s.Reasons = append(s.Reasons, "qps_unavailable")
	}
	if s.P99Percent == nil {
		s.Reasons = append(s.Reasons, "p99_unavailable")
	}
	for _, resource := range resources {
		if resource.change == nil {
			s.Reasons = append(s.Reasons, resource.name+"_unavailable")
		}
	}
	if len(s.Reasons) != 0 {
		return
	}
	s.Verdict = pass
	for _, resource := range resources {
		if *resource.change > 10 {
			s.Verdict = warn
			s.Reasons = append(s.Reasons, resource.name+"_increase_above_10_percent")
		}
	}
	if *s.QPSPercent < -5 {
		s.Verdict = fail
		s.Reasons = append(s.Reasons, "qps_drop_above_5_percent")
	}
	if *s.P99Percent > 15 {
		s.Verdict = fail
		s.Reasons = append(s.Reasons, "p99_increase_above_15_percent")
	}
}

func comparablePairs(g Group, pairs []Pair, rounds int) string {
	if rounds <= 0 || len(pairs) != rounds {
		return "incomplete_rounds"
	}
	first := pairs[0].Baseline
	for i, p := range pairs {
		if p.Round != i+1 || p.Order != [2]string{"AB", "BA"}[i%2] {
			return "invalid_round_order"
		}
		if len(p.InvalidReasons) != 0 {
			return "invalid_pair"
		}
		for _, r := range []*runner.Result{p.Baseline, p.Candidate} {
			if reason := measurementIssue(g, r, first); reason != "" {
				return reason
			}
		}
	}
	return ""
}

func measurementIssue(g Group, r, first *runner.Result) string {
	if r == nil || r.Throughput == nil {
		return "missing_measurement"
	}
	t := r.Throughput
	switch {
	case len(t.InvalidReasons) != 0:
		return "invalid_measurement"
	case t.Client.IOErrors != 0:
		return "io_errors"
	case t.Rate != 0 || t.Delivery != "unlimited":
		return "limited_or_unverified_load"
	case r.Dataset.ContentSHA256 == "" || t.QuerySHA256 == "" ||
		r.Dataset.ContentSHA256 != first.Dataset.ContentSHA256 || t.QuerySHA256 != first.Throughput.QuerySHA256:
		return "missing_or_changed_workload_hash"
	case r.Dataset.Mode != g.Mode || t.Scenario != g.Scenario || t.Transport != "udp" || r.GOMAXPROCS <= 0:
		return "invalid_configuration"
	case !reflect.DeepEqual(r.Reproduction(), first.Reproduction()) || t.DNSPyre != first.Throughput.DNSPyre ||
		t.RateWindow != first.Throughput.RateWindow || r.RSS.IntervalMS != first.RSS.IntervalMS:
		return "incomparable_configuration"
	}
	return ""
}

// Use the reported decimal readings so, for example, 1.0 to 1.1 cores is
// exactly 10%. Round only after computing the paired median and spread.
func paired[T int64 | uint64 | float64](pairs []Pair, metric func(*runner.Result) *T) (*float64, *float64) {
	changes := make([]*big.Rat, 0, len(pairs))
	for _, p := range pairs {
		a, b := metric(p.Baseline), metric(p.Candidate)
		if a == nil || b == nil || *a <= 0 || *b < 0 {
			return nil, nil
		}
		base, okA := new(big.Rat).SetString(fmt.Sprint(*a))
		candidate, okB := new(big.Rat).SetString(fmt.Sprint(*b))
		if !okA || !okB {
			return nil, nil
		}
		delta := new(big.Rat).Sub(candidate, base)
		delta.Quo(delta, base)
		delta.Mul(delta, big.NewRat(100, 1))
		changes = append(changes, delta)
	}
	slices.SortFunc(changes, (*big.Rat).Cmp)
	n := len(changes)
	spread, _ := new(big.Rat).Sub(changes[n-1], changes[0]).Float64()
	middle := new(big.Rat).Add(changes[(n-1)/2], changes[n/2])
	median, _ := middle.Quo(middle, big.NewRat(2, 1)).Float64()
	return &median, &spread
}
