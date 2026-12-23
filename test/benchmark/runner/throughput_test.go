package runner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/miekg/dns"

	"github.com/chenwei791129/ShadowDNS/test/benchmark/dataset"
	"github.com/chenwei791129/ShadowDNS/test/benchmark/load"
	"github.com/chenwei791129/ShadowDNS/test/benchmark/observe"
	"github.com/chenwei791129/ShadowDNS/test/benchmark/probe"
	"github.com/chenwei791129/ShadowDNS/test/benchmark/stats"
)

func TestThroughputPrepare(t *testing.T) {
	dir := t.TempDir()
	m, err := dataset.Generate(t.Context(), dir, "tiny", "alias", 42)
	if err != nil {
		t.Fatal(err)
	}
	t.Chdir(t.TempDir())
	if err := os.Symlink(os.Args[0], "client"); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ scenario, distribution, qtype string }{
		{"direct", "uniform", "A"}, {"mixed", "hotspot", "A"}, {"aaaa", "uniform", "AAAA"},
	} {
		r := ThroughputResult{ThroughputOptions: ThroughputOptions{
			DNSPyre: "client", Scenario: tc.scenario, Transport: "tcp", Duration: time.Second, Concurrency: 1,
		}}
		if err := r.normalize(); err != nil {
			t.Fatal(err)
		}
		cfg, err := r.prepare(dir, m)
		if err != nil {
			t.Fatal(err)
		}
		if !filepath.IsAbs(cfg.Binary) || !filepath.IsAbs(cfg.QueryFile) || cfg.QType != tc.qtype || cfg.Transport != "tcp" ||
			r.Distribution != tc.distribution || len(r.QuerySHA256) != 64 || (cfg.Views != nil) != (tc.scenario == "mixed") {
			t.Fatalf("wrong %s workload: %+v %+v", tc.scenario, r, cfg)
		}
	}
	for _, o := range []ThroughputOptions{{Concurrency: 2}, {Concurrency: 3, Rate: 2}} {
		o.Scenario = "mixed"
		r := ThroughputResult{ThroughputOptions: o}
		if _, err := r.prepare(dir, dataset.Manifest{Views: make([]dataset.View, 3)}); err == nil || !strings.Contains(err.Error(), "at least 3") {
			t.Fatalf("accepted insufficient budget: %+v, %v", o, err)
		}
	}
}

func TestTCPPostflightWrongAnswer(t *testing.T) {
	t.Run("wrong A", func(t *testing.T) { testTCPPostflightWrongAnswer(t, false) })
	t.Run("wrong ID", func(t *testing.T) { testTCPPostflightWrongAnswer(t, true) })
}

func testTCPPostflightWrongAnswer(t *testing.T, wrongID bool) {
	const probeA = "192.0.2.1"
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := &dns.Server{Listener: listener, Handler: dns.HandlerFunc(func(w dns.ResponseWriter, req *dns.Msg) {
		resp := new(dns.Msg).SetReply(req)
		resp.Authoritative = true
		ip := "192.0.2.99"
		if wrongID {
			resp.Id++
			ip = probeA
		}
		resp.Answer = []dns.RR{&dns.A{
			Hdr: dns.RR_Header{Name: req.Question[0].Name, Rrtype: dns.TypeA, Class: dns.ClassINET, Ttl: 300},
			A:   net.ParseIP(ip),
		}}
		if err := w.WriteMsg(resp); err != nil {
			t.Error(err)
		}
	})}
	go func() {
		if err := srv.ActivateAndServe(); err != nil {
			t.Error(err)
		}
	}()
	t.Cleanup(func() { _ = srv.Shutdown() })

	r := Result{
		Dataset: dataset.Manifest{Views: []dataset.View{{Name: "fallback", ProbeA: probeA}}},
		Throughput: &ThroughputResult{
			ThroughputOptions: ThroughputOptions{Scenario: "direct", Transport: "tcp"},
			Before:            throughputSnapshot(t, 1),
			After:             throughputSnapshot(t, 3),
			Processes:         load.Result{Inputs: []stats.Input{successInput(2)}, Elapsed: time.Second},
		},
	}
	addr := listener.Addr().String()
	if wrongID {
		err := probe.Check(t.Context(), addr, "tcp", r.Dataset, false)
		if !errors.Is(err, probe.ErrInvalidAnswer) || !errors.Is(err, dns.ErrId) {
			t.Fatalf("expected invalid answer wrapping dns.ErrId, got %v", err)
		}
	}
	if err := r.finish(t.Context(), addr, "", &window{}); err != nil {
		t.Fatal(err)
	}
	got := r.Throughput
	if !slices.Equal(got.InvalidReasons, []string{"postflight_invalid_answer"}) ||
		got.Client.Responses != 2 || got.Server.Latency.Count != 2 || got.ServerCPUCores == nil || r.PostflightCPUCores != nil {
		t.Fatalf("wrong postflight result: %+v", r)
	}
	data, err := json.Marshal(r)
	if err != nil || strings.Contains(string(data), `"postflight":`) || strings.Contains(string(data), "192.0.2.99") {
		t.Fatalf("fabricated snapshot or raw error in JSON: %s (%v)", data, err)
	}
}

func throughputSnapshot(t *testing.T, n int) observe.Snapshot {
	t.Helper()
	metrics := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, err := fmt.Fprintf(w, `process_cpu_seconds_total %[1]d
shadowdns_dns_responses_total{rcode="NOERROR"} %[1]d
shadowdns_dns_view_selected_total{view="fallback",ecs_geo="false"} %[1]d
# TYPE shadowdns_dns_request_duration_seconds histogram
shadowdns_dns_request_duration_seconds_bucket{le="0.001"} %[1]d
shadowdns_dns_request_duration_seconds_bucket{le="+Inf"} %[1]d
shadowdns_dns_request_duration_seconds_sum %[1]d
shadowdns_dns_request_duration_seconds_count %[1]d
`, n)
		if err != nil {
			t.Error(err)
		}
	}))
	defer metrics.Close()
	s, err := observe.Scrape(t.Context(), metrics.URL)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func servfailInput() stats.Input {
	return stats.Input{
		JSON: []byte(`{"totalRequests":1,"totalSuccessResponses":0,"totalNegativeResponses":0,"totalErrorResponses":1,"totalIOErrors":0,"totalIDmismatch":0,"totalTruncatedResponses":0,"responseRcodes":{"SERVFAIL":1}}`),
		CSV:  []byte("From (ns),To (ns),Count\n1,1,1\n"),
	}
}

func TestClientAnswerSurvivesIncompleteMeasurement(t *testing.T) {
	r := Result{
		Dataset: dataset.Manifest{Views: []dataset.View{{ProbeA: "192.0.2.1"}}},
		Throughput: &ThroughputResult{
			ThroughputOptions: ThroughputOptions{Scenario: "direct", Transport: "udp"},
			Processes:         load.Result{Inputs: []stats.Input{servfailInput()}, Elapsed: time.Second},
		},
	}
	ctx, cancel := context.WithTimeout(t.Context(), 0)
	defer cancel()
	err := r.finish(ctx, "127.0.0.1:53", "", &window{})
	if !errors.Is(err, probe.ErrInvalidAnswer) || !strings.Contains(err.Error(), "postflight") || errors.Is(err, ErrWarmupAnswer) {
		t.Errorf("lost SERVFAIL on postflight timeout: %v", err)
	}
	metrics := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprintln(w, `shadowdns_dns_responses_total{rcode="NOERROR"} 1`)
	}))
	defer metrics.Close()
	s, err := observe.Scrape(t.Context(), metrics.URL)
	if err != nil {
		t.Fatal(err)
	}
	r.Throughput.Before, r.Throughput.After = s, s
	err = r.Throughput.check(r.Dataset)
	if !errors.Is(err, probe.ErrInvalidAnswer) || !strings.Contains(err.Error(), "latency histogram") {
		t.Errorf("lost SERVFAIL on missing histogram: %v", err)
	}
}

func TestServerCountersDoNotProveClientAnswer(t *testing.T) {
	tr := ThroughputResult{
		ThroughputOptions: ThroughputOptions{Scenario: "nxdomain"},
		Before:            throughputSnapshot(t, 1),
		After:             throughputSnapshot(t, 2), // One unexpected NOERROR.
		Processes:         load.Result{Inputs: []stats.Input{{}}, Elapsed: time.Second},
	}
	if err := tr.check(dataset.Manifest{}); err == nil || errors.Is(err, probe.ErrInvalidAnswer) || !strings.Contains(err.Error(), "JSON") {
		t.Errorf("expected a broken report, not a confirmed client answer: %v", err)
	}
}

func TestMixedClientAnswerWithBrokenPeer(t *testing.T) {
	s := throughputSnapshot(t, 1)
	broken := servfailInput()
	broken.CSV = []byte("broken")
	for _, tc := range []struct {
		name   string
		inputs []stats.Input
		wrong  bool
	}{
		{"SERVFAIL first", []stats.Input{servfailInput(), broken}, true},
		{"impossible mix second", []stats.Input{broken, successInput(20)}, true},
		{"only IO", []stats.Input{broken, timeoutInput()}, false},
		{"valid worker tails", []stats.Input{successInput(20), broken}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tr := ThroughputResult{
				ThroughputOptions: ThroughputOptions{Scenario: "mixed", Concurrency: 3},
				Before:            s, After: s,
				Processes: load.Result{Inputs: tc.inputs, Elapsed: time.Second},
			}
			err := checkWarmup(tr.ThroughputOptions, tr.Processes)
			if err == nil || errors.Is(err, ErrWarmupAnswer) != tc.wrong {
				t.Errorf("warmup: %v", err)
			}
			err = tr.check(dataset.Manifest{Views: make([]dataset.View, 2)})
			if err == nil || !strings.Contains(err.Error(), "CSV") || errors.Is(err, probe.ErrInvalidAnswer) != tc.wrong || errors.Is(err, ErrWarmupAnswer) {
				t.Errorf("measurement: %v", err)
			}
		})
	}
}

func TestThroughputAnswers(t *testing.T) {
	for _, tc := range []struct {
		scenario, code string
		negative       int64
		issue          string
	}{
		{"direct", "NOERROR", 0, ""}, {"nxdomain", "NXDOMAIN", 5, ""}, {"nodata", "NOERROR", 5, ""},
		{"mixed", "NOERROR", 1, ""}, {"direct", "NXDOMAIN", 5, "unexpected_rcode"},
		{"mixed", "SERVFAIL", 0, "unexpected_rcode"}, {"cname", "NOERROR", 1, "unexpected_negative"},
		{"nodata", "NOERROR", 0, "expected_negative"}, {"nxdomain", "NOERROR", 5, "unexpected_rcode"},
	} {
		r := ThroughputResult{Client: stats.Summary{Responses: 5, Negative: tc.negative, RCodes: map[string]int64{tc.code: 5}}}
		r.Scenario = tc.scenario
		r.checkAnswers()
		if tc.issue == "" && len(r.InvalidReasons) != 0 || tc.issue != "" && !slices.Contains(r.InvalidReasons, tc.issue) {
			t.Errorf("%+v: got %v", tc, r.InvalidReasons)
		}
	}
}

func TestDeliveryUsesReceivedNotAttempts(t *testing.T) {
	m := dataset.Manifest{Views: []dataset.View{{Name: "fallback"}}}
	for _, tc := range []struct {
		rate     int
		received *int64
		want     string
	}{
		{0, new(int64(8)), "unlimited"}, {5, new(int64(8)), "below_target"},
		{4, new(int64(8)), "target_reached"}, {4, nil, "unverified"}, {4, new(int64(9)), "unverified"},
	} {
		r := ThroughputResult{
			ThroughputOptions: ThroughputOptions{Scenario: "direct", Rate: tc.rate},
			Processes:         load.Result{Elapsed: 2 * time.Second},
			Client:            stats.Summary{Requests: 10, IOErrors: 2, Responses: 8, AttemptedQPS: 5, RCodes: map[string]int64{"NOERROR": 8}},
			Server: observe.Interval{Requests: tc.received, RCodes: map[string]int64{"NOERROR": 8},
				ViewSelected: map[string]int64{"fallback": 8}, Latency: observe.Latency{Count: 8}},
		}
		if err := r.validate(m); err != nil || r.Delivery != tc.want || (tc.received == nil) != (r.ServerReceivedQPS == nil) {
			t.Fatalf("delivery %s, want %s (%v)", r.Delivery, tc.want, err)
		}
		if tc.received != nil && *tc.received == 8 && (len(r.InvalidReasons) != 0 || *r.ServerReceivedQPS != 4) {
			t.Fatalf("I/O errors are not wrong answers: %+v", r)
		}
	}
}

func successInput(n int) stats.Input {
	return stats.Input{
		JSON: fmt.Appendf(nil, `{"totalRequests":%[1]d,"totalSuccessResponses":%[1]d,"totalNegativeResponses":0,"totalErrorResponses":0,"totalIOErrors":0,"totalIDmismatch":0,"totalTruncatedResponses":0,"responseRcodes":{"NOERROR":%[1]d}}`, n),
		CSV:  fmt.Appendf(nil, "From (ns),To (ns),Count\n1,1,%d\n", n),
	}
}

func timeoutInput() stats.Input {
	return stats.Input{
		JSON: []byte(`{"totalRequests":1,"totalSuccessResponses":0,"totalNegativeResponses":0,"totalErrorResponses":0,"totalIOErrors":1,"totalIDmismatch":0,"totalTruncatedResponses":0,"responseRcodes":{}}`),
		CSV:  []byte("From (ns),To (ns),Count\n"),
	}
}

func TestMixedBounds(t *testing.T) {
	for _, tc := range []struct {
		name                    string
		workers, requests, lost int64
		nx, nodata              int64
		issue                   string
	}{
		{"complete", 1, 20, 0, 2, 1, ""},
		{"all positive", 1, 20, 0, 0, 0, "too_few_nxdomain"},
		{"swapped", 1, 20, 0, 1, 2, "too_many_nodata"},
		{"extra NXDOMAIN", 1, 20, 0, 3, 0, "too_many_nxdomain"},
		{"missing NODATA", 1, 20, 0, 2, 0, "too_few_nodata"},
		{"short positive", 1, 17, 0, 0, 0, ""},
		{"short negative", 1, 3, 0, 2, 1, ""},
		{"short excess", 1, 5, 0, 5, 0, "too_many_nxdomain"},
		{"one missing slot", 1, 19, 0, 0, 1, "too_few_nxdomain"},
		{"tail after blocks", 1, 42, 0, 6, 2, ""},
		{"two tails", 2, 20, 0, 0, 0, ""},
		{"two tails high", 2, 40, 0, 6, 3, ""},
		{"two tails excess", 2, 40, 0, 7, 3, "too_many_nxdomain"},
		{"two tails too low", 2, 40, 0, 1, 2, "too_few_nxdomain"},
		{"lost NXDOMAIN", 1, 20, 1, 1, 1, ""},
		{"lost NODATA", 1, 20, 1, 2, 0, ""},
		{"lost all negatives", 1, 20, 3, 0, 0, ""},
		{"loss cannot explain both", 1, 20, 1, 1, 0, "too_few_negative"},
		{"loss cannot explain excess", 1, 20, 2, 2, 2, "too_many_nodata"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := stats.Summary{Requests: tc.requests, Responses: tc.requests - tc.lost, IOErrors: tc.lost,
				Negative: tc.nx + tc.nodata, RCodes: map[string]int64{"NXDOMAIN": tc.nx}}
			var r ThroughputResult
			r.checkMixed(c, tc.workers, "a")
			if tc.issue == "" {
				if len(r.InvalidReasons) != 0 {
					t.Fatalf("unexpected invalid reasons: %v", r.InvalidReasons)
				}
			} else if want := "mixed_" + tc.issue + ":a"; !slices.Contains(r.InvalidReasons, want) {
				t.Fatalf("missing %q in %v", want, r.InvalidReasons)
			}
		})
	}
}

func TestMixedServerCountersOnly(t *testing.T) {
	block := stats.Input{
		JSON: []byte(`{"totalRequests":20,"totalSuccessResponses":17,"totalNegativeResponses":3,"totalErrorResponses":0,"totalIOErrors":0,"totalIDmismatch":0,"totalTruncatedResponses":0,"responseRcodes":{"NOERROR":18,"NXDOMAIN":2}}`),
		CSV:  []byte("From (ns),To (ns),Count\n1,1,20\n"),
	}
	for _, views := range [][]dataset.View{{{Name: "a"}}, {{Name: "a"}, {Name: "b"}}} {
		m := dataset.Manifest{Views: views}
		r := ThroughputResult{
			ThroughputOptions: ThroughputOptions{Scenario: "mixed", Concurrency: len(views)},
			Processes:         load.Result{Elapsed: time.Second},
			Server:            observe.Interval{ViewSelectedECS: make(map[string]int64)},
		}
		for _, view := range views {
			r.Processes.Inputs = append(r.Processes.Inputs, block)
			r.Server.ViewSelectedECS[view.Name] = 20
		}
		var err error
		r.Client, err = stats.Merge(r.Processes.Inputs, r.Processes.Elapsed)
		if err != nil {
			t.Fatal(err)
		}
		n, nx := r.Client.Responses, r.Client.RCodes["NXDOMAIN"]
		r.Server.Latency.Count, r.Server.ECSIPv4Valid = uint64(n), &n
		for _, delta := range []int64{-1, 1} {
			r.Server.RCodes = map[string]int64{"NXDOMAIN": nx + delta, "NOERROR": n - nx - delta}
			if err := r.validate(m); err != nil || !slices.Equal(r.InvalidReasons, []string{"rcode_count_mismatch", "mixed_server_nxdomain_mismatch"}) {
				t.Fatalf("views=%d delta=%d: %v (%v)", len(views), delta, r.InvalidReasons, err)
			}
		}
	}
}

func TestRCodeEvidence(t *testing.T) {
	m := dataset.Manifest{Views: []dataset.View{{Name: "a"}}}
	r := ThroughputResult{
		ThroughputOptions: ThroughputOptions{Scenario: "direct"},
		Client:            stats.Summary{Requests: 1, Responses: 1, RCodes: map[string]int64{"NOERROR": 1}},
		Server: observe.Interval{RCodes: map[string]int64{"SERVFAIL": 1}, Latency: observe.Latency{Count: 1},
			ViewSelected: map[string]int64{"a": 1}},
	}
	for _, reason := range []string{"unexpected_server_rcode", "unexpected_rcode"} {
		if err := r.validate(m); err != nil || !slices.Equal(r.InvalidReasons, []string{"rcode_count_mismatch", reason}) {
			t.Fatalf("client=%v server=%v: %v (%v)", r.Client.RCodes, r.Server.RCodes, r.InvalidReasons, err)
		}
		r.Client.RCodes, r.Server.RCodes = r.Server.RCodes, r.Client.RCodes
	}
}

func TestMixedServerNXDOMAIN(t *testing.T) {
	m := dataset.Manifest{Profile: "tiny", Views: []dataset.View{{Name: "a"}}}
	for _, tc := range []struct {
		name                       string
		workers, attempts          int
		hits, nx, nodata, serverNX int64
		status                     string
	}{
		{"extra NXDOMAIN hidden by timeout", 1, 1000, 1000, 100, 50, 101, "INVALID"},
		{"missing NXDOMAIN hidden by timeout", 1, 1000, 1000, 99, 50, 99, "INVALID"},
		{"lost NXDOMAIN reply", 1, 1000, 1000, 99, 50, 100, "PASS"},
		{"lost NOERROR reply", 1, 1000, 1000, 100, 50, 100, "PASS"},
		{"undelivered NXDOMAIN query", 1, 1000, 999, 99, 50, 99, "PASS"},
		{"undelivered NOERROR query", 1, 1000, 999, 100, 50, 100, "PASS"},
		{"two worker tails", 2, 1000, 1000, 100, 50, 101, "PASS"},
		{"lost NODATA with positive tail", 1, 1001, 1001, 100, 49, 101, "INVALID"},
		{"lost positive with NODATA tail", 1, 2401, 2401, 240, 121, 241, "INVALID"},
		{"lost NXDOMAIN tail", 1, 1001, 1001, 100, 50, 101, "PASS"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			replies := int64(tc.attempts - 1)
			negative := tc.nx + tc.nodata
			in := stats.Input{
				JSON: fmt.Appendf(nil, `{"totalRequests":%d,"totalSuccessResponses":%d,"totalNegativeResponses":%d,"totalErrorResponses":0,"totalIOErrors":1,"totalIDmismatch":0,"totalTruncatedResponses":0,"responseRcodes":{"NOERROR":%d,"NXDOMAIN":%d}}`,
					tc.attempts, replies-negative, negative, replies-tc.nx, tc.nx),
				CSV: fmt.Appendf(nil, "From (ns),To (ns),Count\n1,1,%d\n", replies),
			}
			r, err := searchCapacity(t.Context(), tc.attempts, tc.attempts, func(rate int) (Result, error) {
				tr := &ThroughputResult{
					ThroughputOptions: ThroughputOptions{Scenario: "mixed", Rate: rate, Concurrency: tc.workers},
					Processes:         load.Result{Inputs: []stats.Input{in}, Elapsed: time.Second},
					Server: observe.Interval{Requests: &tc.hits, Latency: observe.Latency{Count: uint64(tc.hits)},
						ECSIPv4Valid: &tc.hits, ViewSelectedECS: map[string]int64{"a": tc.hits},
						RCodes: map[string]int64{"NOERROR": tc.hits - tc.serverNX, "NXDOMAIN": tc.serverNX}},
				}
				var err error
				tr.Client, err = stats.Merge(tr.Processes.Inputs, tr.Processes.Elapsed)
				if err != nil {
					t.Fatal(err)
				}
				return Result{Dataset: m, Throughput: tr}, tr.validate(m)
			})
			if err != nil || r.Status != tc.status || r.Steps[0].Status != tc.status {
				t.Fatalf("want %s, got %+v (%v)", tc.status, r, err)
			}
		})
	}
}

type mixedCounts struct{ nx, nodata, positive int64 }

const mixedTestLimit = 24

func TestMixedBoundsAgainstEnumeration(t *testing.T) {
	// Each worker can finish any number of blocks, then any subset of the next.
	var prefixes []mixedCounts
	for b := int64(0); b*20 <= mixedTestLimit; b++ {
		for nx := range int64(3) {
			for d := range int64(2) {
				for p := range int64(18) {
					prefixes = append(prefixes, mixedCounts{2*b + nx, b + d, 17*b + p})
				}
			}
		}
	}

	possible := map[mixedCounts]bool{{}: true}
	for workers := int64(1); workers <= 3; workers++ {
		next := make(map[mixedCounts]bool)
		var bySize [mixedTestLimit + 1][]mixedCounts
		for prev := range possible {
			for _, add := range prefixes {
				c := mixedCounts{prev.nx + add.nx, prev.nodata + add.nodata, prev.positive + add.positive}
				if n := c.nx + c.nodata + c.positive; n <= mixedTestLimit && !next[c] {
					next[c] = true
					bySize[n] = append(bySize[n], c)
				}
			}
		}
		possible = next
		for n := int64(1); n <= mixedTestLimit; n++ {
			for nx := range n + 1 {
				for d := range n - nx + 1 {
					for p := range n - nx - d + 1 {
						checkMixedDeliveries(t, workers, n, mixedCounts{nx, d, p}, bySize[n])
					}
				}
			}
		}
	}
}

func checkMixedDeliveries(t *testing.T, workers, n int64, replies mixedCounts, attempts []mixedCounts) {
	// Enumerate every server split that retains all client replies. Both
	// positive and NODATA replies count as NOERROR at the server.
	var want [mixedTestLimit + 1][mixedTestLimit + 1]bool
	for _, sent := range attempts {
		if sent.nodata < replies.nodata || sent.positive < replies.positive {
			continue
		}
		for nx := replies.nx; nx <= sent.nx; nx++ {
			for other := replies.nodata + replies.positive; other <= sent.nodata+sent.positive; other++ {
				want[nx+other][nx] = true
			}
		}
	}
	negative := replies.nx + replies.nodata
	client := stats.Summary{Requests: n, Responses: negative + replies.positive, Negative: negative,
		RCodes: map[string]int64{"NXDOMAIN": replies.nx}}
	var r ThroughputResult
	r.Server.ViewSelectedECS = make(map[string]int64)
	for hits := client.Responses; hits <= n; hits++ {
		r.Server.ViewSelectedECS["a"] = hits
		r.InvalidReasons = r.InvalidReasons[:0]
		lo, hi := r.checkMixed(client, workers, "a")
		for nx := int64(0); nx <= hits; nx++ {
			got := len(r.InvalidReasons) == 0 && lo <= nx && nx <= hi
			if got != want[hits][nx] {
				t.Fatalf("workers=%d attempts=%d client=%+v hits=%d serverNX=%d: got [%d,%d] %v, want feasible=%t",
					workers, n, replies, hits, nx, lo, hi, r.InvalidReasons, want[hits][nx])
			}
		}
	}
}

func TestMixedUnreliableHits(t *testing.T) {
	// The missing NXDOMAIN could be an undelivered query or a lost reply.
	client := stats.Summary{Requests: 20, Responses: 19, Negative: 2, RCodes: map[string]int64{"NXDOMAIN": 1}}
	for _, hits := range []int64{18, 21} {
		var r ThroughputResult
		r.Server.ViewSelectedECS = map[string]int64{"a": hits}
		if lo, hi := r.checkMixed(client, 1, "a"); lo != 1 || hi != 2 {
			t.Fatalf("hits=%d: server NXDOMAIN bounds [%d,%d], want [1,2]", hits, lo, hi)
		}
	}
}

func TestMixedInfeasibleView(t *testing.T) {
	// Three NODATA from two workers require a complete block, hence at least
	// two NXDOMAIN. The separate category bounds all allow (0, 3, 19).
	clients := []stats.Summary{
		{Requests: 22, Responses: 22, Negative: 3},
		{Requests: 3, Responses: 1, IOErrors: 2},
	}
	var r ThroughputResult
	r.Concurrency = 4
	r.Server.RCodes = map[string]int64{"NXDOMAIN": 2, "NOERROR": 23}
	for _, hits := range []int64{22, 23} {
		r.InvalidReasons = nil
		r.Server.ViewSelectedECS = map[string]int64{"a": hits, "b": 25 - hits}
		r.checkMixedViews([]dataset.View{{Name: "a"}, {Name: "b"}}, clients)
		if !slices.Contains(r.InvalidReasons, "mixed_client_distribution_mismatch:a") {
			t.Fatalf("hits=%d: another view hid an impossible client mix: %v", hits, r.InvalidReasons)
		}
	}
}

func TestMixedWorkerAllocation(t *testing.T) {
	m := dataset.Manifest{Views: []dataset.View{{Name: "a"}, {Name: "b"}}}
	r := ThroughputResult{
		ThroughputOptions: ThroughputOptions{Scenario: "mixed", Concurrency: 3},
		Processes:         load.Result{Inputs: []stats.Input{successInput(20), successInput(20)}, Elapsed: time.Second},
		Server: observe.Interval{RCodes: map[string]int64{"NOERROR": 40}, Latency: observe.Latency{Count: 40},
			ECSIPv4Valid: new(int64(40)), ViewSelectedECS: map[string]int64{"a": 20, "b": 20}},
	}
	var err error
	r.Client, err = stats.Merge(r.Processes.Inputs, r.Processes.Elapsed)
	if err != nil {
		t.Fatal(err)
	}
	// Only b has a single worker, so its 20 attempts must form a complete block.
	if err := r.validate(m); err != nil || !slices.Equal(r.InvalidReasons, []string{
		"mixed_too_few_nxdomain:b", "mixed_too_few_nodata:b", "mixed_too_few_negative:b",
	}) {
		t.Fatalf("wrong per-view accounting: %v (%v)", r.InvalidReasons, err)
	}
}

func TestMixedViewAccounting(t *testing.T) {
	m := dataset.Manifest{Views: []dataset.View{{Name: "a"}, {Name: "b"}}}
	r := ThroughputResult{ThroughputOptions: ThroughputOptions{Scenario: "mixed", Concurrency: 2, Rate: 5},
		Processes: load.Result{Inputs: []stats.Input{successInput(2), successInput(3)}, Elapsed: time.Second},
		Server: observe.Interval{Requests: new(int64(5)), RCodes: map[string]int64{"NOERROR": 5}, Latency: observe.Latency{Count: 5},
			ECSIPv4Valid: new(int64(5)), ViewSelectedECS: map[string]int64{"a": 2, "b": 3}},
	}
	var err error
	r.Client, err = stats.Merge(r.Processes.Inputs, r.Processes.Elapsed)
	if err != nil {
		t.Fatal(err)
	}
	if err := r.validate(m); err != nil || len(r.InvalidReasons) != 0 || r.Delivery != "target_reached" {
		t.Fatalf("unexpected invalid result: %v %v", r.InvalidReasons, err)
	}
	data, err := json.Marshal(r)
	if err != nil || strings.Contains(string(data), "Inputs") || strings.Contains(string(data), "totalRequests") {
		t.Fatalf("raw client data in result: %s %v", data, err)
	}
	r.Server.ViewSelectedECS = map[string]int64{"a": 3, "b": 2}
	want := []string{"view_count_mismatch:a", "view_count_mismatch:b"}
	if err := r.validate(m); err != nil || !slices.Equal(r.InvalidReasons, want) || r.Delivery != "unverified" {
		t.Fatalf("misrouted ECS traffic: %v %v", r.InvalidReasons, err)
	}
}

// All server responses reached the clients; only the distribution of ECS hits varies.
func mixedMeasurement(t *testing.T, rate int, elapsed time.Duration, inputs []stats.Input, hits map[string]int64) Result {
	t.Helper()
	m := dataset.Manifest{Views: []dataset.View{{Name: "a"}, {Name: "b"}, {Name: "c"}}}
	client, err := stats.Merge(inputs, elapsed)
	if err != nil {
		t.Fatal(err)
	}
	n := client.Responses
	tr := &ThroughputResult{
		ThroughputOptions: ThroughputOptions{Scenario: "mixed", Rate: rate, Concurrency: 3},
		Processes:         load.Result{Inputs: inputs, Elapsed: elapsed},
		Client:            client,
		Server: observe.Interval{Requests: &n, RCodes: client.RCodes, Latency: observe.Latency{Count: uint64(n)},
			ECSIPv4Valid: &n, ViewSelectedECS: hits},
	}
	if err := tr.validate(m); err != nil {
		t.Fatal(err)
	}
	return Result{Dataset: m, Throughput: tr}
}

func TestMixedMissingViewEvidence(t *testing.T) {
	inputs := []stats.Input{successInput(1), timeoutInput(), successInput(1)}
	r := mixedMeasurement(t, 3, time.Second, inputs, map[string]int64{"a": 1, "c": 1}).Throughput
	if !slices.Equal(r.InvalidReasons, []string{"no_matching_responses:b"}) || r.Delivery != "unverified" {
		t.Fatalf("unverified view passed throughput: %v, %s", r.InvalidReasons, r.Delivery)
	}
}

func TestActiveResources(t *testing.T) {
	at := func(n int64) time.Time { return time.Unix(n, 0) }
	active := window{at(4), at(6)}
	peak := active.peak([]reading{
		{window{at(3), at(4)}, 99, nil},
		{window{at(4), at(5)}, 8, nil},
		{window{at(5), at(5)}, 7, nil},
		{window{at(5), at(6)}, 99, nil},
	})
	if peak == nil || *peak != 8 || active.peak(nil) != nil {
		t.Fatalf("incorrect load-only RSS: %v", peak)
	}
	r := Result{Throughput: &ThroughputResult{
		Before: observe.Snapshot{At: at(4), CPUSeconds: new(5.0)}, After: observe.Snapshot{At: at(6), CPUSeconds: new(8.0)},
	}, Postflight: observe.Snapshot{At: at(7), CPUSeconds: new(8.5)}}
	r.calculateCPU()
	if *r.Throughput.ServerCPUCores != 1.5 || *r.PostflightCPUCores != 0.5 {
		t.Fatal("mixed load and probe CPU")
	}
}
