package artifact

import (
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"
)

func TestHTMLReports(t *testing.T) {
	const load = `{
		"dataset":{"profile":"tiny","views":[{"name":"view0","country":"US"}]},
		"ecs":true,"startup_ns":123,"server_rss":{"idle_last_bytes":null},
		"throughput":{"scenario":"mixed","distribution":"hotspot","target_qps":500,
			"client":{"completed_qps":487.25,"p99_ns":null,"io_errors":0,"responses":9,"rcodes":{"NXDOMAIN":9}},
			"server":{"view_selected_with_ecs_geo":{"view0":492},"rcodes":{"NXDOMAIN":10,"SERVFAIL":1}},
			"server_received_qps":492,"delivery":"below_target"}}`
	const capacity = `{"status":"INCONCLUSIVE","lower_bound_qps":490,"steps":[
		{"target_qps":500,"successful_qps":490,"status":"PASS","measurement":` + load + `},
		{"target_qps":1000,"actual_sent_qps":null,"status":"INCONCLUSIVE","reasons":["delivery_below_98_percent_or_unverified"]}]}`
	const reload = `{"reload":{"change_percent":0,"actual_change_percent":0,"changed_files":0,"zone_files":10,
		"continuous":null,"continuity_reason":"insufficient_traffic_evidence_before_reload_success",
		"post_signal_pre_success_traffic":null,
		"reload_windows":[{"response_qps":335.5,"responses":10}]}}`
	const probe = `"failed_suite":"reload","change_percent":0,"status":"INVALID","invalid_reasons":["invalid_probe_answer"]`
	for _, tc := range []struct {
		name, suite, status, result string
		want, absent                []string
	}{
		{"startup", "startup", "COMPLETE", `{"postflight_server_cpu_cores":0.25,"postflight":{"heap_alloc_bytes":1234,"goroutines":18,"gc_count":2}}`,
			[]string{"Postflight</th><td>0.25</td><td>1234</td><td>18</td><td>2</td>"}, []string{"Load</th>"}},
		{"tiny reload", "reload", "COMPLETE", `{"reload":{"change_percent":1,"actual_change_percent":10,"changed_files":1,"zone_files":10,"continuous":false,
			"post_signal_pre_success_traffic":{"response_qps":100,"mean_server_latency_ns":850,"requests":3,"responses":2,"duration_ns":20000000}}}`,
			[]string{"<h2>Reload · requested 1% · actual 10% (1/10 files changed)</h2>", "<dt>Continuous</dt><dd>false</dd>",
				"Post-signal, pre-success traffic</th><td>100</td><td>850</td><td>3</td><td>2</td><td>20000000</td>"}, nil},
		{"single", "throughput", "COMPLETE", load, []string{
			"not a performance verdict", "hotspot", "<dd>487.25</dd>", "<dt>Client p99 · ns</dt><dd>—</dd>",
			"<dt>I/O errors</dt><dd>0</dd>", "below_target", "Server resources by phase", "ECS views",
			"view0</th><td>US</td><td>492</td>", "NXDOMAIN</th><td>9</td><td>10</td>", `data-plot="bar"`,
			"SERVFAIL</th><td>0</td><td>1</td>",
		}, []string{"PASS", "Capacity curve"}},
		{"missing client distribution", "throughput", "INVALID", `{"throughput":{"client":{"rcodes":null},"server":{"rcodes":{"SERVFAIL":1}}}}`,
			[]string{"SERVFAIL</th><td>—</td><td>1</td>"}, nil},
		{"all", "all", "INCONCLUSIVE", `{"startup":{"startup_ns":14},"throughput":` + load + `,"capacity":` + capacity + `,"reload":[` + reload + `]}`,
			[]string{"Startup · ns", "Client latency", "<h3>Capacity curve · measurements by load step</h3>",
				"Sustainable QPS · lower bound</dt><dd>490</dd>", `data-plot="line"`, "delivery_below_98_percent_or_unverified",
				"Reload · requested 0% · actual 0% (0/10 files changed)", "<dt>Continuous</dt><dd>—</dd>",
				"insufficient_traffic_evidence_before_reload_success", "Overlapping window 1</th><td>335.5</td>",
				"Post-signal, pre-success traffic</th><td>—</td><td>—</td><td>—</td><td>—</td><td>—</td>"}, []string{"During 1"}},
		{"soak", "soak", "INVALID", `{"soak":{"samples":[{"elapsed_ns":21,"rss_bytes":null,"heap_alloc_bytes":53}],"invalid_reasons":["soak_scrape_failed"]}}`,
			[]string{"Soak · retained samples", "21</th><td>—</td><td>53</td>", "soak_scrape_failed"}, nil},
		{"compare", "compare", "WARN", `{"preset":"standard","formal":true,"verdict":"WARN","reasons":["recorded_warning"],
			"baseline_tool":{"version":"v1.2.3","go_version":"go1.27.4","revision":"rev-a","sha256":"hash-a"},
			"candidate_tool":{"version":null,"go_version":"go1.27.5","revision":"rev-b","sha256":"hash-b"},
			"summaries":[{"scenario":"mixed","mode":"alias","verdict":"WARN","reasons":["cpu_regression"],
				"qps_percent":-1.25,"p99_percent":0,"idle_rss_percent":null,"active_rss_percent":4.5,
				"cpu_percent":12,"startup_percent":-8,"qps_range_pp":3,"p99_range_pp":17}],
			"rounds":[{"round":1,"scenario":"mixed","mode":"alias","order":"AB","baseline":` + load + `,
				"candidate":{"throughput":{"client":{"completed_qps":443.5,"p99_ns":876}}}}]}`,
			[]string{"Recorded verdict</dt><dd>WARN", "Preset</dt><dd>standard", "Formal comparison</dt><dd>true", "recorded_warning",
				"baseline (A)</th><td>v1.2.3</td><td>go1.27.4</td><td>rev-a</td><td>hash-a",
				"candidate (B)</th><td>—</td><td>go1.27.5</td><td>rev-b</td><td>hash-b",
				"mixed</th><td>alias</td><td>WARN</td><td>3</td><td>17</td><td>cpu_regression",
				"mixed</th><td>alias</td><td>-1.25</td><td>0</td><td>—</td><td>4.5</td><td>12</td><td>-8",
				"alias</td><td>AB</td><td>baseline</td><td>487.25", "candidate</td><td>443.5</td><td>876"}, []string{"PASS", "Round issues"}},
		{"compare wrong answer", "compare", "FAIL", `{"preset":"full","formal":false,"verdict":"FAIL","reasons":["wrong_answer"],
			"summaries":[{"scenario":"direct","mode":"standalone","verdict":"FAIL","reasons":["wrong_answer"]},
				{"scenario":"cname","mode":"alias","verdict":"INCONCLUSIVE","reasons":["missing_pair"]}],
			"rounds":[{"round":2,"scenario":"direct","mode":"standalone","order":"BA","invalid_reasons":["wrong_answer"],
				"failed_side":"candidate","candidate":null,"baseline":null,
				"reproduction":{"dataset":{"profile":"tiny","seed":42},"server_gomaxprocs":4,"query_sha256":"query-hash"}}]}`,
			[]string{"Formal comparison</dt><dd>false", "direct</th><td>standalone</td><td>FAIL</td><td>—</td><td>—</td><td>wrong_answer",
				"cname</th><td>alias</td><td>INCONCLUSIVE</td><td>—</td><td>—</td><td>missing_pair",
				"cname</th><td>alias</td><td>—</td><td>—</td><td>—</td><td>—</td><td>—</td><td>—",
				"2</th><td>direct</td><td>standalone</td><td>candidate</td><td>wrong_answer</td><td>tiny</td><td>42</td><td>4</td><td>query-hash",
				"standalone</td><td>BA</td><td>candidate</td><td>—</td><td>—</td><td>—"}, []string{"PASS"}},
		{"postflight wrong answer", "compare", "FAIL", `{"verdict":"FAIL","rounds":[{"round":1,"scenario":"mixed","mode":"alias","order":"AB",
			"baseline":{"server_gomaxprocs":4,"throughput":{"delivery":"invalid","invalid_reasons":["postflight_invalid_answer"]}}}]}`,
			[]string{"4</td><td>invalid</td><td>postflight_invalid_answer"}, []string{"PASS"}},
		{"missing pair", "compare", "INCONCLUSIVE", `{"preset":"quick","formal":false,"rounds":[{"round":1,"scenario":"mixed","mode":"alias",
			"order":"AB","baseline":` + load + `,"candidate":null}],"verdict":"INCONCLUSIVE","reasons":["missing_pair"]}`,
			[]string{"Not comparable", "Preset</dt><dd>quick", "Formal comparison</dt><dd>false", "missing_pair",
				"AB</td><td>baseline</td><td>487.25", "candidate</td><td>—"}, []string{"PASS"}},
		{"early wrong answer", "reload", "INVALID", `{` + probe + `}`,
			[]string{"Failed suite: reload · requested 0%. No measurements", "invalid_probe_answer", "No completed measurements"},
			[]string{"actual", "files changed", "Startup · ns", "Reload windows", "<canvas"}},
		{"partial all", "all", "INVALID", `{"startup":{"startup_ns":712},` + probe + `}`,
			[]string{"Failed suite: reload", "<dd>712</dd>"}, []string{"Reload windows", "Capacity curve"}},
		{"failed capacity step", "capacity", "INVALID", `{"status":"INVALID","steps":[{"target_qps":201,"status":"INVALID","reasons":["invalid_probe_answer"]}]}`,
			[]string{"201</th><td>—</td>", "invalid_probe_answer"}, []string{"Dataset &amp; distribution"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			data := fmt.Sprintf(`{"schema_version":1,"suite":%q,"status":%q,"metadata":{"recorded_at":"2026-12-22T00:00:00Z",
				"environment":{"os":"linux","arch":"amd64","logical_cpus":8,"go_version":"go1.27.4"},
				"server":{"version":"v1.2.3"},"dnspyre":null},"result":%s}`, tc.suite, tc.status, tc.result)
			page, err := HTML([]byte(data))
			if err != nil {
				t.Fatal(err)
			}
			_, body, _ := strings.Cut(string(page), "<body>")
			body, _, _ = strings.Cut(body, "</main>")
			if tc.suite == "compare" {
				tc.want = append(tc.want, "<details open><summary>Tools &amp; builds", "baseline (A)</th>", "candidate (B)</th>")
				tc.absent = append(tc.absent, ">server</th>")
			} else {
				tc.want = append(tc.want, "<details><summary>Tools &amp; builds", "server</th><td>v1.2.3")
			}
			for _, want := range append(tc.want, `data-status="`+tc.status+`"`, "linux / amd64 · 8 logical CPUs", "All recorded values") {
				if !strings.Contains(body, want) {
					t.Errorf("missing visible text or markup %q", want)
				}
			}
			for _, absent := range tc.absent {
				if strings.Contains(body, absent) {
					t.Errorf("unexpected %q", absent)
				}
			}
		})
	}
}

func TestHTMLEmbedsExactDataAndOfflineAssets(t *testing.T) {
	data := `{"schema_version":1,"suite":"startup","status":"COMPLETE","metadata":{},
		"result":{"dataset":{"seed":-9223372036854775808,"profile":"</script><img src=x onerror=alert(1)>","views":[{"name":"</style><script>alert(2)</script>"}]},
		"idle":{"gc_count":18446744073709551615},"<svg onload=alert(3)>":"&<>"}}`
	page, err := HTML([]byte(data))
	if err != nil {
		t.Fatal(err)
	}
	html := string(page)
	for _, want := range []string{`<td>18446744073709551615</td>`, `<td>-9223372036854775808</td>`,
		`&lt;/script&gt;&lt;img`, `default-src 'none'`, "Chart.js Contributors", chartJS, reportCSS, reportJS} {
		if want == "" || !strings.Contains(html, want) {
			t.Errorf("missing %.50q", want)
		}
	}
	for _, unsafe := range []string{"<img", "<svg onload", "<script>alert", "<script src=", "<link ", "ZgotmplZ"} {
		if strings.Contains(html, unsafe) {
			t.Errorf("unexpected markup: %s", unsafe)
		}
	}
	_, tail, _ := strings.Cut(html, `<script id="benchmark-data" type="application/json">`)
	embedded, _, _ := strings.Cut(tail, "</script>")
	decode := func(raw string) any {
		t.Helper()
		var value any
		decoder := json.NewDecoder(strings.NewReader(raw))
		decoder.UseNumber()
		if err := decoder.Decode(&value); err != nil {
			t.Fatal(err)
		}
		return value
	}
	if !reflect.DeepEqual(decode(data), decode(embedded)) {
		t.Fatal("embedded data changed")
	}
}

func TestHTMLRejectsInvalidData(t *testing.T) {
	for _, data := range []string{
		`not JSON`,
		`{"schema_version":2,"suite":"all","status":"INVALID","result":{}}`,
		`{"schema_version":1,"suite":"all","status":"INVALID","result":{}} {}`,
	} {
		if page, err := HTML([]byte(data)); err == nil || page != nil {
			t.Error("expected an error and no page")
		}
	}
}
