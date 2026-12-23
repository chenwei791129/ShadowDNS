package runner

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/miekg/dns"

	"github.com/chenwei791129/ShadowDNS/test/benchmark/dataset"
	"github.com/chenwei791129/ShadowDNS/test/benchmark/load"
	"github.com/chenwei791129/ShadowDNS/test/benchmark/observe"
	"github.com/chenwei791129/ShadowDNS/test/benchmark/stats"
)

func TestReloadResourcesAndClient(t *testing.T) {
	start := time.Unix(10, 0)
	r := ReloadResult{event: window{start, start.Add(time.Second)}, After: &ReloadSample{Requests: 4, Responses: 4}}
	during := start.Add(time.Millisecond)
	r.finishRSS([]reading{
		{rssRead: window{start.Add(-1), during}, bytes: 30},
		{rssRead: window{during, r.event.end}, bytes: 40},
		{rssRead: window{end: during}, bytes: 50},
	})
	if r.PeakRSS != nil {
		t.Fatal("reported RSS without a sample in the reload interval")
	}
	r.finishRSS([]reading{
		{rssRead: window{start, during}, bytes: 5},
		{rssRead: window{during, r.event.end.Add(-1)}, bytes: 8},
	})
	r.checkClient(stats.Summary{Responses: 4, IOErrors: 1})
	if r.PeakRSS == nil || *r.PeakRSS != 8 || r.Continuous != nil || !slices.Contains(r.InvalidReasons, "reload_client_io_errors") {
		t.Fatalf("invalid resource or continuity report: %+v", r)
	}
}

func TestReloadActiveWindow(t *testing.T) {
	scrapes := make(chan time.Time, 2)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		scrapes <- time.Now()
		_, _ = fmt.Fprintf(w, "# TYPE shadowdns_build_info gauge\nshadowdns_build_info{version=\"v1.2.%[1]d\",goversion=\"go1.27.%[1]d\"} 1\n", len(scrapes))
	}))
	defer srv.Close()
	r := Result{Throughput: &ThroughputResult{}, Reload: &ReloadResult{}}
	var active window
	// An empty config returns from load.Run before starting any clients.
	if err := r.measureLoad(t.Context(), load.Config{}, os.Getpid(), srv.URL, &active); err == nil || len(scrapes) != 2 {
		t.Fatalf("expected load validation failure after both baselines, got %v", err)
	}
	versions := r.ServerVersions()
	if versions.Server.Or(new("dev")) != nil || versions.Go.Or(new("go1.26")) != nil {
		t.Errorf("lost conflict between throughput and reload baselines: %v", versions)
	}
	<-scrapes // throughput baseline
	baseline := <-scrapes
	if active.start.Before(baseline) || active.end.Before(active.start) || active != r.Reload.active {
		t.Fatalf("load RSS window includes reload setup or teardown: %+v, baseline %v", active, baseline)
	}
}

func TestReloadPrepare(t *testing.T) {
	for _, tc := range []struct{ percent, files int }{{0, 0}, {1, 1}, {100, 10}} {
		t.Run(fmt.Sprint(tc.percent), func(t *testing.T) {
			dir := t.TempDir()
			m, err := dataset.Generate(t.Context(), dir, "tiny", "alias", 42)
			if err != nil {
				t.Fatal(err)
			}
			r := ReloadResult{Percent: tc.percent}
			if err := r.Prepare(t.Context(), dir, m); err != nil {
				t.Fatal(err)
			}
			if r.ZoneFiles != 10 || r.Changed != tc.files || r.ActualPercent != float64(tc.files*10) {
				t.Fatalf("wrong change fraction: %+v", r)
			}
			for z := range m.Zones {
				name := fmt.Sprintf("view0-z%04d.example.test", z)
				data, err := os.ReadFile(filepath.Join(dir, "zones", name))
				marker := fmt.Sprintf("reload-%04d IN TXT %q\n", z, name)
				if err != nil || !strings.Contains(string(data), "@ IN TXT") || strings.Contains(string(data), marker) != (z < tc.files) {
					t.Fatalf("incorrect marker in zone %d", z)
				}
			}
		})
	}
	r := ReloadResult{Percent: 50}
	if err := r.Prepare(t.Context(), t.TempDir(), dataset.Manifest{Zones: 10, Views: []dataset.View{{}}}); err == nil {
		t.Fatal("accepted unsupported percentage")
	}
}

func TestReloadVerify(t *testing.T) {
	m := dataset.Manifest{Zones: 2, Views: []dataset.View{{Name: "view0", ECS: "192.0.2.0/28"}, {Name: "view1", ECS: "192.0.2.16/28"}}}
	for _, tc := range []struct {
		name              string
		changed, verified int
		ecs, wrong        bool
	}{
		{"unchanged", 0, 4, true, false}, {"fallback first", 1, 2, false, false},
		{"all", 4, 4, true, false}, {"inherited root", 4, 2, true, true}, {"unexpected marker", 0, 0, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			conn, err := net.ListenPacket("udp4", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			srv := &dns.Server{PacketConn: conn, Handler: dns.HandlerFunc(func(w dns.ResponseWriter, q *dns.Msg) {
				answer := new(dns.Msg).SetReply(q)
				answer.Authoritative = true
				name := q.Question[0].Name
				view := "view1"
				if opt := q.IsEdns0(); opt != nil {
					subnet := opt.Option[0].(*dns.EDNS0_SUBNET)
					subnet.SourceScope = subnet.SourceNetmask
					answer.Extra = []dns.RR{opt}
					if subnet.Address.Equal(net.IPv4(192, 0, 2, 0)) {
						view = "view0"
					}
				} else if tc.ecs {
					t.Error("missing ECS")
				}
				zone := "z0000.example.test"
				if name == "reload-0001.z0001.example.test." {
					if !tc.wrong {
						zone = "z0001.example.test"
					}
				} else if name != "reload-0000.z0000.example.test." {
					t.Error("unexpected marker owner")
				}
				if tc.wrong || tc.changed == 4 || tc.changed == 1 && strings.HasPrefix(name, "reload-0000.") {
					answer.Answer = []dns.RR{&dns.TXT{Hdr: dns.RR_Header{Name: name, Rrtype: dns.TypeTXT, Class: dns.ClassINET, Ttl: 300}, Txt: []string{view + "-" + zone}}}
				} else {
					answer.Rcode = dns.RcodeNameError
					soa, err := dns.NewRR(fmt.Sprintf("%s. 60 IN SOA ns.%s. hostmaster.%s. 1 3600 600 86400 60", zone, zone, zone))
					if err != nil {
						t.Error(err)
						return
					}
					answer.Ns = []dns.RR{soa}
				}
				if err := w.WriteMsg(answer); err != nil {
					t.Error(err)
				}
			})}
			go func() { _ = srv.ActivateAndServe() }()
			t.Cleanup(func() { _ = srv.Shutdown() })
			r := ReloadResult{ZoneFiles: 4, Changed: tc.changed, ecs: tc.ecs, InvalidReasons: []string{"prior"}}
			if err := r.Verify(t.Context(), conn.LocalAddr().String(), m); err != nil {
				t.Fatal(err)
			}
			wantReasons := []string{"prior"}
			if tc.wrong {
				wantReasons = append(wantReasons, "reload_data_mismatch")
			}
			if r.Verified != tc.verified || r.VerifiedChanged != min(tc.changed, tc.verified) || !slices.Equal(r.InvalidReasons, wantReasons) {
				t.Fatalf("wrong verification report: %+v", r)
			}
		})
	}
}

// The first three scrapes provide a starting point and two active windows.
// Number subsequent scrapes from one, after receiving the test process's SIGHUP.
func monitorReload(t *testing.T, successPoll, trafficPoll int) ReloadResult {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	hup := make(chan os.Signal, 1)
	signal.Notify(hup, syscall.SIGHUP)
	defer signal.Stop(hup)
	var mu sync.Mutex
	var n, traffic, successes int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		n++
		poll := n - 3
		if poll == 1 {
			select {
			case <-hup:
			case <-ctx.Done():
				t.Error("missing SIGHUP after active baseline")
				return
			}
		}
		if poll == 1 {
			_, _ = fmt.Fprint(w, "# TYPE shadowdns_build_info gauge\nshadowdns_build_info{version=\"dev\",goversion=\"go1.27.4\"} 1\n")
		}
		if poll == successPoll {
			successes++
		}
		// Traffic in the first post-signal scrape could predate SIGHUP.
		if poll <= 1 || (trafficPoll > 0 && poll >= trafficPoll) {
			traffic++
		}
		_, _ = fmt.Fprintf(w, `shadowdns_reload_total{result="success"} %[1]d
shadowdns_reload_total{result="failure"} 2
shadowdns_dns_requests_total %[2]d
shadowdns_dns_responses_total{rcode="NOERROR"} %[2]d
# TYPE shadowdns_dns_request_duration_seconds histogram
shadowdns_dns_request_duration_seconds_bucket{le="0.0001"} 0
shadowdns_dns_request_duration_seconds_bucket{le="0.001"} %[2]d
shadowdns_dns_request_duration_seconds_bucket{le="+Inf"} %[2]d
shadowdns_dns_request_duration_seconds_sum %[3]f
shadowdns_dns_request_duration_seconds_count %[2]d
`, successes+7, traffic, float64(traffic)*0.0005)
	}))
	defer srv.Close()
	before, err := observe.Scrape(ctx, srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	var r ReloadResult
	r.monitor(ctx, os.Getpid(), srv.URL, before)
	r.checkClient(stats.Summary{Responses: 10})
	return r
}

func TestReloadMonitor(t *testing.T) {
	r := monitorReload(t, 4, 1)
	result := Result{Reload: &r}
	versions := result.ServerVersions()
	server, goVersion := versions.Server.Or(nil), versions.Go.Or(nil)
	if server == nil || *server != "dev" || goVersion == nil || *goVersion != "go1.27.4" {
		t.Errorf("lost version seen only during reload: %v", versions)
	}
	if len(r.InvalidReasons) != 0 || r.Continuous == nil || !*r.Continuous || r.ContinuityReason != "" || r.Elapsed == nil || *r.Elapsed <= 0 ||
		r.Successes == nil || *r.Successes != 1 || r.Failures == nil || *r.Failures != 0 || r.Baseline == nil ||
		len(r.During) == 0 || r.After == nil || r.PeakMeanNS == nil || r.QPSDropPercent == nil ||
		r.PeakLatencyLowerNS == nil || *r.PeakLatencyLowerNS != 100000 {
		t.Fatalf("missing reload evidence: %+v", r)
	}
	data, err := json.Marshal(r)
	if err != nil {
		t.Fatal(err)
	}
	report := string(data)
	if !strings.Contains(report, `"last_pre_signal_scrape_to_first_success_observation_traffic":{`) ||
		!strings.Contains(report, `"post_signal_pre_success_traffic":{`) || strings.Contains(report, `"signal_to_observation_traffic"`) {
		t.Fatalf("incorrect traffic fields: %s", report)
	}
	if r.PreSignalToSuccess == nil || r.PreSignalToSuccess.Responses != 4 ||
		r.BeforeSuccess == nil || r.BeforeSuccess.Requests != 2 || r.BeforeSuccess.Responses != 2 || r.BeforeSuccess.Duration <= 0 {
		t.Fatalf("incorrect observation or continuity samples: %s", data)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	var short ReloadResult
	short.monitor(ctx, os.Getpid(), "", observe.Snapshot{ReloadSuccess: new(int64), ReloadFailure: new(int64)})
	data, err = json.Marshal(short)
	if err != nil || !strings.Contains(string(data), `"continuous":null`) || short.Elapsed != nil || short.Successes != nil || len(short.InvalidReasons) == 0 {
		t.Fatalf("reported unobserved measurements: %s", data)
	}
}

func TestReloadInsufficientOverlap(t *testing.T) {
	for _, tc := range []struct {
		name                     string
		successPoll, trafficPoll int
	}{
		{"success before first scrape", 1, 2},
		{"only one pending scrape", 2, 1},
		{"traffic resumes at success", 3, 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := monitorReload(t, tc.successPoll, tc.trafficPoll)
			data, err := json.Marshal(r)
			if err != nil || len(r.InvalidReasons) != 0 || !strings.Contains(string(data), `"continuous":null`) ||
				!strings.Contains(string(data), `"continuity_reason":"insufficient_traffic_evidence_before_reload_success"`) ||
				r.PreSignalToSuccess == nil || r.After == nil || r.After.Responses == 0 {
				t.Fatalf("expected inconclusive continuity with valid windows: %s", data)
			}
			if tc.successPoll == 1 {
				if len(r.During) != 0 || r.QPSDropPercent != nil || r.PeakMeanNS != nil || r.PeakLatencyLowerNS != nil {
					t.Fatalf("attributed post-success traffic to reload: %s", data)
				}
			} else if len(r.During) == 0 {
				t.Fatalf("missing window overlapping reload: %s", data)
			}
			if tc.successPoll < 3 {
				if r.BeforeSuccess != nil {
					t.Fatal("reported traffic without two pending scrapes")
				}
			} else if r.BeforeSuccess == nil || r.BeforeSuccess.Requests != 0 || r.BeforeSuccess.Responses != 0 {
				t.Fatal("missing measured zero-traffic sample")
			}
		})
	}
}

func TestReloadFastSuccessStillRequiresTraffic(t *testing.T) {
	r := monitorReload(t, 1, -1)
	if r.PreSignalToSuccess == nil || r.PreSignalToSuccess.Responses != 1 || len(r.During) != 0 || r.After == nil || r.After.Responses != 0 {
		t.Fatal("counted traffic across the signal as post-signal traffic")
	}
	if r.Continuous != nil || !slices.Equal(r.InvalidReasons, []string{"no_traffic_after_reload"}) {
		t.Fatalf("accepted missing traffic after fast success: %+v", r)
	}
}

func TestReloadFullLoadCounters(t *testing.T) {
	before := observe.Snapshot{ReloadSuccess: new(int64(7)), ReloadFailure: new(int64(2))}
	for _, tc := range []struct {
		success, failure int64
		valid            bool
	}{{8, 2, true}, {7, 2, false}, {9, 2, false}, {8, 3, false}} {
		r := ReloadResult{Successes: new(int64(1)), Failures: new(int64), BeforeSuccess: &ReloadSample{Requests: 1, Responses: 1},
			During: []ReloadSample{{Requests: 1, Responses: 1}}, After: &ReloadSample{Requests: 1, Responses: 1}}
		r.checkLoad(before, observe.Snapshot{ReloadSuccess: &tc.success, ReloadFailure: &tc.failure})
		r.checkClient(stats.Summary{Responses: 10})
		if *r.Successes != tc.success-7 || *r.Failures != tc.failure-2 || (r.Continuous != nil) != tc.valid ||
			slices.Contains(r.InvalidReasons, "reload_counter_mismatch") == tc.valid {
			t.Fatalf("incorrect full-load counters (%d, %d): %+v", tc.success, tc.failure, r)
		}
	}
	var missing ReloadResult
	missing.checkLoad(observe.Snapshot{}, before)
	if !slices.Contains(missing.InvalidReasons, "reload_counters_missing") || missing.Successes != nil || missing.Failures != nil {
		t.Fatal("accepted missing full-load baseline")
	}
}

func TestReloadEvidence(t *testing.T) {
	before := observe.Snapshot{ReloadSuccess: new(int64(2)), ReloadFailure: new(int64(3))}
	for _, tc := range []struct {
		success, failure int64
		reason           string
	}{{2, 4, "reload_failed"}, {1, 3, "reload_counter_mismatch"}, {3, 4, "reload_counter_mismatch"}, {4, 3, "reload_counter_mismatch"}} {
		r := ReloadResult{event: window{start: time.Now()}}
		s := observe.Snapshot{At: time.Now(), ReloadSuccess: &tc.success, ReloadFailure: &tc.failure}
		if r.checkCounters(before, s) || !slices.Contains(r.InvalidReasons, tc.reason) {
			t.Fatalf("accepted counter change: %+v", r)
		}
	}
	var early ReloadResult
	if early.checkCounters(before, observe.Snapshot{ReloadSuccess: new(int64(3)), ReloadFailure: before.ReloadFailure}) || !slices.Contains(early.InvalidReasons, "reload_before_signal") {
		t.Fatal("accepted prior success as evidence for this reload")
	}
	var missing ReloadResult
	if missing.checkCounters(before, observe.Snapshot{ReloadSuccess: before.ReloadSuccess}) || !slices.Contains(missing.InvalidReasons, "reload_counters_missing") {
		t.Fatal("accepted missing failure series")
	}
	r := ReloadResult{Baseline: &ReloadSample{ResponseQPS: 100}}
	r.record(ReloadSample{Requests: 5, Responses: 5, ResponseQPS: 50, MeanNS: new(42.0)})
	r.record(ReloadSample{Requests: 8, Responses: 8, ResponseQPS: 80, MeanNS: new(30.0)})
	if *r.QPSDropPercent != 50 || *r.PeakMeanNS != 42 {
		t.Fatal("incorrect peak or QPS drop")
	}
	r.record(ReloadSample{})
	r.After = &ReloadSample{Requests: 1, Responses: 1}
	r.checkClient(stats.Summary{Responses: 14})
	if r.Continuous != nil || !slices.Contains(r.InvalidReasons, "reload_window_without_traffic") {
		t.Fatal("empty window is not evidence of interruption or continuity")
	}
}
