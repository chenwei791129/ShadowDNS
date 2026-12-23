package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/chenwei791129/ShadowDNS/test/benchmark/dataset"
	"github.com/chenwei791129/ShadowDNS/test/benchmark/observe"
	"github.com/chenwei791129/ShadowDNS/test/benchmark/probe"
	"github.com/chenwei791129/ShadowDNS/test/benchmark/runner"
)

func TestGenerateDefaults(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "dataset")
	if err := run([]string{"generate", "--output", dir}); err != nil {
		t.Fatal(err)
	}
	read := func(name string) []byte {
		t.Helper()
		data, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		return data
	}
	var m dataset.Manifest
	if err := json.Unmarshal(read("manifest.json"), &m); err != nil {
		t.Fatal(err)
	}
	if m.Profile != "small" || m.Mode != "alias" || m.Seed != 42 || m.Zones != 100 ||
		m.Roots != 13 || len(m.Views) != 3 || m.LogicalRR != 300000 || m.SourceRR != 40011 {
		t.Fatalf("unexpected defaults: %+v", m)
	}
	named := string(read("named.conf"))
	answers := map[string]bool{}
	for i, v := range m.Views {
		match := "geoip country " + v.Country
		if i == len(m.Views)-1 {
			match = "any"
		}
		rule := fmt.Sprintf("view %q {\n  match-clients { %s; };", v.Name, match)
		if !strings.Contains(named, rule) || !strings.Contains(named, v.Name+"-z0000.example.test") {
			t.Fatalf("missing rule or zone for %+v", v)
		}
		zone := string(read("zones/" + v.Name + "-z0000.example.test"))
		if answers[v.ProbeA] || !strings.Contains(zone, "probe IN A "+v.ProbeA+"\n") {
			t.Fatalf("missing or reused view answer: %+v", v)
		}
		answers[v.ProbeA] = true
	}
}

func readArtifacts(t *testing.T, dir, suite, status string) []byte {
	t.Helper()
	read := func(name string) []byte {
		t.Helper()
		data, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		if len(data) == 0 || bytes.Contains(data, []byte("private-client")) || (filepath.IsAbs(dir) && bytes.Contains(data, []byte(dir))) {
			t.Fatalf("%s is empty or contains a private path", name)
		}
		return data
	}
	var doc struct {
		SchemaVersion int `json:"schema_version"`
		Suite, Status string
		Metadata      map[string]any
		Result        json.RawMessage
	}
	if err := json.Unmarshal(read("result.json"), &doc); err != nil {
		t.Fatal(err)
	}
	if doc.SchemaVersion != 1 || doc.Suite != suite || doc.Status != status || doc.Metadata == nil {
		t.Fatalf("unexpected envelope: version=%d suite=%q status=%q metadata=%v", doc.SchemaVersion, doc.Suite, doc.Status, doc.Metadata)
	}
	if suite == "startup" && doc.Metadata["dnspyre"] != nil {
		t.Fatal("startup must not require a load generator")
	}
	read("report.html")
	var compact bytes.Buffer
	if err := json.Compact(&compact, doc.Result); err != nil {
		t.Fatal(err)
	}
	return compact.Bytes()
}

func TestDefaultOutput(t *testing.T) {
	t.Chdir(t.TempDir())
	r := report{name: "startup"}
	first, err := r.publish("")
	if err != nil {
		t.Fatal(err)
	}
	second, err := r.publish("")
	if err != nil || first == second {
		t.Fatalf("expected unique output directories: %q %q (%v)", first, second, err)
	}
	for _, dir := range []string{first, second} {
		if filepath.Dir(dir) != "benchmark-results" {
			t.Fatalf("unexpected default directory: %s", dir)
		}
		readArtifacts(t, dir, "startup", "COMPLETE")
	}
}

func TestExistingArtifact(t *testing.T) {
	for _, name := range []string{"result.json", "report.html"} {
		dir := t.TempDir()
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte("keep"), 0o600); err != nil {
			t.Fatal(err)
		}
		r := report{name: "capacity", Capacity: runner.CapacityResult{Status: "INVALID", InvalidReasons: []string{"invalid_probe_answer"}}}
		if _, err := r.publish(dir); !errors.Is(err, os.ErrExist) || strings.Contains(err.Error(), dir) || !strings.Contains(err.Error(), "invalid_probe_answer") {
			t.Fatalf("expected path-free collision and invalid reason for %s: %v", name, err)
		}
		if data, err := os.ReadFile(path); err != nil || string(data) != "keep" {
			t.Fatalf("existing %s changed: %q (%v)", name, data, err)
		}
		if files, err := os.ReadDir(dir); err != nil || len(files) != 1 {
			t.Fatalf("mixed old and new artifacts: %v (%v)", files, err)
		}
	}
}

func TestReportObservedGoVersion(t *testing.T) {
	scrape := func(goVersion string) observe.Snapshot {
		t.Helper()
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = fmt.Fprintf(w, "# TYPE shadowdns_build_info gauge\nshadowdns_build_info{version=\"dev\",goversion=%q} 1\n", goVersion)
		}))
		defer srv.Close()
		s, err := observe.Scrape(t.Context(), srv.URL)
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	first, second := scrape("go1.27.4"), scrape("go1.27.5")
	for _, tc := range []struct {
		name        string
		ready, idle observe.Snapshot
		want        string
	}{
		{"observed", first, first, `"go1.27.4"`},
		{"conflict", first, second, "null"},
		{"fallback", scrape("go1.27.4 private.example"), observe.Snapshot{}, `"go1.26.1"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := report{name: "startup", Startup: runner.Result{Ready: tc.ready, Idle: tc.idle}}
			r.metadata.Server.GoVersion = new("go1.26.1")
			dir, err := r.publish(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			checkServerVersion(t, dir, `"dev"`, tc.want)
		})
	}
}

func TestReportServerVersion(t *testing.T) {
	var dev, release runner.Result
	dev.Ready.ServerVersion = "dev"
	release.Preflight.ServerVersion = "v1.2.3"
	capacity := runner.CapacityResult{Steps: []runner.CapacityStep{{Measurement: &release}, {}}}
	failed := runner.CapacityStep{FailedVersions: dev.ServerVersions()}
	failedCapacity := runner.CapacityResult{Steps: []runner.CapacityStep{failed}}
	conflict := runner.CapacityResult{Steps: []runner.CapacityStep{{Measurement: &release}, failed}}
	for _, tc := range []struct {
		r    report
		want string
	}{
		{report{name: "startup"}, "null"},
		{report{name: "startup", Startup: dev}, `"dev"`},
		{report{name: "throughput", Throughput: dev}, `"dev"`},
		{report{name: "capacity", Capacity: capacity}, `"v1.2.3"`},
		{report{name: "capacity", Capacity: failedCapacity}, `"dev"`},
		{report{name: "capacity", Capacity: conflict}, "null"},
		{report{name: "all", Capacity: failedCapacity}, `"dev"`},
		{report{name: "all", Startup: release, Capacity: failedCapacity}, "null"},
		{report{name: "all", Startup: release, failedVersions: dev.ServerVersions()}, "null"},
		{report{name: "reload", Reload: []runner.Result{dev}}, `"dev"`},
		{report{name: "soak", soak: dev}, `"dev"`},
		{report{name: "all", Startup: dev, Reload: []runner.Result{dev}}, `"dev"`},
		{report{name: "all", Startup: dev, Capacity: capacity}, "null"},
	} {
		dir, err := tc.r.publish(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		checkServerVersion(t, dir, tc.want, "null")
	}
}

func checkServerVersion(t *testing.T, dir, want, wantGo string) {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(dir, "result.json"))
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Metadata struct {
			Server struct {
				Version   json.RawMessage
				GoVersion json.RawMessage `json:"go_version"`
			}
		}
		Result json.RawMessage
	}
	if err := json.Unmarshal(data, &doc); err != nil {
		t.Fatal(err)
	}
	if got := string(doc.Metadata.Server.Version); got != want {
		t.Errorf("%s: got server version %s, want %s", dir, got, want)
	}
	if got := string(doc.Metadata.Server.GoVersion); got != wantGo {
		t.Errorf("got server Go version %s, want %s", got, wantGo)
	}
	if bytes.Contains(data, []byte("private.example")) {
		t.Errorf("%s: published a private Go version label", dir)
	}
	if bytes.Contains(doc.Result, []byte("go1.")) || bytes.Contains(doc.Result, []byte(`"dev"`)) || bytes.Contains(doc.Result, []byte(`"v1.2.3"`)) {
		t.Errorf("%s: published version in a snapshot", dir)
	}
}

func TestStartupOutput(t *testing.T) {
	t.Chdir(t.TempDir())
	if err := os.MkdirAll("target/child", 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("target/child", "link"); err != nil {
		t.Fatal(err)
	}
	dir := "link/../results"
	startup := report{name: "startup", Startup: runner.Result{StartupNS: 123}}
	if _, err := startup.publish(dir); err != nil {
		t.Fatal(err)
	}
	startup.Startup = runner.Result{}
	if _, err := startup.publish(dir); !errors.Is(err, os.ErrExist) {
		t.Fatalf("expected exclusive result creation: %v", err)
	}
	if files, err := os.ReadDir("target/results"); err != nil || len(files) != 2 {
		t.Fatalf("expected only result.json and report.html: %v (%v)", files, err)
	}
	data := readArtifacts(t, "target/results", "startup", "COMPLETE")
	var result runner.Result
	if err := json.Unmarshal(data, &result); err != nil || result.StartupNS != 123 {
		t.Fatalf("invalid or overwritten result: %s (%v)", data, err)
	}
}

func TestThroughputOutput(t *testing.T) {
	dir := t.TempDir()
	result := runner.Result{Throughput: &runner.ThroughputResult{ThroughputOptions: runner.ThroughputOptions{
		DNSPyre: filepath.Join(dir, "private-client"), Scenario: "mixed",
	}}}
	result.Throughput.InvalidReasons = []string{"postflight_invalid_answer"}
	throughput := report{name: "throughput", Throughput: result}
	if _, err := throughput.publish(dir); err == nil || !strings.Contains(err.Error(), "invalid throughput measurement") {
		t.Fatalf("invalid measurement should fail after publication: %v", err)
	}
	if _, err := (report{name: "startup"}).publish(dir); !errors.Is(err, os.ErrExist) {
		t.Fatalf("expected exclusive creation across suites, got %v", err)
	}
	output := string(readArtifacts(t, dir, "throughput", "INVALID"))
	if !strings.Contains(output, `"scenario":"mixed"`) || !strings.Contains(output, `"invalid_reasons":["postflight_invalid_answer"]`) {
		t.Fatalf("unexpected throughput output: %s", output)
	}
}

func TestStartupOutputFailure(t *testing.T) {
	dir := t.TempDir()
	result := runner.Result{}
	result.Preflight.CPUSeconds = new(math.NaN())
	startup := report{name: "startup", Startup: result}
	if _, err := startup.publish(dir); err == nil {
		t.Fatal("expected JSON encoding failure")
	}
	if files, err := os.ReadDir(dir); err != nil || len(files) != 0 {
		t.Fatalf("failed encoding left files: %v (%v)", files, err)
	}
	startup.Startup = runner.Result{}
	if _, err := startup.publish(dir); err != nil {
		t.Fatalf("failed write left a partial result: %v", err)
	}
}

func TestRunHangup(t *testing.T) {
	// Isolate SIGHUP so a regression cannot terminate the test suite.
	if server := os.Getenv("BENCH_HUP_SERVER"); server != "" {
		if err := run([]string{"run", "--binary", server, "--profile", "tiny"}); !errors.Is(err, context.Canceled) {
			t.Fatalf("run: %v", err)
		}
		return
	}
	dir := t.TempDir()
	server := filepath.Join(dir, "server")
	pidPath := filepath.Join(dir, "pid")
	script := "#!/bin/bash\necho \"$$\" > \"${BENCH_PID}\"\nkill -HUP \"${PPID}\"\nexec sleep 10\n"
	if err := os.WriteFile(server, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestRunHangup$")
	cmd.Env = append(cmd.Environ(), "BENCH_HUP_SERVER="+server, "BENCH_PID="+pidPath)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("benchmark subprocess: %v: %s", err, out)
	}
	data, err := os.ReadFile(pidPath)
	if err != nil {
		t.Fatal(err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil || pid <= 0 || !errors.Is(syscall.Kill(pid, 0), syscall.ESRCH) {
		t.Fatalf("server PID %q not reaped on SIGHUP", data)
	}
}

func TestBinaryPathErrors(t *testing.T) {
	dir := t.TempDir()
	missing := filepath.Join(dir, "missing")
	err := run([]string{"run", "--binary", missing})
	if err == nil || strings.Contains(err.Error(), dir) || !strings.Contains(err.Error(), "--binary") {
		t.Fatalf("expected a path-free --binary diagnostic: %v", err)
	}
	err = run([]string{"run", "--binary", missing, "--suite=reload", "--dnspyre", missing})
	if err == nil || !strings.Contains(err.Error(), "--change-percent") {
		t.Fatalf("metadata masked a flag diagnostic: %v", err)
	}
}

func TestMetadataFailureBeforeLoad(t *testing.T) {
	dir := t.TempDir()
	missing := filepath.Join(dir, "private-server")
	for _, suite := range []string{"capacity", "soak", "all"} {
		err := run([]string{"run", "--suite", suite, "--binary", missing, "--dnspyre", os.Args[0], "--output", dir})
		if err == nil || !strings.Contains(err.Error(), "benchmark metadata") || strings.Contains(err.Error(), dir) {
			t.Fatalf("%s: expected metadata failure before measurement: %v", suite, err)
		}
	}
	if files, err := os.ReadDir(dir); err != nil || len(files) != 0 {
		t.Fatalf("metadata failure published artifacts: %v (%v)", files, err)
	}
}

func TestDNSPyrePathErrors(t *testing.T) {
	dir := t.TempDir()
	for _, path := range []string{dir, filepath.Join(dir, "missing")} {
		err := run([]string{"run", "--suite=all", "--dnspyre", path})
		if err == nil || !strings.Contains(err.Error(), "--dnspyre:") || strings.Contains(err.Error(), dir) {
			t.Fatalf("expected a path-free --dnspyre diagnostic: %v", err)
		}
	}
}

func TestRunFlags(t *testing.T) {
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"--suite", "unknown"}, "unknown suite"},
		{[]string{"--binary=missing", "--profile=unknown"}, "unknown profile"},
		{[]string{"--binary=missing", "--mode=unknown"}, "unknown mode"},
		{[]string{"--suite", "capacity", "--rate", "0"}, "--rate"},
		{[]string{"--suite", "capacity", "--rate", "101", "--max-rate", "100"}, "--max-rate"},
		{[]string{"--suite", "capacity", "--ecs=false"}, "requires ECS"},
		{[]string{"--suite", "reload"}, "--change-percent"},
		{[]string{"--suite", "reload", "--change-percent=2"}, "--change-percent"},
		{[]string{"--suite", "reload", "--change-percent=0"}, "--dnspyre is required"},
		{[]string{"--suite", "soak", "--rate=0"}, "--rate"},
		{[]string{"--suite", "soak", "--scenario=direct"}, "mixed"},
		{[]string{"--suite", "soak", "--max-rate=10"}, "--max-rate"},
		{[]string{"--suite", "all", "--change-percent=0"}, "--change-percent"},
		{[]string{"--suite", "all"}, "--dnspyre is required"},
		{[]string{"--suite", "all", "--dnspyre", t.TempDir()}, "--dnspyre:"},
		{[]string{"--suite", "all", "--dnspyre", os.Args[0], "--concurrency=2"}, "capacity: mixed"},
		{[]string{"--suite", "all", "--dnspyre", os.Args[0], "--rate=4", "--profile=medium"}, "at least 5"},
		{[]string{"--suite", "all", "--dnspyre", os.Args[0], "--scenario=mixed", "--rate=1"}, "throughput: mixed"},
		{[]string{"--suite", "all", "--dnspyre", os.Args[0], "--duration=0"}, "--duration"},
		{[]string{"--suite", "all", "--dnspyre", os.Args[0], "--scenario=direct"}, "reload requires --scenario mixed"},
		{[]string{"--suite", "all", "--dnspyre", os.Args[0], "--scenario=direct", "--profile=tiny"}, "--binary is required"},
		{[]string{"--suite", "reload", "--dnspyre", os.Args[0], "--change-percent=0", "--scenario=direct"}, "reload requires --scenario mixed"},
		{[]string{"--scenario", "mixed"}, "requires --suite throughput"},
		{[]string{"--suite", "throughput"}, "--dnspyre is required"},
		{[]string{"--suite", "throughput", "--scenario", "mixed", "--ecs=false"}, "requires ECS"},
		{[]string{"--suite", "throughput", "--scenario", "direct", "--ecs"}, "requires ECS"},
		{[]string{"--suite", "throughput", "--scenario", "other"}, "unknown scenario"},
		{[]string{"--suite", "throughput", "--transport", "tls"}, "--transport"},
		{[]string{"--suite", "throughput", "--distribution", "other"}, "--distribution"},
		{[]string{"--suite", "throughput", "--duration", "0"}, "--duration"},
		{[]string{"--suite", "throughput", "--warmup=-1s"}, "--warmup"},
		{[]string{"--suite", "throughput", "--concurrency=0"}, "--concurrency"},
		{[]string{"--suite", "throughput", "--rate=-1"}, "--rate"},
		{[]string{"--suite", "throughput", "--scenario", "mixed", "--dnspyre", os.Args[0], "--distribution", "uniform", "--transport", "tcp", "--concurrency", "3", "--rate", "0", "--duration", "1s", "--warmup", "0"}, "--binary is required"},
		{[]string{"--ecs=invalid"}, "invalid boolean"},
		{[]string{"--suite", "startup", "--profile", "tiny", "--mode", "alias", "--seed", "1", "--ecs"}, "--binary is required"},
	} {
		if err := run(append([]string{"run"}, tc.args...)); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("run %v: got %v, want %q", tc.args, err, tc.want)
		}
	}
}

func TestSuitePlan(t *testing.T) {
	flags := flag.NewFlagSet("run", flag.ContinueOnError)
	cmd := runOptions{suite: "all", maxRate: 100000, load: runner.ThroughputOptions{
		DNSPyre: os.Args[0], Scenario: "direct", Transport: "udp", Concurrency: 3, Duration: 10 * time.Second,
	}}
	opts := runner.Options{Profile: "small"}
	plan, err := cmd.plan(flags, opts)
	if err != nil || len(plan) != 6 {
		t.Fatalf("all: %v (%v)", plan, err)
	}
	for i, name := range []string{"startup", "throughput", "capacity", "reload", "reload", "reload"} {
		if plan[i].suite != name {
			t.Fatalf("step %d: got %s, want %s", i, plan[i].suite, name)
		}
	}
	if cfg := plan[1].load; cfg.Scenario != "direct" || cfg.Rate != 0 || cfg.Duration != 10*time.Second {
		t.Fatalf("throughput defaults: %+v", cfg)
	}
	if cfg := plan[2].load; cfg.Scenario != "mixed" || cfg.Rate != 1000 || cfg.Duration != 30*time.Second {
		t.Fatalf("capacity defaults: %+v", cfg)
	}
	for i, p := range []int{0, 1, 100} {
		step := plan[i+3]
		if step.percent != p || step.load.Scenario != "mixed" || step.load.Rate != 1000 || step.load.Duration != 10*time.Second {
			t.Fatalf("reload %d: %+v", p, step)
		}
	}
	cmd.suite = "soak"
	plan, err = cmd.plan(flags, opts)
	if err != nil || len(plan) != 1 || plan[0].load.Scenario != "mixed" || plan[0].load.Rate != 100 || plan[0].load.Duration != time.Hour {
		t.Fatalf("soak defaults: %v (%v)", plan, err)
	}
	cmd.suite = "all"
	flags.IntVar(&cmd.load.Rate, "rate", 0, "")
	flags.DurationVar(&cmd.load.Duration, "duration", 0, "")
	if err := flags.Parse([]string{"--rate=100000", "--duration=2s"}); err != nil {
		t.Fatal(err)
	}
	plan, err = cmd.plan(flags, opts)
	if err != nil {
		t.Fatal(err)
	}
	for _, step := range plan[1:] {
		if step.load.Rate != cmd.maxRate || step.load.Duration != 2*time.Second {
			t.Errorf("lost explicit load flags: %+v", step)
		}
	}
}

func TestInvalidProbePublication(t *testing.T) {
	for _, suite := range []string{"startup", "throughput", "reload", "soak", "all"} {
		t.Run(suite, func(t *testing.T) {
			dir := t.TempDir()
			step := runOptions{suite: suite}
			if suite == "all" {
				step.suite, step.percent = "reload", 100
			}
			failed := runner.Result{
				Dataset:    dataset.Manifest{Version: 1, Profile: "tiny", Mode: "alias", Seed: 37, ContentSHA256: "dataset-hash"},
				GOMAXPROCS: 7, ECS: suite != "throughput", StartupNS: 456,
			}
			failed.Ready.ServerVersion = "v1.2.3"
			failed.Ready.GoVersion = "go1.27.4"
			failed.Preflight.CPUSeconds = new(math.NaN()) // Partial snapshots must not reach the encoder.
			want := runner.Reproduction{Dataset: failed.Dataset, GOMAXPROCS: 7, ECS: failed.ECS}
			if step.suite != "startup" {
				cfg := runner.ThroughputOptions{
					Scenario: "mixed", Distribution: "hotspot", Transport: "tcp",
					Concurrency: 5, Rate: 123, Duration: 3 * time.Second, Warmup: time.Second,
				}
				if suite == "throughput" {
					cfg.Scenario, cfg.Distribution, cfg.Rate = "direct", "uniform", 0
				}
				want.ThroughputOptions, want.QType, want.QuerySHA256 = &cfg, "A", "query-hash"
				failed.Throughput = &runner.ThroughputResult{ThroughputOptions: cfg, QType: "A", QuerySHA256: "query-hash"}
				failed.Throughput.DNSPyre = filepath.Join(dir, "private-client")
			}
			if step.suite == "reload" {
				failed.Reload = &runner.ReloadResult{Percent: step.percent}
				want.ChangePercent = &step.percent
			}
			steps := []runOptions{step}
			if suite == "all" {
				steps = []runOptions{{suite: "reload", percent: 1}, step}
			}
			r, err := runPlan(suite, steps, func(r *report, current runOptions) error {
				switch current.suite {
				case "startup":
					r.Startup = failed
				case "throughput":
					r.Throughput = failed
				case "reload":
					if current.percent == 1 {
						r.Reload = append(r.Reload, runner.Result{StartupNS: 123, Reload: &runner.ReloadResult{Percent: 1}})
						return nil
					}
					r.Reload = append(r.Reload, failed)
				case "soak":
					r.soak = failed
				}
				return fmt.Errorf("preflight: private answer: %w", probe.ErrInvalidAnswer)
			})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := r.publish(dir); err == nil || !strings.Contains(err.Error(), "invalid_probe_answer") || strings.Contains(err.Error(), "private") {
				t.Fatalf("expected sanitized failure after publication: %v", err)
			}
			checkServerVersion(t, dir, `"v1.2.3"`, `"go1.27.4"`)
			data := readArtifacts(t, dir, suite, "INVALID")
			var got struct {
				probeFailure
				Reload []runner.Result
			}
			dec := json.NewDecoder(bytes.NewReader(data))
			dec.DisallowUnknownFields()
			if err := dec.Decode(&got); err != nil {
				t.Fatal(err)
			}
			wantFailure := probeFailure{
				Suite: step.suite, Status: "INVALID", InvalidReasons: []string{"invalid_probe_answer"},
				ChangePercent: want.ChangePercent, Reproduction: &want,
			}
			if !reflect.DeepEqual(got.probeFailure, wantFailure) {
				t.Fatalf("unexpected probe evidence: %s", data)
			}
			if suite == "all" && (len(got.Reload) != 1 || got.Reload[0].StartupNS != 123) {
				t.Fatalf("expected only the completed reload: %s", data)
			}
		})
	}
}

func TestAllStopsAtFirstInvalid(t *testing.T) {
	steps := []runOptions{{suite: "startup"}, {suite: "throughput"}, {suite: "capacity"}}
	r, err := runPlan("all", steps, func(r *report, step runOptions) error {
		switch step.suite {
		case "startup":
			r.Startup.StartupNS = 123
		case "throughput":
			r.Throughput.Throughput = &runner.ThroughputResult{InvalidReasons: []string{"postflight_invalid_answer"}}
		default:
			return errors.New("later step must not run")
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if _, err := r.publish(dir); err == nil {
		t.Fatal("invalid throughput did not fail all")
	}
	data := readArtifacts(t, dir, "all", "INVALID")
	if !strings.Contains(string(data), `"startup_ns":123`) || !strings.Contains(string(data), "postflight_invalid_answer") ||
		strings.Contains(string(data), `"capacity"`) || strings.Contains(string(data), `"reload"`) {
		t.Fatalf("unexpected partial report: %s", data)
	}
}

func TestInvalidBeforeShutdownFailure(t *testing.T) {
	for _, tc := range []struct{ suite, step, reason string }{
		{"throughput", "throughput", "postflight_invalid_answer"},
		{"throughput", "throughput", "warmup_invalid_answer"},
		{"all", "throughput", "postflight_invalid_answer"},
		{"capacity", "capacity", "unexpected_rcode"},
		{"all", "capacity", "invalid_probe_answer"},
		{"reload", "reload", "reload_invalid"},
		{"soak", "soak", "soak_invalid"},
		{"all", "reload", "invalid_probe_answer"},
	} {
		t.Run(tc.suite+"/"+tc.step, func(t *testing.T) {
			stop := &runner.ShutdownError{Err: errors.New("exit status 17")}
			steps := []runOptions{{suite: tc.step}, {suite: "unreachable"}}
			if tc.suite == "all" {
				steps = append([]runOptions{{suite: "startup"}}, steps...)
			}
			r, err := runPlan(tc.suite, steps, func(r *report, step runOptions) error {
				reasons := []string{tc.reason}
				switch step.suite {
				case "startup":
					r.Startup.StartupNS = 123
					return nil
				case "throughput":
					if tc.reason == "warmup_invalid_answer" {
						r.Throughput.Throughput = &runner.ThroughputResult{QuerySHA256: "query-hash"}
						r.Throughput.Ready.CPUSeconds = new(math.NaN()) // No partial measurement may reach JSON.
						return errors.Join(fmt.Errorf("private: %w", runner.ErrWarmupAnswer), stop)
					}
					r.Throughput.Throughput = &runner.ThroughputResult{InvalidReasons: reasons}
				case "capacity":
					r.Capacity = runner.CapacityResult{Status: "INVALID", InvalidReasons: reasons}
				case "reload":
					if tc.reason == "invalid_probe_answer" {
						r.Reload = append(r.Reload, runner.Result{})
						return errors.Join(fmt.Errorf("private: %w", probe.ErrInvalidAnswer), stop)
					}
					r.Reload = []runner.Result{{Reload: &runner.ReloadResult{InvalidReasons: reasons}}}
				case "soak":
					r.soak.Soak = &runner.SoakResult{InvalidReasons: reasons}
				default:
					t.Fatal("continued after shutdown failure")
				}
				return stop
			})
			if err != nil {
				t.Fatalf("rejected before publication: %v", err)
			}
			dir := t.TempDir()
			_, err = r.publish(dir)
			if !errors.Is(err, stop) || !strings.Contains(err.Error(), tc.reason) || strings.Contains(err.Error(), "private") {
				t.Fatalf("expected invalid verdict and shutdown error: %v", err)
			}
			data := readArtifacts(t, dir, tc.suite, "INVALID")
			body := string(data)
			if !json.Valid(data) || !strings.Contains(body, tc.reason) || strings.Contains(body, "private") {
				t.Fatalf("unexpected evidence: %s", body)
			}
			if tc.reason == "warmup_invalid_answer" && !strings.Contains(body, `"query_sha256":"query-hash"`) {
				t.Fatalf("missing warmup reproduction inputs: %s", body)
			}
			if tc.suite == "all" && !strings.Contains(body, `"startup_ns":123`) {
				t.Fatalf("lost completed startup: %s", body)
			}
			if tc.suite == "all" && tc.step == "reload" && strings.Contains(body, `"reload":[`) {
				t.Fatalf("published incomplete reload: %s", body)
			}
		})
	}
}

func TestNoPublicationOnMeasurementFailure(t *testing.T) {
	for _, failure := range []error{errors.New("missing metrics"), &runner.ShutdownError{Err: errors.New("signal: killed")}} {
		r, err := runPlan("reload", []runOptions{{suite: "reload"}}, func(r *report, _ runOptions) error {
			r.Reload = append(r.Reload, runner.Result{})
			return failure
		})
		if !errors.Is(err, failure) || len(r.Reload) != 0 {
			t.Fatalf("published incomplete measurement: %+v (%v)", r, err)
		}
	}
}

func TestSuiteOutput(t *testing.T) {
	invalid := runner.CapacityResult{Status: "INVALID", InvalidReasons: []string{"invalid_probe_answer"}}
	for _, r := range []report{
		{name: "capacity", Capacity: invalid},
		{name: "reload", Reload: []runner.Result{{Reload: &runner.ReloadResult{InvalidReasons: []string{"reload_invalid"}}}}},
		{name: "soak", soak: runner.Result{Soak: &runner.SoakResult{InvalidReasons: []string{"soak_invalid"}}}},
		{name: "all", Capacity: invalid},
	} {
		dir := t.TempDir()
		if _, err := r.publish(dir); err == nil || !strings.Contains(err.Error(), "invalid "+r.name+" measurement") {
			t.Fatalf("%s invalid result: %v", r.name, err)
		}
		data := readArtifacts(t, dir, r.name, "INVALID")
		if r.name == "all" && (!strings.Contains(string(data), "invalid_probe_answer") || strings.Contains(string(data), `"soak"`)) {
			t.Fatalf("unexpected all report: %s", data)
		}
	}
	for _, r := range []report{
		{name: "capacity", Capacity: runner.CapacityResult{Status: "INCONCLUSIVE"}},
		{name: "all", Capacity: runner.CapacityResult{Status: "INCONCLUSIVE"}},
		{name: "reload", Reload: []runner.Result{{Reload: &runner.ReloadResult{ContinuityReason: "insufficient_traffic_evidence_before_reload_success"}}}},
	} {
		dir := t.TempDir()
		if _, err := r.publish(dir); err != nil {
			t.Fatalf("%s treated performance as an invalid answer: %v", r.name, err)
		}
		readArtifacts(t, dir, r.name, "INCONCLUSIVE")
	}
}

func TestRejectInvalidInputs(t *testing.T) {
	out := t.TempDir()
	for _, args := range [][]string{
		{}, {"run"},
		{"generate"}, {"generate", "--output", out, "extra"},
		{"generate", "--profile", "invalid", "--output", out},
		{"generate", "--mode", "pruned", "--output", out},
		{"generate", "--seed", "bad", "--output", out},
	} {
		if err := run(args); err == nil {
			t.Errorf("accepted %v", args)
		}
	}
	path := filepath.Join(out, "named.conf")
	if err := os.WriteFile(path, []byte("keep"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := run([]string{"generate", "--output", out}); err == nil {
		t.Fatal("accepted non-empty output")
	}
	if got, err := os.ReadFile(path); err != nil || string(got) != "keep" {
		t.Fatalf("existing file changed: %q %v", got, err)
	}
}
