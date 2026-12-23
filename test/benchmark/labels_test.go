package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/chenwei791129/ShadowDNS/test/benchmark/dataset"
	"github.com/chenwei791129/ShadowDNS/test/benchmark/observe"
	"github.com/chenwei791129/ShadowDNS/test/benchmark/runner"
)

func TestReportMetricLabels(t *testing.T) {
	manifest := dataset.Manifest{Zones: 10, Roots: 10, Views: []dataset.View{{Name: "a"}, {Name: "b"}}}
	scrape := func(n, noerror int) observe.Snapshot {
		t.Helper()
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = fmt.Fprintf(w, `shadowdns_zones_loaded{view="a"} 10
shadowdns_zones_loaded{view="b"} 10
shadowdns_zones_backup{view="a"} 0
shadowdns_zones_backup{view="b"} 0
shadowdns_dns_view_selected_total{view="b",ecs_geo="false"} %[1]d
shadowdns_dns_view_selected_total{view="/synthetic/view",ecs_geo="false"} 4
shadowdns_dns_view_selected_total{view="/synthetic/geo",ecs_geo="true"} 3
shadowdns_dns_responses_total{rcode="NOERROR"} %[2]d
# TYPE shadowdns_dns_request_duration_seconds histogram
shadowdns_dns_request_duration_seconds_bucket{le="0.001"} %[1]d
shadowdns_dns_request_duration_seconds_count %[1]d
shadowdns_dns_request_duration_seconds_sum %[1]d
`, n, noerror)
			if n != noerror {
				_, _ = fmt.Fprintln(w, `shadowdns_dns_responses_total{rcode="SERVFAIL"} 1
shadowdns_dns_responses_total{rcode="4095"} 1
shadowdns_dns_responses_total{rcode="4096"} 1
shadowdns_dns_responses_total{rcode="/synthetic/rcode"} 2`)
			}
		}))
		defer server.Close()
		s, err := observe.Scrape(t.Context(), server.URL)
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	before, after := scrape(1, 1), scrape(23, 18)
	if err := after.Validate(before, manifest, false, 22); err != nil {
		t.Fatal(err)
	}
	interval, err := after.Since(before)
	if err != nil {
		t.Fatal(err)
	}
	before.ZonesLoaded["/synthetic/loaded"] = 10
	before.ZonesBackup["/synthetic/backup"] = 0
	startup := runner.Result{Dataset: manifest, Ready: before, Preflight: after, Idle: after, Postflight: after}
	load := startup
	load.Throughput = &runner.ThroughputResult{Before: before, After: after, Server: interval, InvalidReasons: []string{"unexpected_rcode"}}
	capacity := runner.CapacityResult{Status: "INVALID", InvalidReasons: load.Throughput.InvalidReasons,
		Steps: []runner.CapacityStep{{Status: "INVALID", Measurement: &load}}}
	for _, r := range []report{
		{name: "startup", Startup: startup},
		{name: "throughput", Throughput: load},
		{name: "capacity", Capacity: capacity},
		{name: "all", Startup: startup, Capacity: capacity},
	} {
		t.Run(r.name, func(t *testing.T) {
			dir := t.TempDir()
			_, err := r.publish(dir)
			status := "COMPLETE"
			if r.name != "startup" {
				status = "INVALID"
				if err == nil || !strings.Contains(err.Error(), "unexpected_rcode") {
					t.Fatalf("missing invalid verdict: %v", err)
				}
			} else if err != nil {
				t.Fatal(err)
			}
			data := readArtifacts(t, dir, r.name, status)
			html, err := os.ReadFile(filepath.Join(dir, "report.html"))
			if err != nil {
				t.Fatal(err)
			}
			for file, body := range map[string][]byte{"result.json": data, "report.html": html} {
				if bytes.Contains(body, []byte("/synthetic/")) {
					t.Errorf("%s leaked a metric label", file)
				}
			}
			if r.name == "throughput" {
				var got runner.Result
				if err := json.Unmarshal(data, &got); err != nil {
					t.Fatal(err)
				}
				server := got.Throughput.Server
				if !maps.Equal(got.Ready.ZonesBackup, map[string]float64{"a": 0, "b": 0}) ||
					!maps.Equal(got.Preflight.ViewSelected, map[string]float64{"b": 23}) || got.Preflight.CPUSeconds != nil ||
					!maps.Equal(server.ViewSelected, map[string]int64{"b": 22}) || server.Requests != nil ||
					!maps.Equal(server.RCodes, map[string]int64{"NOERROR": 17, "SERVFAIL": 1, "4095": 1, "OTHER": 3}) {
					t.Fatal("lost measured values or fabricated missing series")
				}
			}
		})
	}
	if before.ViewSelected["/synthetic/view"] != 4 || load.Throughput.Server.RCodes["/synthetic/rcode"] != 2 {
		t.Fatal("publishing changed the original measurements")
	}
}
