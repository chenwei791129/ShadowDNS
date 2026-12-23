package runner

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/miekg/dns"

	"github.com/chenwei791129/ShadowDNS/test/benchmark/dataset"
	"github.com/chenwei791129/ShadowDNS/test/benchmark/observe"
	"github.com/chenwei791129/ShadowDNS/test/benchmark/probe"
)

// Re-exec this test binary as a server that exits early or never becomes ready.
func TestMain(m *testing.M) {
	if len(os.Args) > 1 && os.Args[1] == "--named-conf" {
		if _, err := os.Stat("named.conf"); err != nil {
			os.Exit(2)
		}
		if want := os.Getenv("BENCH_PROCS"); want != "" && os.Getenv("GOMAXPROCS") != want {
			os.Exit(6)
		}
		if err := os.WriteFile(os.Getenv("BENCH_PID"), []byte(strconv.Itoa(os.Getpid())), 0o600); err != nil {
			os.Exit(3)
		}
		if os.Getenv("BENCH_LOCK") == "yes" {
			if os.MkdirAll("locked/child", 0o700) != nil || os.Chmod("locked", 0o500) != nil {
				os.Exit(7)
			}
		}
		if os.Getenv("BENCH_EXIT") == "yes" {
			os.Exit(4)
		}
		time.Sleep(time.Minute)
		os.Exit(5)
	}
	os.Exit(m.Run())
}

func stopAfterPID(ctx context.Context, stop context.CancelCauseFunc, path string, timeout bool) {
	for ctx.Err() == nil {
		if data, err := os.ReadFile(path); err != nil || len(data) == 0 {
			time.Sleep(5 * time.Millisecond)
			continue
		}
		if !timeout {
			stop(nil)
			return
		}
		// Arm the deadline only after the helper has started, then propagate its cause.
		deadline, cancel := context.WithTimeout(ctx, time.Millisecond)
		defer cancel()
		<-deadline.Done()
		stop(deadline.Err())
		return
	}
}

func TestFinishRunPreservesAnswerAndCompletedMeasurement(t *testing.T) {
	for _, cause := range []error{context.Canceled, errors.New("server exited")} {
		for _, answer := range []error{ErrWarmupAnswer, errLoadAnswer, probe.ErrInvalidAnswer} {
			err := finishRun(answer, cause, context.Canceled)
			if !errors.Is(err, answer) || !errors.Is(err, cause) {
				t.Errorf("lost %v or %v: %v", answer, cause, err)
			}
		}
		err := finishRun(nil, cause, context.Canceled)
		if _, ok := errors.AsType[*ShutdownError](err); !ok || !errors.Is(err, cause) {
			t.Errorf("completed measurement lost on %v: %v", cause, err)
		}
	}
}

func TestAfterShutdown(t *testing.T) {
	incomplete := errors.New("missing postflight metrics")
	for _, waitErr := range []error{errors.New("exit status 17"), errors.New("signal: killed")} {
		for _, measureErr := range []error{nil, probe.ErrInvalidAnswer} {
			err := afterShutdown(measureErr, waitErr)
			shutdown, ok := errors.AsType[*ShutdownError](err)
			if !ok || !errors.Is(shutdown, waitErr) || (measureErr != nil && !errors.Is(err, measureErr)) {
				t.Fatalf("lost measurement or shutdown error: %v", err)
			}
		}
		if err := afterShutdown(incomplete, waitErr); err != incomplete {
			t.Fatalf("incomplete measurement became publishable: %v", err)
		}
	}
	if err := afterShutdown(nil, context.Canceled); err != nil {
		t.Fatalf("normal shutdown: %v", err)
	}
}

// Restore permissions so t.TempDir can clean up after a deliberate failure.
func unlockAfterTest(t *testing.T, pattern string) {
	t.Helper()
	if os.Geteuid() == 0 {
		t.Skip("root can remove entries from a read-only directory")
	}
	t.Cleanup(func() {
		paths, err := filepath.Glob(pattern)
		if err != nil || len(paths) != 1 {
			t.Errorf("expected one locked directory, got %v (%v)", paths, err)
		}
		for _, path := range paths {
			if err := os.Chmod(path, 0o700); err != nil {
				t.Error(err)
			}
		}
	})
}

func TestRemoveDatasetFailure(t *testing.T) {
	dir := t.TempDir()
	locked := filepath.Join(dir, "locked")
	if err := os.MkdirAll(filepath.Join(locked, "child"), 0o700); err != nil {
		t.Fatal(err)
	}
	unlockAfterTest(t, locked)
	if err := os.Chmod(locked, 0o500); err != nil {
		t.Fatal(err)
	}
	incomplete := errors.New("missing postflight metrics")
	stopped := &ShutdownError{Err: context.Canceled}
	for _, tc := range []struct {
		name        string
		err         error
		publishable bool
	}{
		{"completed", nil, true},
		{"completed before shutdown failure", stopped, true},
		{"wrong answer", ErrWarmupAnswer, true},
		{"incomplete", incomplete, false},
		{"canceled", context.Canceled, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := removeDataset(dir, tc.err)
			if !errors.Is(err, os.ErrPermission) || (tc.err != nil && !errors.Is(err, tc.err)) {
				t.Fatalf("lost cleanup or measurement error: %v", err)
			}
			if _, ok := errors.AsType[*ShutdownError](err); ok != tc.publishable {
				t.Errorf("publishable = %v, want %v: %v", ok, tc.publishable, err)
			}
			if strings.Contains(err.Error(), dir) {
				t.Errorf("exposed a local path: %v", err)
			}
		})
	}
}

func TestStartupCleanupFailureKeepsIncomplete(t *testing.T) {
	dir := t.TempDir()
	unlockAfterTest(t, filepath.Join(dir, "*", "locked"))
	t.Setenv("TMPDIR", dir)
	t.Setenv("BENCH_PID", filepath.Join(t.TempDir(), "pid"))
	t.Setenv("BENCH_LOCK", "yes")
	t.Setenv("BENCH_EXIT", "yes")
	_, err := Startup(t.Context(), Options{Binary: os.Args[0], Profile: "tiny", Mode: "alias"})
	if err == nil || !strings.Contains(err.Error(), "exit status 4") || !errors.Is(err, os.ErrPermission) {
		t.Fatalf("lost server or cleanup error: %v", err)
	}
	if _, ok := errors.AsType[*ShutdownError](err); ok {
		t.Fatalf("incomplete measurement became publishable: %v", err)
	}
}

func TestStartupGOMAXPROCS(t *testing.T) {
	t.Setenv("BENCH_PID", filepath.Join(t.TempDir(), "pid"))
	t.Setenv("BENCH_EXIT", "yes")
	t.Setenv("GOMAXPROCS", "17")
	opts := Options{Binary: os.Args[0], Profile: "tiny", Mode: "alias"}
	for setting, want := range map[int]int{0: max(1, runtime.NumCPU()/2), 3: 3} {
		opts.GOMAXPROCS = setting
		t.Setenv("BENCH_PROCS", strconv.Itoa(want))
		got, err := Startup(t.Context(), opts)
		if err == nil || !strings.Contains(err.Error(), "exit status 4") || got.GOMAXPROCS != want {
			t.Fatalf("setting %d: got %d (%v), want %d in child and result", setting, got.GOMAXPROCS, err, want)
		}
	}
	opts.GOMAXPROCS = -1
	if _, err := Startup(t.Context(), opts); err == nil || !strings.Contains(err.Error(), "GOMAXPROCS") {
		t.Fatalf("negative GOMAXPROCS: %v", err)
	}
}

func TestStartupCleanup(t *testing.T) {
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for _, scenario := range []string{"missing", "exit", "timeout", "cancel", "timeout after PID"} {
		t.Run(scenario, func(t *testing.T) {
			dir := t.TempDir()
			pidPath := filepath.Join(t.TempDir(), "pid")
			t.Setenv("TMPDIR", dir)
			t.Setenv("BENCH_PID", pidPath)
			opts := Options{Binary: binary, Profile: "tiny", Mode: "alias"}
			timeout := 5 * time.Second
			switch scenario {
			case "missing":
				opts.Binary = filepath.Join(dir, "missing")
			case "exit":
				t.Chdir(filepath.Dir(pidPath))
				if err := os.MkdirAll("target/child", 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink("target/child", "link"); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(binary, "target/server"); err != nil {
					t.Fatal(err)
				}
				opts.Binary = "link/../server"
				t.Setenv("BENCH_EXIT", "yes")
			case "timeout":
				timeout = time.Millisecond
			}
			guard, cancel := context.WithTimeout(t.Context(), timeout)
			defer cancel()
			ctx, stop := context.WithCancelCause(guard)
			defer stop(nil)
			if scenario == "cancel" || scenario == "timeout after PID" {
				go stopAfterPID(ctx, stop, pidPath, scenario == "timeout after PID")
			}
			_, err := Startup(ctx, opts)
			if err == nil {
				t.Fatal("reported success without a DNS answer")
			}
			switch scenario {
			case "missing":
				if !errors.Is(err, os.ErrNotExist) {
					t.Fatal(err)
				}
			case "exit":
				if !strings.Contains(err.Error(), "exit status 4") {
					t.Fatal(err)
				}
			case "timeout", "timeout after PID":
				if scenario == "timeout after PID" && guard.Err() != nil {
					t.Fatal("watchdog expired before PID-triggered deadline")
				}
				if !errors.Is(err, context.DeadlineExceeded) {
					t.Fatal(err)
				}
			case "cancel":
				if !errors.Is(err, context.Canceled) {
					t.Fatal(err)
				}
			}
			if files, err := os.ReadDir(dir); err != nil || len(files) != 0 {
				t.Fatalf("temporary dataset left behind: %v (%v)", files, err)
			}
			if scenario == "exit" || scenario == "cancel" || scenario == "timeout after PID" {
				data, err := os.ReadFile(pidPath)
				if err != nil {
					t.Fatal(err)
				}
				pid, err := strconv.Atoi(string(data))
				if err != nil || pid <= 0 || !errors.Is(syscall.Kill(pid, 0), syscall.ESRCH) {
					t.Fatalf("server PID %q not reaped", data)
				}
			}
		})
	}
}

func TestStartupLogicalPWD(t *testing.T) {
	dir := t.TempDir()
	link := filepath.Join(dir, "link")
	if err := os.MkdirAll(filepath.Join(dir, "target/child"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("target/child", link); err != nil {
		t.Fatal(err)
	}
	for path, code := range map[string]string{"server": "9", "target/server": "4"} {
		script := "#!/bin/bash\n[[ -f named.conf ]] || exit 2\nexit " + code + "\n"
		if err := os.WriteFile(filepath.Join(dir, path), []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Chdir(link)
	t.Setenv("PWD", link)
	t.Setenv("TMPDIR", "../child")
	_, err := Throughput(t.Context(), Options{Binary: "../server", Profile: "tiny", Mode: "alias"},
		ThroughputOptions{DNSPyre: "../server", Scenario: "direct", Transport: "udp", Concurrency: 1, Duration: time.Second})
	if err == nil || !strings.Contains(err.Error(), "exit status 4") {
		t.Fatalf("expected physical parent's server in temporary cwd, got %v", err)
	}
}

func wrongAnswerServer(t *testing.T, dropFirst bool) (string, *atomic.Int32) {
	t.Helper()
	conn, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var queries atomic.Int32
	server := dns.Server{PacketConn: conn, Handler: dns.HandlerFunc(func(w dns.ResponseWriter, req *dns.Msg) {
		if queries.Add(1) == 1 && dropFirst {
			return // No reply while starting.
		}
		resp := new(dns.Msg).SetReply(req)
		resp.Authoritative = true
		resp.Answer = []dns.RR{&dns.A{
			Hdr: dns.RR_Header{Name: req.Question[0].Name, Rrtype: dns.TypeA, Class: dns.ClassINET, Ttl: 300},
			A:   net.ParseIP("192.0.2.99"),
		}}
		if err := w.WriteMsg(resp); err != nil {
			t.Error(err)
		}
	})}
	go func() {
		if err := server.ActivateAndServe(); err != nil {
			t.Error(err)
		}
	}()
	t.Cleanup(func() { _ = server.Shutdown() })
	return conn.LocalAddr().String(), &queries
}

func TestWaitReadyRetriesExchangeButNotWrongAnswer(t *testing.T) {
	addr, queries := wrongAnswerServer(t, true)
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	m := dataset.Manifest{Views: []dataset.View{{ProbeA: "192.0.2.1"}}}
	err := waitReady(ctx, addr, m)
	if !errors.Is(err, probe.ErrInvalidAnswer) || err.Error() != probe.ErrInvalidAnswer.Error() || queries.Load() != 2 {
		t.Fatalf("expected a redacted error on the second probe, got %v after %d probes", err, queries.Load())
	}
}

func TestFinishIncompleteThroughput(t *testing.T) {
	addr, _ := wrongAnswerServer(t, false)
	metrics := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if _, err := w.Write([]byte("shadowdns_dns_responses_total{rcode=\"NOERROR\"} 1\n")); err != nil {
			t.Error(err)
		}
	}))
	defer metrics.Close()
	counters, err := observe.Scrape(t.Context(), metrics.URL)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		missing string
		snap    observe.Snapshot
	}{
		{"response counters", observe.Snapshot{}},
		{"latency histogram", counters},
	} {
		r := Result{
			Dataset: dataset.Manifest{Views: []dataset.View{{ProbeA: "192.0.2.1"}}},
			Throughput: &ThroughputResult{
				ThroughputOptions: ThroughputOptions{Transport: "udp"},
				Before:            tc.snap,
				After:             tc.snap,
			},
		}
		err := r.finish(t.Context(), addr, "", &window{})
		if !errors.Is(err, probe.ErrInvalidAnswer) || !strings.Contains(err.Error(), tc.missing) {
			t.Errorf("expected wrong answer and missing %s, got %v", tc.missing, err)
		}
	}
}

func TestFinishPostflightExchangeFailure(t *testing.T) {
	r := Result{
		Dataset:    dataset.Manifest{Views: []dataset.View{{ProbeA: "192.0.2.1"}}},
		Throughput: &ThroughputResult{ThroughputOptions: ThroughputOptions{Transport: "udp"}},
	}
	err := r.finish(t.Context(), "missing-port", "", &window{})
	if err == nil || errors.Is(err, probe.ErrInvalidAnswer) || !strings.HasPrefix(err.Error(), "postflight:") {
		t.Fatalf("expected a postflight exchange failure, got %v", err)
	}
}

func TestAddresses(t *testing.T) {
	dns, metrics, err := addresses()
	if err != nil || dns == metrics {
		t.Fatalf("DNS %q metrics %q: %v", dns, metrics, err)
	}
	for _, addr := range []string{dns, metrics} {
		a, err := net.ResolveTCPAddr("tcp4", addr)
		if err != nil || !a.IP.IsLoopback() || a.Port < 1024 {
			t.Fatalf("invalid listener %q: %v", addr, err)
		}
	}
}

func TestStopSampling(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if got := sampleRSS(ctx, os.Getpid()); len(got) != 0 {
		t.Fatalf("normal stop recorded an RSS sample or error: %v", got)
	}
}

func TestResourceWindows(t *testing.T) {
	at := func(n int64) time.Time { return time.Unix(n, 0) }
	measure := func(samples ...reading) Memory {
		return summarize(samples, at(3), window{at(4), at(6)}, window{at(7), at(9)}, window{at(10), at(12)})
	}
	sample := func(start, end int64, bytes uint64) reading {
		return reading{window{at(start), at(end)}, bytes, nil}
	}
	m := measure(sample(1, 2, 9), sample(2, 2, 2), sample(7, 8, 7), sample(8, 8, 3))
	if *m.Startup != 9 || *m.Idle != 3 || m.Active != nil {
		t.Fatalf("incorrect startup or idle RSS: %+v", m)
	}
	m = measure(sample(7, 8, 7))
	if m.Idle == nil || *m.Idle != 7 {
		t.Fatalf("missed idle start: %+v", m)
	}
	for _, s := range []reading{
		sample(2, 3, 99), sample(5, 6, 99), sample(8, 9, 99), sample(11, 12, 99),
		sample(3, 4, 99), sample(6, 7, 99), sample(9, 10, 99), {bytes: 99},
	} {
		m = measure(s)
		if m.Startup != nil || m.Idle != nil || m.Active != nil {
			t.Fatalf("counted cross-window or untimed RSS %+v: %+v", s, m)
		}
	}
	for _, start := range []int64{4, 10} {
		m = measure(sample(start, start+1, 8), sample(start+1, start+1, 5))
		if m.Active == nil || *m.Active != 8 {
			t.Fatalf("missed probe start at %d: %+v", start, m)
		}
	}
	m = measure(sample(5, 5, 7), sample(11, 11, 6))
	if m.Active == nil || *m.Active != 7 {
		t.Fatalf("incorrect peak across probes: %+v", m)
	}
	m = measure(reading{rssRead: window{at(1), at(2)}, err: errors.New("unavailable")})
	if m.Startup != nil || m.Idle != nil || m.Active != nil || m.LastError == "" {
		t.Fatalf("missing RSS reported as measured: %+v", m)
	}
}

func TestCPUWindows(t *testing.T) {
	at := func(n int64) time.Time { return time.Unix(n, 0) }
	r := Result{
		Ready:      observe.Snapshot{At: at(1), CPUSeconds: new(1.25)},
		Preflight:  observe.Snapshot{At: at(3), CPUSeconds: new(2.25)},
		Idle:       observe.Snapshot{At: at(4), CPUSeconds: new(2.25)},
		Postflight: observe.Snapshot{At: at(5), CPUSeconds: new(4.25)},
	}
	r.calculateCPU()
	if *r.PreflightCPUCores != 0.5 || *r.IdleCPUCores != 0 || *r.PostflightCPUCores != 2 {
		t.Fatal("CPU windows overlap")
	}
	r.Idle.CPUSeconds = nil
	r.calculateCPU()
	if r.PreflightCPUCores == nil || r.IdleCPUCores != nil || r.PostflightCPUCores != nil {
		t.Fatal("missing idle snapshot should invalidate only adjacent intervals")
	}
	if cpuCores(r.Preflight, r.Ready) != nil || cpuCores(r.Preflight, observe.Snapshot{At: at(4), CPUSeconds: new(1.0)}) != nil {
		t.Fatal("invalid CPU measurement reported as available")
	}
}
