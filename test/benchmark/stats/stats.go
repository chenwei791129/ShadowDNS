// Package stats combines dnspyre v3.12.0 client reports over one measurement window.
package stats

import (
	"bytes"
	"encoding/csv"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"math/bits"
	"slices"
	"strconv"
	"time"

	"github.com/miekg/dns"
)

// Input pairs the JSON report and nanosecond histogram of one process.
type Input struct {
	JSON, CSV []byte `json:"-"`
}

// Summary counts recorded attempts, not packets sent. Responses include negative
// answers and DNS errors, but exclude I/O errors and reported ID mismatches.
type Summary struct {
	Requests     int64            `json:"requests"`
	Responses    int64            `json:"responses"`
	IOErrors     int64            `json:"io_errors"`
	IDMismatch   int64            `json:"id_mismatch"`
	Truncated    int64            `json:"truncated"`
	Negative     int64            `json:"negative"`
	RCodes       map[string]int64 `json:"rcodes"`
	AttemptedQPS float64          `json:"attempted_qps"`
	CompletedQPS float64          `json:"completed_qps"`
	P50NS        *int64           `json:"p50_ns"`
	P95NS        *int64           `json:"p95_ns"`
	P99NS        *int64           `json:"p99_ns"`
}

// Merge uses the common elapsed time, not the rounded per-process JSON durations.
func Merge(inputs []Input, elapsed time.Duration) (Summary, error) {
	if len(inputs) == 0 || elapsed <= 0 {
		return Summary{}, errors.New("expected client reports and a positive elapsed time")
	}
	total := Summary{RCodes: make(map[string]int64)}
	buckets := make(map[int64]int64)
	for i, in := range inputs {
		s, err := parseReport(in.JSON)
		if err != nil {
			return Summary{}, fmt.Errorf("client %d: %w", i, err)
		}
		if s.Requests > math.MaxInt64-total.Requests {
			return Summary{}, errors.New("client request count overflow")
		}
		if err := addHistogram(buckets, in.CSV, s.Responses); err != nil {
			return Summary{}, fmt.Errorf("client %d: %w", i, err)
		}
		total.Requests += s.Requests
		total.Responses += s.Responses
		total.IOErrors += s.IOErrors
		total.IDMismatch += s.IDMismatch
		total.Truncated += s.Truncated
		total.Negative += s.Negative
		for code, n := range s.RCodes {
			total.RCodes[code] += n
		}
	}
	total.AttemptedQPS = float64(total.Requests) / elapsed.Seconds()
	total.CompletedQPS = float64(total.Responses) / elapsed.Seconds()
	bounds := slices.Sorted(maps.Keys(buckets))
	percentile := func(p int64) *int64 {
		// HDR rounds the rank to the nearest sample and reports its inclusive upper bound.
		n := total.Responses
		rank := max(1, n/100*p+(n%100*p+50)/100)
		for _, to := range bounds {
			rank -= buckets[to]
			if rank <= 0 {
				return new(to)
			}
		}
		return nil // No response latency for a run with only client errors.
	}
	total.P50NS, total.P95NS, total.P99NS = percentile(50), percentile(95), percentile(99)
	return total, nil
}

func parseReport(data []byte) (Summary, error) {
	var r struct {
		Requests   *int64           `json:"totalRequests"`
		Success    *int64           `json:"totalSuccessResponses"`
		Negative   *int64           `json:"totalNegativeResponses"`
		Errors     *int64           `json:"totalErrorResponses"`
		IOErrors   *int64           `json:"totalIOErrors"`
		IDMismatch *int64           `json:"totalIDmismatch"`
		Truncated  *int64           `json:"totalTruncatedResponses"`
		RCodes     map[string]int64 `json:"responseRcodes"`
	}
	if err := json.Unmarshal(data, &r); err != nil {
		return Summary{}, errors.New("invalid dnspyre JSON")
	}
	for _, count := range []*int64{r.Requests, r.Success, r.Negative, r.Errors, r.IOErrors, r.IDMismatch, r.Truncated} {
		if count == nil || *count < 0 {
			return Summary{}, errors.New("missing or invalid dnspyre counter")
		}
	}
	// Truncation is counted before checking the ID, not as a separate outcome.
	received := *r.Requests - *r.IOErrors
	if *r.Requests == 0 || *r.Truncated > received || *r.IDMismatch > received {
		return Summary{}, errors.New("inconsistent dnspyre request counts")
	}
	responses := received - *r.IDMismatch
	remaining := responses
	for code, n := range r.RCodes {
		if _, ok := dns.StringToRcode[code]; !ok || n <= 0 || n > remaining {
			return Summary{}, errors.New("invalid dnspyre RCODE count")
		}
		remaining -= n
	}
	// NODATA is both a negative response and NOERROR.
	noerror, nx := r.RCodes["NOERROR"], r.RCodes["NXDOMAIN"]
	nodata := noerror - *r.Success
	if remaining != 0 || nodata < 0 || nodata != *r.Negative-nx || responses-noerror-nx != *r.Errors {
		return Summary{}, errors.New("dnspyre RCODE and response counts disagree")
	}
	return Summary{
		Requests: *r.Requests, Responses: responses, IOErrors: *r.IOErrors,
		IDMismatch: *r.IDMismatch, Truncated: *r.Truncated, Negative: *r.Negative, RCodes: r.RCodes,
	}, nil
}

func addHistogram(buckets map[int64]int64, data []byte, remaining int64) error {
	r := csv.NewReader(bytes.NewReader(data))
	r.TrimLeadingSpace = true
	r.ReuseRecord = true
	header, err := r.Read()
	if err != nil || !slices.Equal(header, []string{"From (ns)", "To (ns)", "Count"}) {
		return errors.New("invalid dnspyre CSV header")
	}
	prev := int64(-1)
	for {
		row, err := r.Read()
		if err == io.EOF {
			break
		}
		if err != nil {
			return errors.New("malformed dnspyre CSV row")
		}
		from, e1 := strconv.ParseInt(row[0], 10, 64)
		to, e2 := strconv.ParseInt(row[1], 10, 64)
		count, e3 := strconv.ParseInt(row[2], 10, 64)
		if e1 != nil || e2 != nil || e3 != nil || count < 0 || count > remaining {
			return errors.New("invalid dnspyre CSV value or excess samples")
		}
		// HDR (1ns, 10s, 3 digits): 2048 unit buckets, then width doubles
		// at each power of two. The allocation covers values below 2^34 ns.
		width := int64(1) << max(0, bits.Len64(uint64(from))-11)
		if from <= prev || from >= 1<<34 || from%width != 0 || to != from+width-1 {
			return errors.New("incompatible dnspyre histogram bounds")
		}
		prev = to
		if count != 0 {
			buckets[to] += count
			remaining -= count
		}
	}
	if remaining != 0 {
		return errors.New("dnspyre histogram missing response samples")
	}
	return nil
}
