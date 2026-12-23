package observe

import (
	"fmt"
	"maps"
	"testing"
)

func TestLoadInterval(t *testing.T) {
	scrape := func(n int, extra string) Snapshot {
		t.Helper()
		body := fmt.Sprintf(`# TYPE shadowdns_dns_requests_total counter
shadowdns_dns_requests_total{proto="udp",view="a"} %[1]d
shadowdns_dns_requests_total{proto="tcp",view="b"} %[1]d
# TYPE shadowdns_dns_responses_total counter
shadowdns_dns_responses_total{rcode="NOERROR",view="a"} %[1]d
shadowdns_dns_responses_total{rcode="NOERROR",view="b"} 2
shadowdns_dns_view_selected_total{view="b",ecs_geo="false"} 23
shadowdns_dns_view_selected_total{view="a",ecs_geo="true"} %[1]d
shadowdns_dns_view_selected_total{view="b",ecs_geo="true"} %[1]d
shadowdns_dns_ecs_queries_total{family="ipv4",status="valid"} %[2]d
# TYPE shadowdns_dns_request_duration_seconds histogram
shadowdns_dns_request_duration_seconds_bucket{view="a",le="0.0001"} %[1]d
shadowdns_dns_request_duration_seconds_bucket{view="a",le="+Inf"} %[1]d
shadowdns_dns_request_duration_seconds_sum{view="a"} 0.00%[1]d
shadowdns_dns_request_duration_seconds_count{view="a"} %[1]d
shadowdns_dns_request_duration_seconds_bucket{view="b",le="0.0001"} 1
shadowdns_dns_request_duration_seconds_bucket{view="b",le="+Inf"} %[1]d
shadowdns_dns_request_duration_seconds_sum{view="b"} 0.00%[1]d
shadowdns_dns_request_duration_seconds_count{view="b"} %[1]d
`, n, 2*n)
		s, err := Scrape(t.Context(), metricsURL(t, 200, body+extra))
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	before := scrape(2, "")
	after := scrape(5, "shadowdns_dns_responses_total{rcode=\"NXDOMAIN\",view=\"b\"} 3\n")
	d, err := after.Since(before)
	if err != nil {
		t.Fatal(err)
	}
	if *d.Requests != 6 || !maps.Equal(d.RCodes, map[string]int64{"NOERROR": 3, "NXDOMAIN": 3}) ||
		*d.ECSIPv4Valid != 6 || d.ViewSelected["b"] != 0 || d.ViewSelectedECS["a"] != 3 || d.ViewSelectedECS["b"] != 3 ||
		d.Latency.Count != 6 || d.Latency.SumSeconds != 0.006 || !maps.Equal(d.Latency.Buckets, map[int64]uint64{100000: 3}) {
		t.Fatalf("wrong interval: %+v", d)
	}
	if _, err := before.Since(after); err == nil {
		t.Fatal("accepted counter reset")
	}
	after.requests = nil
	if d, err := after.Since(before); err != nil || d.Requests != nil {
		t.Fatalf("missing received count became a measurement: %+v %v", d, err)
	}
	delete(after.latency.Buckets, 100000)
	if _, err := after.Since(before); err == nil {
		t.Fatal("accepted incompatible histogram")
	}
}
