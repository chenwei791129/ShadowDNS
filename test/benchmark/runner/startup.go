// Package runner measures a ShadowDNS binary against a temporary dataset.
package runner

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"syscall"
	"time"

	"github.com/chenwei791129/ShadowDNS/test/benchmark/dataset"
	"github.com/chenwei791129/ShadowDNS/test/benchmark/internal/benchpath"
	"github.com/chenwei791129/ShadowDNS/test/benchmark/load"
	"github.com/chenwei791129/ShadowDNS/test/benchmark/observe"
	"github.com/chenwei791129/ShadowDNS/test/benchmark/probe"
)

type Options struct {
	Binary     string
	Profile    string
	Mode       string
	Seed       int64
	ECS        bool
	GOMAXPROCS int  // Zero uses half the available CPUs, at least one.
	Quiet      bool // Do not relay server stderr to the comparison CLI.
}

type Result struct {
	Dataset            dataset.Manifest  `json:"dataset"`
	ECS                bool              `json:"ecs"`
	GOMAXPROCS         int               `json:"server_gomaxprocs"`
	StartupNS          int64             `json:"startup_ns"`
	RSS                Memory            `json:"server_rss"`
	Ready              observe.Snapshot  `json:"ready"`
	Preflight          observe.Snapshot  `json:"preflight"`
	Idle               observe.Snapshot  `json:"idle"`
	Postflight         observe.Snapshot  `json:"postflight,omitzero"`
	PreflightCPUCores  *float64          `json:"preflight_server_cpu_cores"`
	IdleCPUCores       *float64          `json:"idle_server_cpu_cores"`
	PostflightCPUCores *float64          `json:"postflight_server_cpu_cores"`
	Throughput         *ThroughputResult `json:"throughput,omitempty"`
	Reload             *ReloadResult     `json:"reload,omitempty"`
	Soak               *SoakResult       `json:"soak,omitempty"`
}

// Versions keeps one value and a sticky conflict per label, even for long runs.
type Versions struct {
	Server, Go observedVersion
}

type observedVersion struct {
	value    string
	conflict bool
}

func (v *observedVersion) merge(other observedVersion) {
	if other.conflict || (v.value != "" && other.value != "" && v.value != other.value) {
		v.conflict = true
	} else if other.value != "" {
		v.value = other.value
	}
}

// Or uses the file value only when no valid observation was available.
func (v observedVersion) Or(fallback *string) *string {
	if v.conflict {
		return nil
	}
	if v.value == "" {
		return fallback
	}
	return &v.value
}

func (v *Versions) Merge(other Versions) {
	v.Server.merge(other.Server)
	v.Go.merge(other.Go)
}

func (v *Versions) add(s observe.Snapshot) {
	v.Server.merge(observedVersion{value: s.ServerVersion})
	v.Go.merge(observedVersion{value: s.GoVersion})
}

func (r *Result) ServerVersions() Versions {
	var versions Versions
	versions.add(r.Ready)
	versions.add(r.Preflight)
	versions.add(r.Idle)
	versions.add(r.Postflight)
	if t := r.Throughput; t != nil {
		versions.add(t.Before)
		versions.add(t.After)
	}
	if r.Reload != nil {
		versions.Merge(r.Reload.versions)
	}
	if r.Soak != nil {
		versions.Merge(r.Soak.versions)
	}
	return versions
}

// Reproduction contains only prepared inputs, never partial measurement data.
type Reproduction struct {
	Dataset    dataset.Manifest `json:"dataset"`
	ECS        bool             `json:"ecs"`
	GOMAXPROCS int              `json:"server_gomaxprocs"`
	*ThroughputOptions
	QType         string `json:"qtype,omitempty"`
	QuerySHA256   string `json:"query_sha256,omitempty"`
	ChangePercent *int   `json:"change_percent,omitempty"`
}

func (r *Result) Reproduction() *Reproduction {
	inputs := &Reproduction{Dataset: r.Dataset, ECS: r.ECS, GOMAXPROCS: r.GOMAXPROCS}
	if t := r.Throughput; t != nil {
		cfg := t.ThroughputOptions
		cfg.DNSPyre = ""
		inputs.ThroughputOptions = &cfg
		inputs.QType, inputs.QuerySHA256 = t.QType, t.QuerySHA256
	}
	if r.Reload != nil {
		inputs.ChangePercent = new(r.Reload.Percent)
	}
	return inputs
}

// ShutdownError follows a completed measurement or a confirmed invalid probe
// when stopping the server or removing its files fails.
// Other measurement failures must not be treated as publishable results.
type ShutdownError struct{ Err error }

func (e *ShutdownError) Error() string { return "server shutdown: " + e.Err.Error() }
func (e *ShutdownError) Unwrap() error { return e.Err }

// Startup owns only the generated working directory and the process it starts.
func Startup(ctx context.Context, opts Options) (Result, error) {
	return run(ctx, opts, Result{})
}

func run(ctx context.Context, opts Options, result Result) (_ Result, err error) {
	if opts.Binary == "" {
		return result, errors.New("--binary is required")
	}
	if opts.GOMAXPROCS < 0 {
		return result, errors.New("server GOMAXPROCS must be non-negative")
	}
	if err := ctx.Err(); err != nil {
		return result, err
	}
	binary, err := benchpath.Resolve(opts.Binary)
	if err != nil {
		return result, err
	}
	dir, err := benchpath.MkdirTemp("shadowdns-benchmark-*")
	if err != nil {
		return result, err
	}
	defer func() { err = removeDataset(dir, err) }()
	result.Dataset, err = dataset.Generate(ctx, dir, opts.Profile, opts.Mode, opts.Seed)
	if err != nil {
		return result, err
	}
	var cfg load.Config
	if throughput := result.Throughput; throughput != nil {
		cfg, err = throughput.prepare(dir, result.Dataset)
		if err != nil {
			return result, err
		}
	}
	dns, metrics, err := addresses()
	if err != nil {
		return result, err
	}
	result.ECS = opts.ECS
	result.GOMAXPROCS = opts.GOMAXPROCS
	if result.GOMAXPROCS == 0 {
		result.GOMAXPROCS = max(1, runtime.NumCPU()/2)
	}
	ctx, stop := context.WithCancelCause(ctx)
	defer stop(nil)
	cmd := exec.CommandContext(ctx, binary, "--named-conf", "named.conf", "--config", "shadowdns.yaml",
		"--listen", dns, "--metrics-addr", metrics, "--ecs-enable="+strconv.FormatBool(opts.ECS))
	cmd.Dir = dir
	cmd.Env = append(cmd.Environ(), "GOMAXPROCS="+strconv.Itoa(result.GOMAXPROCS))
	if !opts.Quiet {
		cmd.Stderr = os.Stderr
	}
	cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
	cmd.WaitDelay = 3 * time.Second

	start := time.Now()
	if err := cmd.Start(); err != nil {
		return result, err
	}
	done := make(chan error, 1)
	go func() {
		err := cmd.Wait()
		if err == nil {
			err = errors.New("unexpected clean exit")
		}
		stop(fmt.Errorf("server exited: %w", err))
		done <- err
	}()
	cfg.Address = dns
	err = result.measure(ctx, start, cmd.Process.Pid, cfg, dir, "http://"+metrics+"/metrics")
	cause := context.Cause(ctx)
	stop(nil)
	return result, finishRun(err, cause, <-done)
}

func finishRun(err, cause, waitErr error) error {
	if cause != nil {
		if err == nil {
			// The measurement finished before cancellation or server exit.
			return &ShutdownError{Err: errors.Join(cause, waitErr)}
		}
		err = errors.Join(err, cause)
	}
	return afterShutdown(err, waitErr)
}

func afterShutdown(measureErr, waitErr error) error {
	if waitErr == nil || errors.Is(waitErr, context.Canceled) {
		return measureErr
	}
	if measureErr != nil && !errors.Is(measureErr, probe.ErrInvalidAnswer) {
		return measureErr
	}
	return errors.Join(measureErr, &ShutdownError{Err: waitErr})
}

// removeDataset reports files the server left undeletable without discarding a
// completed measurement or a confirmed invalid probe.
func removeDataset(dir string, err error) error {
	removeErr := os.RemoveAll(dir)
	if removeErr == nil {
		return err
	}
	if pathErr, ok := errors.AsType[*os.PathError](removeErr); ok {
		removeErr = pathErr.Err // Published errors must not contain local paths.
	}
	removeErr = fmt.Errorf("remove temporary dataset: %w", removeErr)
	if err == nil || errors.Is(err, probe.ErrInvalidAnswer) {
		removeErr = &ShutdownError{Err: removeErr}
	}
	return errors.Join(err, removeErr)
}

// Hold both TCP sockets until the OS has allocated distinct ports. ShadowDNS
// binds UDP on the same port as TCP, so check that socket too before launch.
func addresses() (string, string, error) {
	dns, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return "", "", err
	}
	defer func() { _ = dns.Close() }()
	udp, err := net.ListenPacket("udp4", dns.Addr().String())
	if err != nil {
		return "", "", err
	}
	defer func() { _ = udp.Close() }()
	metrics, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return "", "", err
	}
	defer func() { _ = metrics.Close() }()
	if dns.Addr().(*net.TCPAddr).Port < 1024 || metrics.Addr().(*net.TCPAddr).Port < 1024 {
		return "", "", errors.New("expected unprivileged DNS and metrics ports")
	}
	return dns.Addr().String(), metrics.Addr().String(), nil
}

func (r *Result) measure(ctx context.Context, start time.Time, pid int, cfg load.Config, dir, url string) error {
	addr := cfg.Address
	stopRSS := startRSS(ctx, pid)
	var beforeSoak []reading
	var ready time.Time
	var preflight, idle, active, postflight window
	defer func() {
		readings := stopRSS()
		if beforeSoak != nil {
			readings = append(beforeSoak, readings...)
		}
		r.RSS = summarize(readings, ready, preflight, idle, postflight)
		if r.Reload != nil {
			r.Reload.finishRSS(readings)
		}
		if r.Soak != nil {
			r.Throughput.ServerPeakRSS = r.Soak.retainedPeakRSS()
		} else if r.Throughput != nil {
			r.Throughput.ServerPeakRSS = active.peak(readings)
		}
	}()

	if err := waitReady(ctx, addr, r.Dataset); err != nil {
		return err
	}
	ready = time.Now()
	r.StartupNS = ready.Sub(start).Nanoseconds()
	var err error
	r.Ready, err = observe.Scrape(ctx, url)
	if err != nil {
		return fmt.Errorf("ready: %w", err)
	}
	r.Preflight, err = r.check(ctx, addr, url, r.Ready, &preflight)
	if err != nil {
		return fmt.Errorf("preflight: %w", err)
	}
	idle.start = time.Now()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(time.Second):
	}
	idle.end = time.Now()
	r.Idle, err = observe.Scrape(ctx, url)
	if err != nil {
		return fmt.Errorf("idle: %w", err)
	}
	if err := r.Idle.Validate(r.Preflight, r.Dataset, r.ECS, 0); err != nil {
		return fmt.Errorf("idle: %w", err)
	}
	if r.Reload != nil {
		if err := r.Reload.Prepare(ctx, dir, r.Dataset); err != nil {
			return fmt.Errorf("prepare reload: %w", err)
		}
	}
	if r.Throughput != nil {
		// Soak owns its low-frequency sampler; keep fast sampling only for startup and probes.
		if r.Soak != nil {
			beforeSoak = stopRSS()
		}
		err = r.measureLoad(ctx, cfg, pid, url, &active)
		if r.Soak != nil {
			stopRSS = startRSS(ctx, pid)
		}
		if err != nil {
			return fmt.Errorf("throughput: %w", err)
		}
	}
	if err := r.finish(ctx, addr, url, &postflight); err != nil {
		return err
	}
	// Verification issues extra DNS queries, so it must follow postflight.
	if r.Reload != nil {
		return r.Reload.Verify(ctx, addr, r.Dataset)
	}
	return nil
}

func (r *Result) finish(ctx context.Context, addr, url string, postflight *window) error {
	before := r.Idle
	if t := r.Throughput; t != nil {
		before = t.After
	}
	var err error
	r.Postflight, err = r.check(ctx, addr, url, before, postflight)
	if err != nil && (r.Throughput == nil || !errors.Is(err, probe.ErrInvalidAnswer)) {
		return fmt.Errorf("postflight: %w", r.Throughput.withAnswerEvidence(err))
	}
	r.calculateCPU()
	if t := r.Throughput; t != nil {
		if checkErr := t.check(r.Dataset); checkErr != nil {
			return errors.Join(err, checkErr)
		}
		if r.Reload != nil {
			r.Reload.checkClient(t.Client)
		}
		if err != nil {
			t.invalidate("postflight_invalid_answer")
		}
	}
	return nil
}

func waitReady(ctx context.Context, addr string, m dataset.Manifest) error {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	for {
		attempt, stop := context.WithTimeout(ctx, 50*time.Millisecond)
		err := probe.Ready(attempt, addr, m)
		stop()
		if err == nil {
			return nil
		}
		if errors.Is(err, probe.ErrInvalidAnswer) {
			return probe.ErrInvalidAnswer
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("waiting for first correct DNS answer: %w (last probe: %v)", ctx.Err(), err)
		case <-time.After(5 * time.Millisecond):
		}
	}
}

func (r *Result) check(ctx context.Context, addr, url string, before observe.Snapshot, active *window) (observe.Snapshot, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	transport := "udp"
	if r.Throughput != nil {
		transport = r.Throughput.Transport
	}
	active.start = time.Now()
	err := probe.Check(ctx, addr, transport, r.Dataset, r.ECS)
	active.end = time.Now()
	if err != nil {
		return observe.Snapshot{}, err
	}
	s, err := observe.Scrape(ctx, url)
	if err != nil {
		return s, err
	}
	return s, s.Validate(before, r.Dataset, r.ECS, probe.QueriesPerView())
}
