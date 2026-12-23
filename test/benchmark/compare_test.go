package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"reflect"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/chenwei791129/ShadowDNS/test/benchmark/artifact"
	"github.com/chenwei791129/ShadowDNS/test/benchmark/compare"
	"github.com/chenwei791129/ShadowDNS/test/benchmark/dataset"
	"github.com/chenwei791129/ShadowDNS/test/benchmark/probe"
	"github.com/chenwei791129/ShadowDNS/test/benchmark/runner"
)

// Use distinct fingerprints without ever launching a server or load generator.
func compareArgs(t *testing.T) []string {
	t.Helper()
	dir := t.TempDir()
	args := []string{"--output", filepath.Join(dir, "private-output")}
	for _, name := range []string{"baseline", "candidate", "dnspyre"} {
		path := filepath.Join(dir, "private-"+name)
		if err := os.WriteFile(path, []byte(name), 0o700); err != nil {
			t.Fatal(err)
		}
		args = append(args, "--"+name, path)
	}
	return args
}

func TestComparePresets(t *testing.T) {
	args := compareArgs(t)
	standard := []string{"direct", "cname", "mixed"}
	for _, tc := range []struct {
		preset, profile  string
		warmup, duration time.Duration
		rounds           int
		modes, scenarios []string
	}{
		{"quick", "small", 10 * time.Second, 30 * time.Second, 1, []string{"alias"}, []string{"mixed"}},
		{"standard", "medium", 30 * time.Second, time.Minute, 3, []string{"alias"}, standard},
		{"full", "large", 30 * time.Second, 3 * time.Minute, 3, []string{"alias", "standalone"}, append(standard, "multi", "nxdomain", "nodata", "wildcard", "aaaa", "txt", "mx", "ns", "soa")},
	} {
		p, err := parseCompare(append(args, "--preset", tc.preset))
		if err != nil {
			t.Fatal(err)
		}
		var groups []compare.Group
		for _, mode := range tc.modes {
			for _, scenario := range tc.scenarios {
				groups = append(groups, compare.Group{Mode: mode, Scenario: scenario})
			}
		}
		if !reflect.DeepEqual(p.groups, groups) || p.opts.Profile != tc.profile || p.rounds != tc.rounds ||
			p.load.Warmup != tc.warmup || p.load.Duration != tc.duration || p.formal != (tc.preset != "quick") ||
			p.opts.Seed != 42 || p.opts.GOMAXPROCS != 0 || p.load.Transport != "udp" || p.load.Concurrency != 16 || p.load.Rate != 0 {
			t.Errorf("%s: unexpected plan %+v", tc.preset, p)
		}
	}
	for _, flag := range []string{"--profile=tiny", "--warmup=0", "--duration=1s", "--rounds=1", "--concurrency=17", "--rate=100"} {
		p, err := parseCompare(append(args, flag))
		if err != nil || p.preset != "standard" || p.formal {
			t.Errorf("%s: expected informal standard, got %+v (%v)", flag, p, err)
		}
	}
	p, err := parseCompare(append(args, "--candidate", args[3], "--gomaxprocs=2", "--rounds=3", "--duration=60s"))
	if err != nil || !p.formal || p.opts.GOMAXPROCS != 2 || p.baseline != p.candidate {
		t.Fatalf("explicit defaults and A/A should be allowed: %+v (%v)", p, err)
	}
}

func TestCompareRejectsInvalidInputsBeforeMeasurement(t *testing.T) {
	args := append([]string{"compare"}, compareArgs(t)...)
	for _, flag := range []string{
		"--baseline=", "--candidate=", "--dnspyre=", "--candidate=private-missing", "--baseline=private-missing",
		"--preset=private-preset", "--profile=private-profile", "--rounds=0", "--duration=0", "--warmup=-1s",
		"--gomaxprocs=-1", "--gomaxprocs=0", "--rate=4", "--concurrency=4", "--transport=tcp", "--seed=private-seed", "private-extra",
	} {
		if err := run(append(args, flag)); err == nil || strings.Contains(err.Error(), "private") {
			t.Errorf("%s: expected a path-free validation error, got %v", flag, err)
		}
	}
	if _, err := os.Stat(args[2]); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("invalid flags prepared output: %v", err)
	}
}

func TestCompareRejectsNonExecutableAndFIFO(t *testing.T) {
	args := append([]string{"compare"}, compareArgs(t)...)
	dir := t.TempDir()
	file, fifo := filepath.Join(dir, "private-file"), filepath.Join(dir, "private-fifo")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(fifo, 0o700); err != nil {
		t.Fatal(err)
	}
	checkCompareCleanup(t)
	for _, flag := range []string{"--baseline", "--candidate", "--dnspyre"} {
		for _, path := range []string{file, fifo} {
			if err := run(append(args, flag, path)); err == nil || strings.Contains(err.Error(), "private") {
				t.Fatalf("%s: expected path-free rejection, got %v", flag, err)
			}
		}
	}
	if _, err := os.Stat(args[2]); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("invalid file prepared output: %v", err)
	}
}

func compareFile(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func checkCompareCleanup(t *testing.T) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("TMPDIR", dir)
	t.Cleanup(func() {
		if files, err := os.ReadDir(dir); err != nil || len(files) != 0 {
			t.Errorf("comparison left temporary files: %v (%v)", files, err)
		}
	})
}

func TestCompareSerialPairs(t *testing.T) {
	args := compareArgs(t)
	t.Chdir(t.TempDir())
	child := filepath.Join(filepath.Dir(args[3]), "child")
	if err := os.Mkdir(child, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(child, "link"); err != nil {
		t.Fatal(err)
	}
	checkCompareCleanup(t)
	root, err := filepath.EvalSymlinks(os.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(root, "tmp"); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TMPDIR", "tmp/../"+filepath.Base(root))
	p, err := parseCompare(append(args, "--baseline=link/../private-baseline", "--seed=37", "--gomaxprocs=2", "--profile=tiny", "--warmup=0", "--duration=1s"))
	if err != nil {
		t.Fatal(err)
	}
	var calls int
	r, err := p.run(t.Context(), func(_ context.Context, opts runner.Options, cfg runner.ThroughputOptions) (runner.Result, error) {
		if calls == 1 {
			// Rebuild all three inputs between the first two measurements.
			for _, path := range []string{p.baseline, p.candidate, p.load.DNSPyre} {
				if err := os.WriteFile(path, []byte("rebuilt"), 0o700); err != nil {
					t.Fatal(err)
				}
			}
		}
		for _, path := range []string{opts.Binary, cfg.DNSPyre} {
			if !filepath.IsAbs(path) || filepath.Dir(filepath.Dir(path)) != root {
				t.Fatalf("copy outside physical TMPDIR: %q", path)
			}
		}
		binary, client := compareFile(t, opts.Binary), compareFile(t, cfg.DNSPyre)
		wantBinary := []string{"baseline", "candidate", "candidate", "baseline", "baseline", "candidate"}[calls%6]
		if binary != wantBinary || client != "dnspyre" {
			t.Fatalf("call %d: got %q and %q, want %q and dnspyre", calls, binary, client, wantBinary)
		}
		if opts.Profile != "tiny" || opts.Mode != "alias" || opts.Seed != 37 || opts.GOMAXPROCS != 2 || !opts.Quiet ||
			cfg.Scenario != []string{"direct", "cname", "mixed"}[calls/6] || cfg.Warmup != 0 || cfg.Duration != time.Second || cfg.Transport != "udp" {
			t.Fatalf("unexpected inputs at call %d: %+v %+v", calls, opts, cfg)
		}
		calls++
		m := runner.Result{StartupNS: int64(calls), Throughput: &runner.ThroughputResult{ThroughputOptions: cfg}}
		m.Ready.ServerVersion = "dev"
		if binary == "candidate" {
			m.Ready.ServerVersion = "v1.2.3"
		}
		return m, nil
	})
	if err != nil || calls != 18 || r.Formal || r.Verdict != "INCONCLUSIVE" || len(r.Rounds) != 9 {
		t.Fatalf("unexpected comparison: %d calls, %s (%v)", calls, r.Verdict, err)
	}
	for i, pair := range r.Rounds {
		first, second := pair.Baseline, pair.Candidate
		if i%3 == 1 {
			first, second = second, first
		}
		if pair.Round != i%3+1 || pair.Order != []string{"AB", "BA", "AB"}[i%3] || pair.Scenario != p.groups[i/3].Scenario || pair.Mode != "alias" ||
			first.StartupNS != int64(2*i+1) || second.StartupNS != int64(2*i+2) {
			t.Fatalf("pair %d lost order or identities: %+v", i, pair)
		}
	}
	readArtifacts(t, p.output, "compare", "INCONCLUSIVE")
	data, err := os.ReadFile(filepath.Join(p.output, "result.json"))
	if err != nil || bytes.Contains(data, []byte("private-")) {
		t.Fatalf("missing or unsafe report: %v", err)
	}
	var doc struct {
		Metadata artifact.Metadata
		Result   compareResult
	}
	if err := json.Unmarshal(data, &doc); err != nil {
		t.Fatal(err)
	}
	a, b := doc.Result.BaselineTool, doc.Result.CandidateTool
	if doc.Metadata.DNSPyre == nil || doc.Metadata.DNSPyre.SHA256 != fmt.Sprintf("%x", sha256.Sum256([]byte("dnspyre"))) ||
		!reflect.DeepEqual(a, doc.Metadata.Server) || a.SHA256 != fmt.Sprintf("%x", sha256.Sum256([]byte("baseline"))) ||
		b.SHA256 != fmt.Sprintf("%x", sha256.Sum256([]byte("candidate"))) || a.Version == nil || *a.Version != "dev" || b.Version == nil || *b.Version != "v1.2.3" {
		t.Fatalf("wrong fingerprints: %+v %+v", a, b)
	}
	if _, err := p.run(t.Context(), nil); !errors.Is(err, os.ErrExist) {
		t.Fatalf("must refuse existing output before running: %v", err)
	}
}

func TestCompareHTMLFailureKeepsPublishedDir(t *testing.T) {
	p, err := parseCompare(append(compareArgs(t), "--preset=quick"))
	if err != nil {
		t.Fatal(err)
	}
	r, err := p.run(t.Context(), func(context.Context, runner.Options, runner.ThroughputOptions) (runner.Result, error) {
		// Occupy the HTML destination after prepareOutput has checked it.
		if err := os.WriteFile(filepath.Join(p.output, "report.html"), nil, 0o600); err != nil {
			t.Fatal(err)
		}
		return runner.Result{}, nil
	})
	data, readErr := os.ReadFile(filepath.Join(p.output, "result.json"))
	if readErr != nil || !json.Valid(data) {
		t.Fatalf("missing or invalid JSON: %v", readErr)
	}
	dir, resolveErr := filepath.EvalSymlinks(p.output)
	if resolveErr != nil || !errors.Is(err, os.ErrExist) || r.publishedDir != dir {
		t.Fatalf("expected published JSON and HTML error, got dir %q (%v)", r.publishedDir, err)
	}
}

func completeMeasurement(opts runner.Options, cfg runner.ThroughputOptions) runner.Result {
	load := &runner.ThroughputResult{ThroughputOptions: cfg, Delivery: "unlimited", QuerySHA256: "query-hash",
		ServerCPUCores: new(1.0), ServerPeakRSS: new(uint64(100))}
	load.Client.CompletedQPS, load.Client.P99NS = 100, new(int64(100))
	return runner.Result{GOMAXPROCS: 2, StartupNS: 100, Throughput: load,
		Dataset: dataset.Manifest{Mode: opts.Mode, ContentSHA256: "dataset-hash"},
		RSS:     runner.Memory{Idle: new(uint64(100))}}
}

func TestCompareVerdictExit(t *testing.T) {
	for _, tc := range []struct {
		preset, verdict string
		startup         int64
		qps             float64
		wrong           bool
	}{
		{"standard", "PASS", 100, 100, false},
		{"standard", "WARN", 120, 100, false},
		{"standard", "FAIL", 100, 90, false},
		{"quick", "INCONCLUSIVE", 100, 90, false},
		{"quick", "FAIL", 100, 100, true},
	} {
		p, err := parseCompare(append(compareArgs(t), "--preset", tc.preset))
		if err != nil {
			t.Fatal(err)
		}
		r, err := p.run(t.Context(), func(_ context.Context, opts runner.Options, cfg runner.ThroughputOptions) (runner.Result, error) {
			m := completeMeasurement(opts, cfg)
			if compareFile(t, opts.Binary) == "candidate" {
				m.StartupNS, m.Throughput.Client.CompletedQPS = tc.startup, tc.qps
				if tc.wrong {
					m.Throughput.InvalidReasons = []string{"postflight_invalid_answer"}
				}
			}
			return m, nil
		})
		if r.Verdict != tc.verdict || (err != nil) != (tc.verdict == "FAIL") {
			t.Fatalf("%s: want %s, got %+v (%v)", tc.preset, tc.verdict, r.Decision, err)
		}
		readArtifacts(t, p.output, "compare", tc.verdict)
	}
}

// The baseline exits before readiness, so no DNS load is generated.
func TestCompareFailedCLI(t *testing.T) {
	if binary := os.Getenv("BENCH_COMPARE_FALSE"); binary != "" {
		os.Args = []string{"benchmark", "compare", "--preset=quick", "--profile=tiny", "--baseline", binary,
			"--candidate", binary, "--dnspyre", binary, "--output", os.Getenv("BENCH_COMPARE_OUTPUT")}
		main()
		return
	}
	binary, err := exec.LookPath("false")
	if err != nil {
		t.Fatal(err)
	}
	for _, output := range []string{"", "private-output"} {
		cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestCompareFailedCLI$")
		cmd.Dir = t.TempDir()
		cmd.Env = append(os.Environ(), "BENCH_COMPARE_FALSE="+binary, "BENCH_COMPARE_OUTPUT="+output)
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		stdout, err := cmd.Output()
		if exit, ok := errors.AsType[*exec.ExitError](err); !ok || exit.ExitCode() != 1 ||
			!strings.Contains(stderr.String(), "measurement_failed") || strings.Contains(stderr.String(), binary) {
			t.Fatalf("expected a sanitized measurement error, got %v: %s", err, stderr.String())
		}
		dir, ok := strings.CutPrefix(strings.TrimSpace(string(stdout)), "Comparison: INCONCLUSIVE\nBenchmark results: ")
		if !ok || (output == "" && !strings.HasPrefix(dir, "benchmark-results/compare-")) || (output != "" && dir != output) {
			t.Fatalf("missing results directory: %q", stdout)
		}
		if strings.Contains(stderr.String(), dir) {
			t.Fatal("private output path in stderr")
		}
		path := filepath.Join(cmd.Dir, dir)
		readArtifacts(t, path, "compare", "INCONCLUSIVE")
		for _, name := range []string{"result.json", "report.html"} {
			data, err := os.ReadFile(filepath.Join(path, name))
			if err != nil {
				t.Fatal(err)
			}
			if bytes.Contains(data, []byte(dir)) || bytes.Contains(data, []byte(binary)) {
				t.Fatalf("private path in %s", name)
			}
		}
	}
}

func TestCompletedSideInterruptedAfterMeasurement(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	group := compare.Group{Scenario: "direct", Mode: "alias"}
	pair := compare.Pair{Scenario: group.Scenario, Mode: group.Mode}
	result := &runner.Result{StartupNS: 123, Throughput: &runner.ThroughputResult{InvalidReasons: []string{"unexpected_rcode"}}}
	pair.Candidate = recordSide(ctx, &pair, "candidate", result, &runner.ShutdownError{Err: ctx.Err()})
	decision := compare.Evaluate([]compare.Pair{pair}, []compare.Group{group}, 1, false)
	if decision.Verdict != "FAIL" || pair.Candidate != result || !reflect.DeepEqual(pair.InvalidReasons, []string{"interrupted"}) {
		t.Fatalf("lost completed result or interruption: %+v, %+v", pair, decision)
	}
}

// A signal while the server shuts down can arrive after its measurement has succeeded.
func TestCompareInterruptedDuringShutdown(t *testing.T) {
	for _, tc := range []struct {
		name, preset, side, verdict string
		signal                      syscall.Signal
		wrong                       bool
	}{
		{"quick last side", "quick", "candidate", "INCONCLUSIVE", syscall.SIGTERM, false},
		{"standard last side", "standard", "candidate", "INCONCLUSIVE", syscall.SIGINT, false},
		{"first side", "quick", "baseline", "INCONCLUSIVE", syscall.SIGINT, false},
		{"wrong answer", "quick", "candidate", "FAIL", syscall.SIGTERM, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, err := parseCompare(append(compareArgs(t), "--preset", tc.preset))
			if err != nil {
				t.Fatal(err)
			}
			ctx, stop := signal.NotifyContext(t.Context(), tc.signal)
			defer stop()
			calls, interruptAt := 0, len(p.groups)*p.rounds*2
			if tc.side == "baseline" {
				interruptAt = 1
			}
			r, err := p.run(ctx, func(_ context.Context, opts runner.Options, cfg runner.ThroughputOptions) (runner.Result, error) {
				calls++
				m := completeMeasurement(opts, cfg)
				if calls == interruptAt {
					if tc.wrong {
						m.Throughput.InvalidReasons = []string{"postflight_invalid_answer"}
					}
					if err := syscall.Kill(os.Getpid(), tc.signal); err != nil {
						t.Fatal(err)
					}
					<-ctx.Done()
				}
				return m, nil
			})
			if err == nil || !strings.Contains(err.Error(), "interrupted") || r.Verdict != tc.verdict || calls != interruptAt {
				t.Fatalf("want interrupted %s after %d calls, got %s after %d (%v)", tc.verdict, interruptAt, r.Verdict, calls, err)
			}
			pair := r.Rounds[len(r.Rounds)-1]
			if pair.FailedSide != tc.side || !reflect.DeepEqual(pair.InvalidReasons, []string{"interrupted"}) ||
				pair.Baseline == nil || (pair.Candidate != nil) != (tc.side == "candidate") {
				t.Fatalf("lost completed result or interruption: %+v", pair)
			}
			readArtifacts(t, p.output, "compare", tc.verdict)
		})
	}
}

func TestCompareAbortedPair(t *testing.T) {
	for _, tc := range []struct {
		preset, reason, verdict string
	}{
		{"quick", "wrong_answer", "FAIL"},
		{"quick", "warmup_invalid_answer", "FAIL"},
		{"quick", "measurement_failed", "INCONCLUSIVE"},
		{"quick", "interrupted", "INCONCLUSIVE"},
		{"quick", "shutdown_failed", "INCONCLUSIVE"},
		{"standard", "interrupted", "INCONCLUSIVE"},
		{"full", "shutdown_failed", "INCONCLUSIVE"},
	} {
		t.Run(tc.preset+"/"+tc.reason, func(t *testing.T) {
			p, err := parseCompare(append(compareArgs(t), "--preset", tc.preset))
			if err != nil {
				t.Fatal(err)
			}
			checkCompareCleanup(t)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			calls := 0
			r, err := p.run(ctx, func(_ context.Context, opts runner.Options, cfg runner.ThroughputOptions) (runner.Result, error) {
				calls++
				m := runner.Result{StartupNS: 123, Dataset: dataset.Manifest{Profile: opts.Profile, Mode: opts.Mode, Seed: opts.Seed},
					Throughput: &runner.ThroughputResult{ThroughputOptions: cfg, QuerySHA256: "query-hash"}}
				if calls == 1 {
					return m, nil
				}
				m.Ready.ServerVersion = "v1.2.3"
				if tc.reason == "shutdown_failed" {
					return m, &runner.ShutdownError{Err: errors.New("private-shutdown")}
				}
				m.Ready.CPUSeconds = new(math.NaN()) // Incomplete metrics must never reach JSON.
				switch tc.reason {
				case "wrong_answer":
					return m, fmt.Errorf("private-probe: %w", probe.ErrInvalidAnswer)
				case "warmup_invalid_answer":
					return m, errors.Join(fmt.Errorf("private-client: %w", runner.ErrWarmupAnswer), &runner.ShutdownError{Err: errors.New("private-shutdown")})
				case "interrupted":
					cancel()
					return m, ctx.Err()
				default:
					return m, errors.New("private-measurement")
				}
			})
			if err == nil || !strings.Contains(err.Error(), tc.reason) || strings.Contains(err.Error(), "private") || calls != 2 || len(r.Rounds) != 1 || r.Verdict != tc.verdict {
				t.Fatalf("unexpected outcome: %d calls, %s (%v)", calls, r.Verdict, err)
			}
			data := readArtifacts(t, p.output, "compare", tc.verdict)
			if bytes.Contains(data, []byte("private")) || r.CandidateTool.Version == nil || *r.CandidateTool.Version != "v1.2.3" {
				t.Fatal("leaked raw failure or lost observed version")
			}
			pair := r.Rounds[0]
			wantReasons := []string{tc.reason}
			if tc.reason == "warmup_invalid_answer" {
				wantReasons = []string{"wrong_answer", tc.reason}
			}
			if pair.Baseline == nil || pair.Baseline.StartupNS != 123 || (pair.Candidate != nil) != (tc.reason == "shutdown_failed") ||
				pair.FailedSide != "candidate" || !reflect.DeepEqual(pair.InvalidReasons, wantReasons) {
				t.Fatalf("unexpected partial pair: %+v", pair)
			}
			if tc.verdict == "FAIL" && (pair.Reproduction == nil || pair.Reproduction.QuerySHA256 != "query-hash" || pair.Reproduction.DNSPyre != "") {
				t.Fatal("missing sanitized reproduction inputs")
			}
		})
	}
}
