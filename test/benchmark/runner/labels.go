package runner

import (
	"encoding/json"
	"strconv"

	"github.com/chenwei791129/ShadowDNS/test/benchmark/dataset"
	"github.com/chenwei791129/ShadowDNS/test/benchmark/observe"
	"github.com/miekg/dns"
)

// MarshalJSON filters only the published copy: unexpected labels still count
// when validating answers and classifying capacity steps.
func (r Result) MarshalJSON() ([]byte, error) {
	views := r.Dataset.Views
	filter := func(s *observe.Snapshot) {
		s.ZonesLoaded = viewCounts(s.ZonesLoaded, views)
		s.ZonesBackup = viewCounts(s.ZonesBackup, views)
		s.ViewSelected = viewCounts(s.ViewSelected, views)
		s.ViewSelectedECS = viewCounts(s.ViewSelectedECS, views)
	}
	filter(&r.Ready)
	filter(&r.Preflight)
	filter(&r.Idle)
	filter(&r.Postflight)
	if r.Throughput != nil {
		t := *r.Throughput
		filter(&t.Before)
		filter(&t.After)
		t.Server.ViewSelected = viewCounts(t.Server.ViewSelected, views)
		t.Server.ViewSelectedECS = viewCounts(t.Server.ViewSelectedECS, views)
		t.Server.RCodes = responseCodes(t.Server.RCodes)
		r.Throughput = &t
	}
	type result Result
	return json.Marshal(result(r))
}

func viewCounts[T float64 | int64](counts map[string]T, views []dataset.View) map[string]T {
	if counts == nil {
		return nil
	}
	out := make(map[string]T)
	for _, v := range views {
		if n, ok := counts[v.Name]; ok {
			out[v.Name] = n
		}
	}
	return out
}

func responseCodes(counts map[string]int64) map[string]int64 {
	if counts == nil {
		return nil
	}
	out := make(map[string]int64)
	for code, n := range counts {
		// ShadowDNS emits unnamed 12-bit RCODEs in decimal.
		if _, known := dns.StringToRcode[code]; !known {
			if value, err := strconv.ParseUint(code, 10, 12); err != nil || strconv.FormatUint(value, 10) != code {
				code = "OTHER"
			}
		}
		out[code] += n
	}
	return out
}
