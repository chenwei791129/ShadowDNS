package stats

import (
	"encoding/json"
	"maps"
	"strings"
	"testing"
	"time"
)

const header = "From (ns), To (ns), Count\n"

func TestMerge(t *testing.T) {
	inputs := []Input{
		{
			JSON: []byte(`{
				"totalRequests":98,"totalSuccessResponses":85,"totalNegativeResponses":8,
				"totalErrorResponses":1,"totalIOErrors":2,"totalIDmismatch":2,"totalTruncatedResponses":1,
				"responseRcodes":{"NOERROR":90,"NXDOMAIN":3,"SERVFAIL":1},
				"benchmarkDurationSeconds":1.9,"queriesPerSecond":51.58,"latencyStats":{"p99Ms":0}
			}`),
			CSV: []byte(header + "0, 0, 0\n1000, 1000, 49\n2048, 2049, 44\n32768, 32799, 1\n"),
		},
		{
			JSON: []byte(`{
				"totalRequests":7,"totalSuccessResponses":4,"totalNegativeResponses":2,
				"totalErrorResponses":0,"totalIOErrors":1,"totalIDmismatch":0,"totalTruncatedResponses":2,
				"responseRcodes":{"NOERROR":5,"NXDOMAIN":1},"benchmarkDurationSeconds":1.8
			}`),
			CSV: []byte(header + "2048, 2049, 1\n32768, 32799, 3\n65536, 65599, 2\n"),
		},
	}
	got, err := Merge(inputs, 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if got.Requests != 105 || got.Responses != 100 || got.IOErrors != 3 || got.IDMismatch != 2 || got.Truncated != 3 ||
		got.Negative != 10 || !maps.Equal(got.RCodes, map[string]int64{"NOERROR": 95, "NXDOMAIN": 4, "SERVFAIL": 1}) ||
		got.AttemptedQPS != 52.5 || got.CompletedQPS != 50 {
		t.Fatalf("unexpected counts or rates: %+v", got)
	}
	// Cumulative counts are 49, 94, 98, 100, even though the processes omit different buckets.
	if got.P50NS == nil || *got.P50NS != 2049 || got.P95NS == nil || *got.P95NS != 32799 || got.P99NS == nil || *got.P99NS != 65599 {
		t.Fatalf("unexpected merged percentiles: %v", asJSON(t, got))
	}
	data := asJSON(t, got)
	if !strings.Contains(data, `"attempted_qps":52.5`) || strings.Contains(data, `"sent_qps"`) {
		t.Fatalf("unexpected rate fields: %s", data)
	}
}

func asJSON(t *testing.T, s Summary) string {
	t.Helper()
	b, err := json.Marshal(s)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestMergeNoResponses(t *testing.T) {
	// dnspyre omits responseRcodes and emits only the CSV header in this case.
	in := Input{JSON: []byte(`{
		"totalRequests":3,"totalSuccessResponses":0,"totalNegativeResponses":0,
		"totalErrorResponses":0,"totalIOErrors":2,"totalIDmismatch":1,"totalTruncatedResponses":1
	}`), CSV: []byte(header)}
	got, err := Merge([]Input{in}, 500*time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	if got.AttemptedQPS != 6 || got.CompletedQPS != 0 || got.IOErrors != 2 || got.IDMismatch != 1 || got.Truncated != 1 ||
		got.P50NS != nil || got.P95NS != nil || got.P99NS != nil || len(got.RCodes) != 0 {
		t.Fatalf("unexpected client-only outcomes: %+v", got)
	}
}

const report = `{"totalRequests":11,"totalSuccessResponses":11,"totalNegativeResponses":0,"totalErrorResponses":0,"totalIOErrors":0,"totalIDmismatch":0,"totalTruncatedResponses":0,"responseRcodes":{"NOERROR":11}}`

func TestMergeHDRRank(t *testing.T) {
	in := Input{JSON: []byte(report), CSV: []byte(header + "2047, 2047, 10\n2048, 2049, 1\n")}
	got, err := Merge([]Input{in}, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	// HDR rounds 95% of 11 to rank 10, not 11.
	if got.P95NS == nil || *got.P95NS != 2047 || got.P99NS == nil || *got.P99NS != 2049 {
		t.Fatalf("unexpected HDR ranks: %s", asJSON(t, got))
	}
}

func TestMergeRejectsInvalidInputs(t *testing.T) {
	const validCSV = header + "2048, 2049, 11\n"
	valid := Input{JSON: []byte(report), CSV: []byte(validCSV)}
	if _, err := Merge(nil, time.Second); err == nil {
		t.Error("accepted no inputs")
	}
	if _, err := Merge([]Input{valid}, 0); err == nil {
		t.Error("accepted zero elapsed time")
	}
	for name, data := range map[string]string{
		"malformed":      `{`,
		"missing":        strings.Replace(report, `"totalIOErrors":0,`, "", 1),
		"null":           strings.Replace(report, `"totalIOErrors":0`, `"totalIOErrors":null`, 1),
		"negative":       strings.Replace(report, `"totalIDmismatch":0`, `"totalIDmismatch":-1`, 1),
		"truncation":     strings.Replace(report, `"totalTruncatedResponses":0`, `"totalTruncatedResponses":12`, 1),
		"rcode missing":  strings.Replace(report, `{"NOERROR":11}`, `{}`, 1),
		"rcode mismatch": strings.Replace(report, "NOERROR", "NXDOMAIN", 1),
		"unknown rcode":  strings.Replace(report, "NOERROR", "private.example", 1),
		"wrong success":  strings.Replace(report, `"totalSuccessResponses":11`, `"totalSuccessResponses":10`, 1),
	} {
		t.Run(name, func(t *testing.T) {
			_, err := Merge([]Input{{JSON: []byte(data), CSV: valid.CSV}}, time.Second)
			if err == nil || strings.Contains(err.Error(), "private.example") {
				t.Fatalf("expected sanitized error, got %v", err)
			}
		})
	}
	for name, data := range map[string]string{
		"empty":           "",
		"wrong units":     "From (ms), To (ms), Count\n2048, 2049, 11\n",
		"missing samples": header,
		"short row":       header + "1, 11\n",
		"invalid count":   header + "1, 1, private.example\n",
		"negative count":  header + "1, 1, -1\n",
		"duplicate":       header + "1, 1, 1\n1, 1, 10\n",
		"wrong precision": header + "2048, 2051, 11\n",
		"misaligned":      header + "2049, 2050, 11\n",
		"excess":          header + "1, 1, 12\n",
	} {
		t.Run(name, func(t *testing.T) {
			_, err := Merge([]Input{{JSON: valid.JSON, CSV: []byte(data)}}, time.Second)
			if err == nil || strings.Contains(err.Error(), "private.example") {
				t.Fatalf("expected sanitized error, got %v", err)
			}
		})
	}
	if _, err := Merge([]Input{
		{JSON: valid.JSON, CSV: []byte(header + "1, 1, 10\n")},
		{JSON: valid.JSON, CSV: []byte(header + "1, 1, 12\n")},
	}, time.Second); err == nil {
		t.Error("accepted per-process sample errors that cancel out")
	}
}
