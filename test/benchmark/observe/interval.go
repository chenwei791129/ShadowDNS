package observe

import (
	"errors"
	"fmt"
	"math"
	"time"

	dto "github.com/prometheus/client_model/go"
)

// Latency is the server's processing histogram, not client round-trip time.
// Each finite upper bound (ns) includes all shorter requests; Count includes +Inf.
type Latency struct {
	Count      uint64           `json:"count"`
	SumSeconds float64          `json:"sum_seconds"`
	Buckets    map[int64]uint64 `json:"cumulative_count_le_ns"`
}

func (s *Snapshot) addLatency(h *dto.Histogram) error {
	if h == nil || h.SampleCount == nil || finite(h.SampleSum) == nil {
		return errors.New("missing server latency count or sum")
	}
	if s.latency == nil {
		s.latency = &Latency{Buckets: make(map[int64]uint64)}
	}
	s.latency.Count += h.GetSampleCount()
	s.latency.SumSeconds += h.GetSampleSum()
	for _, b := range h.Bucket {
		if math.IsInf(b.GetUpperBound(), 1) {
			continue
		}
		if finite(b.UpperBound) == nil || b.CumulativeCount == nil {
			return errors.New("invalid server latency bucket")
		}
		bound := int64(math.Round(b.GetUpperBound() * float64(time.Second)))
		s.latency.Buckets[bound] += b.GetCumulativeCount()
	}
	return nil
}

type Interval struct {
	Requests        *int64           `json:"requests"`
	RCodes          map[string]int64 `json:"rcodes"`
	ViewSelected    map[string]int64 `json:"view_selected_without_ecs_geo"`
	ViewSelectedECS map[string]int64 `json:"view_selected_with_ecs_geo"`
	ECSIPv4Valid    *int64           `json:"ecs_ipv4_valid"`
	Latency         Latency          `json:"latency"`
}

// Since subtracts a post-probe (or post-warmup) baseline from the last
// scrape before postflight. New response codes start at zero.
func (s Snapshot) Since(before Snapshot) (Interval, error) {
	var d Interval
	if before.requests != nil && s.requests != nil {
		if *s.requests < *before.requests {
			return d, errors.New("server request counter reset")
		}
		d.Requests = new(*s.requests - *before.requests)
	}
	if before.rcodes == nil || s.rcodes == nil {
		return d, errors.New("missing server response counters")
	}
	var err error
	if d.RCodes, err = deltas(before.rcodes, s.rcodes); err != nil {
		return d, err
	}
	if d.ViewSelected, err = deltas(before.ViewSelected, s.ViewSelected); err != nil {
		return d, err
	}
	if d.ViewSelectedECS, err = deltas(before.ViewSelectedECS, s.ViewSelectedECS); err != nil {
		return d, err
	}
	if s.ECSIPv4Valid != nil {
		d.ECSIPv4Valid = new(int64(*s.ECSIPv4Valid))
		if before.ECSIPv4Valid != nil {
			*d.ECSIPv4Valid -= int64(*before.ECSIPv4Valid)
		}
		if *d.ECSIPv4Valid < 0 {
			return d, errors.New("server ECS counter reset")
		}
	} else if before.ECSIPv4Valid != nil {
		return d, errors.New("missing server ECS counter")
	}
	a, b := before.latency, s.latency
	if a == nil || b == nil || a.Count > b.Count || a.SumSeconds > b.SumSeconds || len(a.Buckets) == 0 || len(a.Buckets) != len(b.Buckets) {
		return d, errors.New("missing or inconsistent server latency histogram")
	}
	d.Latency = Latency{Count: b.Count - a.Count, SumSeconds: b.SumSeconds - a.SumSeconds, Buckets: make(map[int64]uint64)}
	for upper, start := range a.Buckets {
		end, ok := b.Buckets[upper]
		if !ok || end < start {
			return d, errors.New("server latency bucket changed or reset")
		}
		d.Latency.Buckets[upper] = end - start
	}
	return d, nil
}

func deltas[T int64 | float64](before, after map[string]T) (map[string]int64, error) {
	out := make(map[string]int64)
	for key, v := range before {
		if end, ok := after[key]; !ok || end < v {
			return nil, fmt.Errorf("counter %q missing or reset", key)
		}
	}
	for key, v := range after {
		out[key] = int64(v - before[key])
	}
	return out, nil
}
