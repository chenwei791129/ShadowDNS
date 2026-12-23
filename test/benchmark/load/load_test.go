package load

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/chenwei791129/ShadowDNS/test/benchmark/dataset"
	"github.com/chenwei791129/ShadowDNS/test/benchmark/stats"
)

// Re-exec the test binary instead of sending any DNS traffic. Echo argv as the
// raw JSON report and the CSV filename as its contents to check input pairing.
func TestMain(m *testing.M) {
	if len(os.Args) < 2 || !strings.HasPrefix(os.Args[1], "--server=") {
		os.Exit(m.Run())
	}
	var csv string
	for _, arg := range os.Args {
		if value, ok := strings.CutPrefix(arg, "--csv="); ok {
			csv = value
		}
	}
	histogram, ok := os.LookupEnv("LOAD_CSV")
	if !ok {
		histogram = csv
	}
	if os.Getenv("LOAD_MISSING_CSV") == "" {
		if err := os.WriteFile(csv, []byte(histogram), 0o600); err != nil {
			os.Exit(2)
		}
	}
	if path := os.Getenv("LOAD_PID_FILE"); path != "" {
		if csv == "0.csv" {
			// Finish any report before letting the peer fail.
			if _, err := os.Stdout.WriteString(os.Getenv("LOAD_JSON")); err != nil {
				os.Exit(5)
			}
			if err := os.WriteFile(path, []byte(strconv.Itoa(os.Getpid())), 0o600); err != nil {
				os.Exit(3)
			}
			time.Sleep(10 * time.Second) // Must be killed by the parent.
			os.Exit(4)
		}
		// Fail only once the other client is running.
		waitPID(context.Background(), path)
		os.Exit(42)
	}
	if err := json.NewEncoder(os.Stdout).Encode(os.Args[1:]); err != nil {
		os.Exit(5)
	}
	os.Exit(0)
}

func waitPID(ctx context.Context, path string) {
	for ctx.Err() == nil {
		if data, err := os.ReadFile(path); err == nil && len(data) > 0 {
			return
		}
		time.Sleep(time.Millisecond)
	}
}

func config(t *testing.T) Config {
	t.Helper()
	dir := t.TempDir()
	bin := filepath.Join(dir, "fake dnspyre")
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(exe, bin); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "query list.txt")
	if err := os.WriteFile(path, []byte("example.test.\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	tmp := filepath.Join(dir, "temporary directory")
	if err := os.Mkdir(tmp, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TMPDIR", tmp)
	t.Cleanup(func() {
		if files, err := os.ReadDir(tmp); err != nil || len(files) != 0 {
			t.Errorf("client directory not cleaned: %v, %v", files, err)
		}
	})
	return Config{Binary: bin, QueryFile: path, Address: "127.0.0.1:5353", QType: "A",
		Transport: "udp", Concurrency: 5, Duration: 250 * time.Millisecond}
}

func TestRun(t *testing.T) {
	for _, transport := range []string{"udp", "tcp"} {
		t.Run(transport, func(t *testing.T) {
			cfg := config(t)
			want := [][]string{{"--concurrency=5", "--rate-limit=0"}}
			if transport == "tcp" {
				link := filepath.Join(t.TempDir(), "link")
				if err := os.Symlink(os.TempDir(), link); err != nil {
					t.Fatal(err)
				}
				t.Setenv("TMPDIR", link+"/../"+filepath.Base(os.TempDir()))
				cfg.Transport, cfg.Rate = "tcp", 7
				cfg.Views = []dataset.View{{ECS: "192.0.2.0/28"}, {ECS: "192.0.2.16/28"}, {ECS: "192.0.2.32/28"}}
				want = [][]string{
					{"--concurrency=2", "--rate-limit=3", "--tcp", "--ecs=192.0.2.0/28"},
					{"--concurrency=2", "--rate-limit=2", "--tcp", "--ecs=192.0.2.16/28"},
					{"--concurrency=1", "--rate-limit=2", "--tcp", "--ecs=192.0.2.32/28"},
				}
			}
			before := time.Now()
			got, err := Run(t.Context(), cfg)
			if err != nil {
				t.Fatal(err)
			}
			if got.Elapsed <= 0 || got.Elapsed > time.Since(before) || got.StartSkew < 0 || got.StartSkew >= got.Elapsed || (len(want) == 1 && got.StartSkew != 0) {
				t.Fatalf("elapsed %s, skew %s", got.Elapsed, got.StartSkew)
			}
			if got.CPUSeconds <= 0 || got.CPUCores != got.CPUSeconds/got.Elapsed.Seconds() || len(got.ProcessPeakRSSBytes) != len(want) || len(got.Inputs) != len(want) {
				t.Fatalf("invalid process measurements: %+v", got)
			}
			for i, input := range got.Inputs {
				csv := strconv.Itoa(i) + ".csv"
				var args []string
				if err := json.Unmarshal(input.JSON, &args); err != nil || string(input.CSV) != csv {
					t.Fatalf("client %d: %q, %v", i, input.CSV, err)
				}
				flags := append(want[i], "--server="+cfg.Address, "--type=A", "--duration=250ms", "--json", "--codes", "--csv="+csv,
					"--min=1ns", "--max=10s", "--precision=3", "--no-distribution", "--no-progress", "--no-color", "@"+cfg.QueryFile)
				slices.Sort(flags)
				slices.Sort(args)
				if !slices.Equal(args, flags) {
					t.Errorf("client %d: got %q, want %q", i, args, flags)
				}
			}
			data, err := json.Marshal(got)
			if err != nil || strings.Contains(string(data), "inputs") || strings.Contains(string(data), "Inputs") || strings.Contains(string(data), cfg.QueryFile) {
				t.Fatalf("unexpected report: %s, %v", data, err)
			}
		})
	}
}

func TestRejectInsufficientBudget(t *testing.T) {
	cfg := config(t)
	cfg.Views = []dataset.View{{ECS: "192.0.2.0/28"}, {ECS: "192.0.2.16/28"}}
	for _, budget := range [][2]int{{1, 0}, {2, 1}, {2, -1}} {
		cfg.Concurrency, cfg.Rate = budget[0], budget[1]
		if _, err := Run(t.Context(), cfg); err == nil {
			t.Errorf("accepted %v", budget)
		}
	}
}

func TestCompletedPeerSurvivesClientFailure(t *testing.T) {
	begin := time.Now()
	clients := make([]client, 2)
	clients[1].finished = begin.Add(time.Second)
	clients[1].input.JSON = []byte("report")
	clients[1].input.CSV = []byte("histogram")
	got, err := collect(clients, begin, context.Canceled)
	if !errors.Is(err, context.Canceled) || got.Elapsed <= 0 || len(got.Inputs) != 2 ||
		got.Inputs[0].JSON != nil || string(got.Inputs[1].JSON) != "report" || string(got.Inputs[1].CSV) != "histogram" {
		t.Fatalf("lost completed peer or view order: %+v, %v", got, err)
	}
}

func TestKilledClientKeepsCompleteReport(t *testing.T) {
	const (
		report = `{"totalRequests":1,"totalSuccessResponses":0,"totalNegativeResponses":0,"totalErrorResponses":1,` +
			`"totalIOErrors":0,"totalIDmismatch":0,"totalTruncatedResponses":0,"responseRcodes":{"SERVFAIL":1}}`
		header = "From (ns),To (ns),Count\n"
		row    = "1,1,1\n"
	)
	for _, tc := range []struct {
		name, json, csv string
		keep            bool
	}{
		{"complete", report, header + row, true},
		{"partial JSON", report[:len(report)-1], header + row, false},
		{"partial CSV", report, header, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := config(t)
			cfg.Views = []dataset.View{{ECS: "192.0.2.0/28"}, {ECS: "192.0.2.16/28"}}
			t.Setenv("LOAD_PID_FILE", cfg.QueryFile+".pid")
			t.Setenv("LOAD_JSON", tc.json)
			t.Setenv("LOAD_CSV", tc.csv)
			got, err := Run(t.Context(), cfg)
			if err == nil || err.Error() != "dnspyre client 2: exit status 42" {
				t.Fatalf("lost original failure: %v", err)
			}
			if got.CPUSeconds != 0 || got.CPUCores != 0 || got.StartSkew != 0 || got.ProcessPeakRSSBytes != nil {
				t.Errorf("published incomplete process metrics: %+v", got)
			}
			if !tc.keep {
				if got.Inputs != nil {
					t.Fatalf("kept partial report: %q", got.Inputs)
				}
				return
			}
			if len(got.Inputs) != 2 || got.Inputs[1].JSON != nil {
				t.Fatalf("lost completed report or view order: %q", got.Inputs)
			}
			summary, err := stats.Merge(got.Inputs[:1], got.Elapsed)
			if err != nil || summary.RCodes["SERVFAIL"] != 1 {
				t.Fatalf("unusable answer evidence: %+v, %v", summary, err)
			}
		})
	}
}

func TestRunCleanup(t *testing.T) {
	for _, mode := range []string{"start", "missing CSV", "cancel", "peer exit"} {
		t.Run(mode, func(t *testing.T) {
			cfg := config(t)
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			defer cancel()
			path := cfg.QueryFile + ".pid"
			switch mode {
			case "start":
				cfg.Binary += ".missing"
			case "missing CSV":
				t.Setenv("LOAD_MISSING_CSV", "1")
			case "cancel", "peer exit":
				t.Setenv("LOAD_PID_FILE", path)
				if mode == "cancel" {
					go func() { waitPID(ctx, path); cancel() }()
				} else {
					cfg.Views = []dataset.View{{ECS: "192.0.2.0/28"}, {ECS: "192.0.2.16/28"}}
				}
			}
			got, err := Run(ctx, cfg)
			if err == nil || len(got.Inputs) != 0 || strings.Contains(err.Error(), filepath.Dir(cfg.Binary)) {
				t.Fatalf("invalid result on failure: %+v, %v", got, err)
			}
			switch mode {
			case "start", "missing CSV":
				if !errors.Is(err, os.ErrNotExist) {
					t.Fatal(err)
				}
				return
			case "cancel":
				if !errors.Is(err, context.Canceled) {
					t.Fatal(err)
				}
			case "peer exit":
				if !strings.Contains(err.Error(), "exit status 42") {
					t.Fatal(err)
				}
			}
			data, err := os.ReadFile(path)
			pid, parseErr := strconv.Atoi(string(data))
			if err != nil || parseErr != nil || pid <= 0 || !errors.Is(syscall.Kill(pid, 0), syscall.ESRCH) {
				t.Fatalf("client PID %q not reaped", data)
			}
		})
	}
}
