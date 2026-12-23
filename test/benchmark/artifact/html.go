package artifact

import (
	"bytes"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"maps"
	"slices"
	"strings"
)

//go:embed report.html
var reportTemplate string

//go:embed report.css
var reportCSS string

//go:embed report.js
var reportJS string

//go:embed assets/chart.umd.js
var chartJS string

//go:embed assets/LICENSE.md
var chartLicense string

type object = map[string]any

func obj(v any) object {
	m, _ := v.(object)
	return m
}

func list(v any) []any {
	items, _ := v.([]any)
	return items
}

func display(v any) string {
	if v == nil || v == "" {
		return "—"
	}
	return fmt.Sprint(v)
}

func reasons(v any) string {
	var parts []string
	for _, reason := range list(v) {
		parts = append(parts, display(reason))
	}
	return strings.Join(parts, "; ")
}

type metric struct {
	Label string
	Value any
}

type panel struct {
	Title   string
	Columns []string
	Rows    [][]any
	Plot    string // bar: first value column; line: first two value columns against numeric x
}

func table(title string, columns ...string) *panel {
	return &panel{Title: title, Columns: columns}
}

func (p *panel) row(values ...any) { p.Rows = append(p.Rows, values) }

type section struct {
	Title  string
	Stats  []metric
	Notes  []string
	Panels []*panel
}

var reportPage = template.Must(template.New("report").Funcs(template.FuncMap{"show": display}).Parse(reportTemplate))

// HTML renders the same versioned JSON that is written to result.json.
func HTML(data []byte) ([]byte, error) {
	var doc object
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber() // Exact integers in every table, including uint64 counters and seeds.
	if !json.Valid(data) || dec.Decode(&doc) != nil || doc["schema_version"] != json.Number("1") ||
		obj(doc["result"]) == nil || doc["status"] == nil {
		return nil, errors.New("invalid benchmark report")
	}
	meta, r := obj(doc["metadata"]), obj(doc["result"])
	sections, err := reportSections(display(doc["suite"]), r)
	if err != nil {
		return nil, err
	}
	tools := table("Tools & builds", "Tool", "Version", "Go", "Revision", "SHA-256")
	addTool := func(name string, tool object) {
		tools.row(name, tool["version"], tool["go_version"], tool["revision"], tool["sha256"])
	}
	addTool("runner", obj(meta["runner"]))
	if doc["suite"] == "compare" {
		addTool("baseline (A)", obj(r["baseline_tool"]))
		addTool("candidate (B)", obj(r["candidate_tool"]))
	} else {
		addTool("server", obj(meta["server"]))
	}
	addTool("dnspyre", obj(meta["dnspyre"]))
	var values []metric
	collectValues(&values, "", doc)
	var out bytes.Buffer
	// Only embedded assets are executable. html/template marshals RawMessage as
	// JSON in script context, escaping HTML delimiters without parsing as float64.
	err = reportPage.Execute(&out, object{
		"Doc": doc, "Env": obj(meta["environment"]), "Recorded": meta["recorded_at"],
		"Failed": r["failed_suite"], "Change": r["change_percent"], "Reasons": reasons(r["invalid_reasons"]),
		"Sections": sections, "Tools": tools, "Values": values, "Data": json.RawMessage(data),
		"CSS": template.CSS(reportCSS), "Chart": template.JS(chartJS),
		"Script": template.JS(reportJS), "License": chartLicense,
	})
	if err != nil {
		return nil, errors.New("cannot render benchmark report")
	}
	return out.Bytes(), nil
}

func reportSections(suite string, r object) ([]section, error) {
	// A failed probe has no run of its own. In all, earlier runs are retained.
	if suite != "all" && r["failed_suite"] != nil {
		return nil, nil
	}
	switch suite {
	case "compare":
		return []section{comparison(r)}, nil
	case "capacity":
		return []section{capacitySection(r)}, nil
	case "startup", "throughput", "reload", "soak":
		return []section{measurement(suite, r)}, nil
	case "all":
		var sections []section
		for _, name := range []string{"startup", "throughput"} {
			if run := obj(r[name]); run != nil {
				sections = append(sections, measurement(name, run))
			}
		}
		if capacity := obj(r["capacity"]); capacity != nil {
			sections = append(sections, capacitySection(capacity))
		}
		for _, run := range list(r["reload"]) {
			sections = append(sections, measurement("reload", obj(run)))
		}
		return sections, nil
	default:
		return nil, errors.New("unknown benchmark suite")
	}
}

// Keep the full evidence available even for fields not selected for charts.
func collectValues(values *[]metric, path string, v any) {
	switch x := v.(type) {
	case object:
		for _, key := range slices.Sorted(maps.Keys(x)) {
			collectValues(values, strings.TrimPrefix(path+"."+key, "."), x[key])
		}
	case []any:
		for i, item := range x {
			collectValues(values, fmt.Sprintf("%s[%d]", path, i), item)
		}
	default:
		*values = append(*values, metric{path, v})
	}
}

func datasetPanel(run object) *panel {
	d, t := obj(run["dataset"]), obj(run["throughput"])
	p := table("Dataset & distribution", "Parameter", "Value")
	p.row("Profile", d["profile"])
	p.row("Mode", d["mode"])
	p.row("Seed", d["seed"])
	p.row("Zones / roots", display(d["zones"])+" / "+display(d["roots"]))
	p.row("Logical records", d["logical_rr"])
	p.row("Source records", d["source_rr"])
	p.row("Server GOMAXPROCS", run["server_gomaxprocs"])
	p.row("ECS enabled", run["ecs"])
	if t != nil {
		p.row("Scenario", t["scenario"])
		p.row("Distribution", t["distribution"])
		p.row("Query / transport", display(t["qtype"])+" / "+display(t["transport"]))
		p.row("Workers", t["concurrency"])
	}
	return p
}

func measurement(name string, run object) section {
	t, rss := obj(run["throughput"]), obj(run["server_rss"])
	s := section{Title: name, Stats: []metric{
		{"Startup · ns", run["startup_ns"]}, {"Startup peak RSS · B", rss["startup_sampled_peak_bytes"]},
	}}
	for _, key := range []string{"throughput", "reload", "soak"} {
		if why := reasons(obj(run[key])["invalid_reasons"]); why != "" {
			s.Notes = append(s.Notes, key+": "+why)
		}
	}
	if t != nil {
		c := obj(t["client"])
		s.Stats = []metric{
			{"Completed QPS", c["completed_qps"]}, {"Client p99 · ns", c["p99_ns"]},
			{"I/O errors", c["io_errors"]}, {"Delivery", t["delivery"]},
		}
		rates := table("Throughput", "Rate", "QPS")
		rates.Plot = "bar"
		if t["target_qps"] != json.Number("0") {
			rates.row("Target", t["target_qps"])
		}
		rates.row("Attempted", c["attempted_qps"])
		rates.row("Server received", t["server_received_qps"])
		rates.row("Completed", c["completed_qps"])
		latency := table("Client latency", "Percentile", "Latency (ns)")
		latency.Plot = "bar"
		for _, q := range []string{"p50", "p95", "p99"} {
			latency.row(q, c[q+"_ns"])
		}
		s.Panels = append(s.Panels, rates, latency)
	}
	if reload := obj(run["reload"]); reload != nil {
		s.Title = "Reload · requested " + display(reload["change_percent"]) + "%"
		if actual := reload["actual_change_percent"]; actual != nil {
			s.Title += fmt.Sprintf(" · actual %v%% (%s/%s files changed)", actual,
				display(reload["changed_files"]), display(reload["zone_files"]))
		}
		s.Stats = append(s.Stats,
			metric{"Signal to observation · ns", reload["signal_to_observation_ns"]},
			metric{"Continuous", reload["continuous"]}, metric{"Max QPS drop · %", reload["max_response_qps_drop_percent"]})
		if reason := reload["continuity_reason"]; reason != nil {
			s.Notes = append(s.Notes, display(reason))
		}
		windows := table("Reload windows", "Window", "Response QPS", "Mean server latency (ns)", "Requests", "Responses", "Duration (ns)")
		add := func(label string, sample object) {
			windows.row(label, sample["response_qps"], sample["mean_server_latency_ns"],
				sample["requests"], sample["responses"], sample["duration_ns"])
		}
		add("Baseline", obj(reload["baseline"]))
		add("Post-signal, pre-success traffic", obj(reload["post_signal_pre_success_traffic"]))
		for i, w := range list(reload["reload_windows"]) {
			add(fmt.Sprintf("Overlapping window %d", i+1), obj(w))
		}
		add("After", obj(reload["after"]))
		s.Panels = append(s.Panels, windows)
	}
	if soak := obj(run["soak"]); soak != nil {
		change := obj(soak["endpoint_change"])
		s.Stats = append(s.Stats,
			metric{"Samples", soak["sample_count"]}, metric{"Scrape failures", soak["scrape_failures"]},
			metric{"RSS change · B", change["rss_bytes"]}, metric{"Heap change · B", change["heap_alloc_bytes"]})
		series := table("Soak · retained samples", "Elapsed (ns)", "RSS (B)", "Heap (B)", "CPU cores", "GC count", "Goroutines")
		series.Plot = "line"
		for _, sample := range list(soak["samples"]) {
			p := obj(sample)
			series.row(p["elapsed_ns"], p["rss_bytes"], p["heap_alloc_bytes"], p["interval_cpu_cores"], p["gc_count"], p["goroutines"])
		}
		s.Panels = append(s.Panels, series)
	}
	s.Panels = append(s.Panels, runDetails(run)...)
	return s
}

func runDetails(run object) []*panel {
	t, rss := obj(run["throughput"]), obj(run["server_rss"])
	phases := table("Server resources by phase", "Phase", "CPU cores", "Heap (B)", "Goroutines", "GC count")
	phase := func(label string, cpu any, snap object) {
		phases.row(label, cpu, snap["heap_alloc_bytes"], snap["goroutines"], snap["gc_count"])
	}
	phase("Ready", nil, obj(run["ready"]))
	phase("Preflight", run["preflight_server_cpu_cores"], obj(run["preflight"]))
	phase("Idle", run["idle_server_cpu_cores"], obj(run["idle"]))
	if t != nil {
		phase("Load", t["server_cpu_cores"], obj(t["server_after"]))
	}
	phase("Postflight", run["postflight_server_cpu_cores"], obj(run["postflight"]))
	memory := table("Server RSS", "Sample", "Bytes")
	memory.row("Startup peak", rss["startup_sampled_peak_bytes"])
	memory.row("Idle last", rss["idle_last_bytes"])
	memory.row("Checks peak", rss["checks_sampled_peak_bytes"])
	if t != nil {
		memory.row("Load peak", t["server_active_sampled_peak_bytes"])
	}
	views := table("ECS views", "View", "Country", "With ECS geo", "Without ECS geo")
	counts := obj(t["server"])
	if t == nil {
		views.Title = "ECS views · preflight snapshot"
		counts = obj(run["preflight"])
	}
	for _, item := range list(obj(run["dataset"])["views"]) {
		view := obj(item)
		name := display(view["name"])
		views.row(name, view["country"], obj(counts["view_selected_with_ecs_geo"])[name],
			obj(counts["view_selected_without_ecs_geo"])[name])
	}
	panels := []*panel{datasetPanel(run), views, phases, memory}
	if t != nil {
		codes := table("Response distribution", "RCODE", "Client", "Server")
		client, server := obj(obj(t["client"])["rcodes"]), obj(counts["rcodes"])
		keys := slices.AppendSeq(slices.Collect(maps.Keys(client)), maps.Keys(server))
		slices.Sort(keys)
		for _, code := range slices.Compact(keys) {
			count, present := client[code]
			// stats.Merge validates all responses but only records observed codes.
			if client != nil && !present {
				count = 0
			}
			codes.row(code, count, server[code])
		}
		panels = append(panels, codes)
	}
	return panels
}

func capacitySection(r object) section {
	s := section{Title: "Capacity", Stats: []metric{
		{"Step search", r["status"]}, {"Sustainable QPS · lower bound", r["lower_bound_qps"]},
		{"Max target QPS", r["max_target_qps"]},
	}}
	curve := table("Capacity curve · measurements by load step",
		"Target QPS", "Received QPS", "Successful QPS", "Attempted QPS", "Sent QPS", "p99 (ns)", "Status", "Reasons")
	curve.Plot = "line"
	s.Panels = append(s.Panels, curve)
	for _, step := range list(r["steps"]) {
		p := obj(step)
		run := obj(p["measurement"])
		if run != nil && len(s.Panels) == 1 {
			s.Panels = append(s.Panels, datasetPanel(run))
		}
		client := obj(obj(run["throughput"])["client"])
		curve.row(p["target_qps"], p["server_received_qps"], p["successful_qps"], p["attempted_qps"],
			p["actual_sent_qps"], client["p99_ns"], p["status"], reasons(p["reasons"]))
	}
	return s
}

func comparison(r object) section {
	s := section{Title: "Version comparison", Stats: []metric{
		{"Recorded verdict", r["verdict"]}, {"Preset", r["preset"]}, {"Formal comparison", r["formal"]},
	}}
	if why := reasons(r["reasons"]); why != "" {
		s.Notes = append(s.Notes, why)
	}
	groups := table("Group verdicts · ranges in percentage points", "Scenario", "Mode", "Verdict", "QPS range", "p99 range", "Reasons")
	changes := table("Median paired changes · candidate vs baseline", "Scenario", "Mode", "QPS (%)", "p99 (%)",
		"Idle RSS (%)", "Active RSS (%)", "CPU (%)", "Startup (%)")
	for _, item := range list(r["summaries"]) {
		g := obj(item)
		groups.row(g["scenario"], g["mode"], g["verdict"], g["qps_range_pp"], g["p99_range_pp"], reasons(g["reasons"]))
		changes.row(g["scenario"], g["mode"], g["qps_percent"], g["p99_percent"], g["idle_rss_percent"],
			g["active_rss_percent"], g["cpu_percent"], g["startup_percent"])
	}
	s.Panels = append(s.Panels, groups, changes)
	issues := table("Round issues", "Round", "Scenario", "Mode", "Failed side", "Invalid reasons",
		"Profile", "Seed", "Server GOMAXPROCS", "Query SHA-256")
	pairs := table("Paired rounds", "Round", "Scenario", "Mode", "Order", "Version", "Completed QPS",
		"p99 (ns)", "Startup (ns)", "Idle RSS (B)", "Load peak RSS (B)", "Load CPU (cores)", "Server GOMAXPROCS", "Delivery", "Invalid reasons")
	for _, item := range list(r["rounds"]) {
		pair := obj(item)
		if why := reasons(pair["invalid_reasons"]); why != "" || pair["failed_side"] != nil {
			inputs := obj(pair["reproduction"])
			dataset := obj(inputs["dataset"])
			issues.row(pair["round"], pair["scenario"], pair["mode"], pair["failed_side"], why,
				dataset["profile"], dataset["seed"], inputs["server_gomaxprocs"], inputs["query_sha256"])
		}
		for _, version := range []string{"baseline", "candidate"} {
			run := obj(pair[version])
			t := obj(run["throughput"])
			c := obj(t["client"])
			pairs.row(pair["round"], pair["scenario"], pair["mode"], pair["order"], version, c["completed_qps"], c["p99_ns"],
				run["startup_ns"], obj(run["server_rss"])["idle_last_bytes"], t["server_active_sampled_peak_bytes"],
				t["server_cpu_cores"], run["server_gomaxprocs"], t["delivery"], reasons(t["invalid_reasons"]))
		}
	}
	if len(issues.Rows) != 0 {
		s.Panels = append(s.Panels, issues)
	}
	s.Panels = append(s.Panels, pairs)
	return s
}
