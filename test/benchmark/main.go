package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/chenwei791129/ShadowDNS/test/benchmark/artifact"
	"github.com/chenwei791129/ShadowDNS/test/benchmark/dataset"
	"github.com/chenwei791129/ShadowDNS/test/benchmark/probe"
	"github.com/chenwei791129/ShadowDNS/test/benchmark/runner"
)

func main() {
	if err := run(os.Args[1:]); err != nil && !errors.Is(err, flag.ErrHelp) {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run(args []string) error {
	if len(args) > 0 && args[0] == "compare" {
		return runCompare(args[1:])
	}
	if len(args) == 0 || (args[0] != "generate" && args[0] != "run") {
		return errors.New("usage: benchmark generate --output DIR [flags] | run --binary PATH [flags] | compare --baseline PATH --candidate PATH --dnspyre PATH [flags]")
	}
	flags := flag.NewFlagSet(args[0], flag.ContinueOnError)
	var opts runner.Options
	flags.StringVar(&opts.Profile, "profile", "small", "tiny, small, medium, large or xlarge")
	flags.StringVar(&opts.Mode, "mode", "alias", "alias or standalone")
	flags.Int64Var(&opts.Seed, "seed", 42, "dataset seed")
	var output string
	var cmd runOptions
	load := &cmd.load
	if args[0] == "run" {
		flags.StringVar(&opts.Binary, "binary", "", "path to the ShadowDNS binary (required)")
		flags.StringVar(&cmd.suite, "suite", "startup", "startup, throughput, capacity, reload, soak or all (excludes soak)")
		flags.BoolVar(&opts.ECS, "ecs", false, "check every view at startup; load suites use ECS only for mixed")
		flags.StringVar(&output, "output", "", "directory for result.json and report.html (default: a new directory under benchmark-results/)")
		flags.StringVar(&load.DNSPyre, "dnspyre", "", "path to the pinned dnspyre binary (required except for startup)")
		flags.StringVar(&load.Scenario, "scenario", "direct", "direct, cname, mixed, multi, nxdomain, nodata, wildcard, aaaa, txt, mx, ns or soa (capacity/reload default mixed; multi-view reload and soak require mixed)")
		flags.StringVar(&load.Distribution, "distribution", "", "uniform or hotspot (default hotspot for mixed, uniform otherwise)")
		flags.StringVar(&load.Transport, "transport", "udp", "udp or tcp")
		flags.IntVar(&load.Concurrency, "concurrency", 16, "total workers (at least one per view for mixed)")
		flags.IntVar(&load.Rate, "rate", 0, "total QPS: throughput 0 (unlimited), capacity start/reload 1000, soak 100 (positive); reload recommends >=100")
		flags.IntVar(&cmd.maxRate, "max-rate", 100000, "capacity search ceiling in QPS")
		flags.IntVar(&cmd.percent, "change-percent", -1, "reload only: required change percentage (0, 1 or 100)")
		flags.DurationVar(&load.Duration, "duration", 10*time.Second, "measurement duration (capacity 30s per step, soak 1h; reload recommends >=1s)")
		flags.DurationVar(&load.Warmup, "warmup", time.Second, "separate warmup duration (0 disables)")
	} else {
		flags.StringVar(&output, "output", "", "new or empty dataset directory (required)")
	}
	if err := flags.Parse(args[1:]); err != nil {
		return err
	}
	if flags.NArg() != 0 {
		return fmt.Errorf("unexpected argument: %q", flags.Arg(0))
	}
	if args[0] == "run" {
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
		defer stop() // Protect temporary files through publication and cleanup.
		result, err := cmd.run(ctx, flags, opts)
		if err != nil {
			return err
		}
		dir, err := result.publish(output)
		stop() // A blocked stdout write must remain interruptible.
		if dir != "" {
			fmt.Printf("Benchmark results: %s\n", dir)
		}
		return err
	}
	m, err := dataset.Generate(context.Background(), output, opts.Profile, opts.Mode, opts.Seed)
	if err != nil {
		return err
	}
	fmt.Printf("%s %s: %d zones, %d views, %d logical RR, %d source RR, SHA-256 %s\n",
		m.Profile, m.Mode, m.Zones, len(m.Views), m.LogicalRR, m.SourceRR, m.ContentSHA256)
	return nil
}

type runOptions struct {
	suite            string
	load             runner.ThroughputOptions
	maxRate, percent int
}

// Apply defaults per suite, not per invocation: all runs both direct and mixed loads.
func (c runOptions) plan(flags *flag.FlagSet, opts runner.Options) ([]runOptions, error) {
	set := make(map[string]bool)
	flags.Visit(func(f *flag.Flag) { set[f.Name] = true })
	if set["max-rate"] && c.suite != "capacity" && c.suite != "all" {
		return nil, errors.New("--max-rate requires --suite capacity or all")
	}
	if set["change-percent"] && c.suite != "reload" {
		return nil, errors.New("--change-percent requires --suite reload")
	}
	switch c.suite {
	case "startup":
		for _, name := range []string{"dnspyre", "scenario", "distribution", "transport", "concurrency", "rate", "duration", "warmup"} {
			if set[name] {
				return nil, fmt.Errorf("--%s requires --suite throughput or another load suite", name)
			}
		}
		return []runOptions{c}, nil
	case "throughput", "capacity", "soak", "reload":
	case "all":
		capacity := c.defaults("capacity", set)
		if err := capacity.checkLoadFlags(); err != nil {
			return nil, err
		}
		steps := []runOptions{c.defaults("startup", set), c.defaults("throughput", set), capacity}
		reload := c.defaults("reload", set)
		for _, percent := range []int{0, 1, 100} {
			reload.percent = percent
			steps = append(steps, reload)
		}
		for i := 1; i < len(steps); i++ {
			step := &steps[i]
			if err := step.load.NormalizeFor(opts.Profile, step.suite == "reload"); err != nil {
				return nil, fmt.Errorf("%s: %w", step.suite, err)
			}
		}
		return steps, nil
	default:
		return nil, fmt.Errorf("unknown suite %q", c.suite)
	}
	c = c.defaults(c.suite, set)
	if set["ecs"] && opts.ECS != (c.load.Scenario == "mixed") {
		return nil, fmt.Errorf("%s requires ECS for mixed and disables it for all other scenarios", c.suite)
	}
	if err := c.checkLoadFlags(); err != nil {
		return nil, err
	}
	if err := c.load.NormalizeFor(opts.Profile, c.suite == "reload"); err != nil {
		return nil, err
	}
	return []runOptions{c}, nil
}

// Diagnose suite flags before fingerprinting either binary.
func (c runOptions) checkLoadFlags() error {
	switch c.suite {
	case "capacity":
		if c.load.Rate <= 0 || c.load.Rate > c.maxRate {
			return errors.New("capacity requires 0 < --rate <= --max-rate")
		}
		if c.load.DNSPyre == "" {
			return errors.New("--dnspyre is required for capacity")
		}
	case "reload":
		if c.percent != 0 && c.percent != 1 && c.percent != 100 {
			return errors.New("--change-percent must be 0, 1 or 100")
		}
	case "soak":
		if c.load.Scenario != "mixed" || c.load.Rate <= 0 {
			return errors.New("soak requires --scenario mixed and a positive --rate")
		}
	}
	return nil
}

func (c runOptions) defaults(suite string, set map[string]bool) runOptions {
	c.suite = suite
	rate, duration := 1000, 10*time.Second
	switch suite {
	case "startup", "throughput":
		return c
	case "capacity":
		duration = 30 * time.Second
	case "soak":
		rate, duration = 100, time.Hour
	}
	if !set["scenario"] {
		c.load.Scenario = "mixed"
	}
	if !set["rate"] {
		c.load.Rate = rate
	}
	if !set["duration"] {
		c.load.Duration = duration
	}
	return c
}

// An interrupted plan includes only completed steps and the failed probe.
type report struct {
	name       string
	metadata   artifact.Metadata
	shutdown   error
	Startup    runner.Result         `json:"startup,omitzero"`
	Throughput runner.Result         `json:"throughput,omitzero"`
	Capacity   runner.CapacityResult `json:"capacity,omitzero"`
	Reload     []runner.Result       `json:"reload,omitempty"`
	soak       runner.Result
	*probeFailure
	failedVersions runner.Versions
}

type probeFailure struct {
	Suite          string               `json:"failed_suite"`
	ChangePercent  *int                 `json:"change_percent,omitempty"`
	Reproduction   *runner.Reproduction `json:"reproduction"`
	Status         string               `json:"status"`
	InvalidReasons []string             `json:"invalid_reasons"`
}

func (c runOptions) run(ctx context.Context, flags *flag.FlagSet, opts runner.Options) (report, error) {
	plan, err := c.plan(flags, opts)
	if err != nil {
		return report{}, err
	}
	if opts.Binary == "" {
		return report{}, errors.New("--binary is required")
	}
	if _, err := dataset.ViewCount(opts.Profile); err != nil {
		return report{}, err
	}
	if opts.Mode != "alias" && opts.Mode != "standalone" {
		return report{}, errors.New("unknown mode: expected alias or standalone")
	}
	metadata, err := artifact.Collect(opts.Binary, c.load.DNSPyre)
	if err != nil {
		return report{}, fmt.Errorf("benchmark metadata (--binary and optional --dnspyre): %w", err)
	}
	r, err := runPlan(c.suite, plan, func(r *report, step runOptions) error {
		var err error
		switch step.suite {
		case "startup":
			r.Startup, err = runner.Startup(ctx, opts)
		case "throughput":
			r.Throughput, err = runner.Throughput(ctx, opts, step.load)
		case "capacity":
			r.Capacity, err = runner.Capacity(ctx, opts, step.load, step.maxRate)
		case "reload":
			var result runner.Result
			result, err = runner.Reload(ctx, opts, step.load, step.percent)
			r.Reload = append(r.Reload, result)
		case "soak":
			r.soak, err = runner.Soak(ctx, opts, step.load)
		}
		return err
	})
	if err != nil {
		if _, ok := errors.AsType[*os.PathError](err); ok {
			return report{}, errors.New("cannot access benchmark files or execute --binary")
		}
		return report{}, err
	}
	r.metadata = metadata
	return r, nil
}

func runPlan(name string, plan []runOptions, measure func(*report, runOptions) error) (report, error) {
	r := report{name: name}
	for _, step := range plan {
		// Early answer failures have reproduction inputs but no completed metrics.
		next := r
		err := measure(&next, step)
		if errors.Is(err, probe.ErrInvalidAnswer) {
			failed := next.measurement(step.suite)
			inputs := failed.Reproduction()
			r.failedVersions = failed.ServerVersions()
			next = r
			next.probeFailure = &probeFailure{
				Suite: step.suite, ChangePercent: inputs.ChangePercent, Reproduction: inputs,
				Status: "INVALID", InvalidReasons: []string{runner.InvalidAnswerReason(err)},
			}
		}
		if shutdown, ok := errors.AsType[*runner.ShutdownError](err); ok && len(next.invalidReasons()) != 0 {
			next.shutdown = shutdown
		} else if err != nil && next.probeFailure == nil {
			return report{}, err
		}
		r = next
		if len(r.invalidReasons()) != 0 {
			break
		}
	}
	return r, nil
}

func (r *report) invalidReasons() []string {
	if r.probeFailure != nil {
		return r.InvalidReasons
	}
	var invalid []string
	check := func(result runner.Result) {
		if result.Throughput != nil {
			invalid = append(invalid, result.Throughput.InvalidReasons...)
		}
		if result.Reload != nil {
			invalid = append(invalid, result.Reload.InvalidReasons...)
		}
		if result.Soak != nil {
			invalid = append(invalid, result.Soak.InvalidReasons...)
		}
	}
	check(r.Throughput)
	invalid = append(invalid, r.Capacity.InvalidReasons...)
	for _, result := range r.Reload {
		check(result)
	}
	check(r.soak)
	return invalid
}

func (r report) publish(dir string) (string, error) {
	status := "COMPLETE"
	if r.Capacity.Status == "INCONCLUSIVE" {
		status = "INCONCLUSIVE"
	}
	for _, result := range r.Reload {
		if result.Reload != nil && result.Reload.ContinuityReason != "" {
			status = "INCONCLUSIVE"
		}
	}
	var verdict error
	if invalid := r.invalidReasons(); len(invalid) != 0 {
		status = "INVALID"
		verdict = fmt.Errorf("invalid %s measurement: %v", r.name, invalid)
	}
	path, err := r.write(dir, status)
	return path, errors.Join(verdict, r.shutdown, err)
}

func (r *report) data() any {
	if r.probeFailure != nil || r.name == "all" {
		return r
	}
	if r.name == "capacity" {
		return r.Capacity
	}
	return r.measurement(r.name)
}

func (r *report) measurement(suite string) *runner.Result {
	switch suite {
	case "startup":
		return &r.Startup
	case "throughput":
		return &r.Throughput
	case "reload":
		return &r.Reload[len(r.Reload)-1]
	case "soak":
		return &r.soak
	default:
		panic("not a measurement suite: " + suite)
	}
}

func (r *report) serverVersions() runner.Versions {
	versions := r.Startup.ServerVersions()
	versions.Merge(r.Throughput.ServerVersions())
	versions.Merge(r.soak.ServerVersions())
	versions.Merge(r.failedVersions)
	for _, step := range r.Capacity.Steps {
		if step.Measurement != nil {
			versions.Merge(step.Measurement.ServerVersions())
		}
		versions.Merge(step.FailedVersions)
	}
	for i := range r.Reload {
		versions.Merge(r.Reload[i].ServerVersions())
	}
	return versions
}

func (r report) write(dir, status string) (string, error) {
	r.metadata.Server = observedTool(r.metadata.Server, r.serverVersions())
	data, err := artifact.Encode(r.name, status, r.metadata, r.data())
	if err != nil {
		return "", errors.New("cannot encode benchmark result")
	}
	dir, err = prepareOutput(dir, r.name)
	if err != nil {
		return "", err
	}
	return publishArtifacts(dir, data)
}

func observedTool(tool artifact.Tool, versions runner.Versions) artifact.Tool {
	tool.Version = versions.Server.Or(nil)
	tool.GoVersion = versions.Go.Or(tool.GoVersion)
	return tool
}

func prepareOutput(dir, suite string) (string, error) {
	var err error
	if dir == "" {
		const root = "benchmark-results"
		if err = os.MkdirAll(root, 0o755); err == nil {
			dir, err = os.MkdirTemp(root, suite+"-*")
		}
	} else if err = os.MkdirAll(dir, 0o755); err == nil {
		// Resolve symlinks before Join can collapse a following ".." lexically.
		dir, err = filepath.EvalSymlinks(dir)
	}
	if err != nil {
		return "", errors.New("cannot prepare benchmark output directory")
	}
	// Never pair new evidence with a stale HTML report.
	for _, name := range []string{"report.html", "result.json"} {
		if _, err := os.Lstat(filepath.Join(dir, name)); err == nil {
			return "", fmt.Errorf("%s: %w", name, os.ErrExist)
		} else if !errors.Is(err, os.ErrNotExist) {
			return "", fmt.Errorf("cannot check for existing %s", name)
		}
	}
	return dir, nil
}

func publishArtifacts(dir string, data []byte) (string, error) {
	if err := publishFile(dir, "result.json", data); err != nil {
		return "", err
	}
	// Keep the JSON evidence even if rendering or publishing the HTML fails.
	html, err := artifact.HTML(data)
	if err != nil {
		return dir, errors.New("cannot render report.html")
	}
	return dir, publishFile(dir, "report.html", html)
}

func publishFile(dir, name string, data []byte) error {
	file, err := os.CreateTemp(dir, "."+name+"-*")
	if err != nil {
		return fmt.Errorf("cannot prepare %s", name)
	}
	_, err = file.Write(data)
	err = errors.Join(err, file.Close())
	if err == nil {
		err = os.Link(file.Name(), filepath.Join(dir, name))
	}
	err = errors.Join(err, os.Remove(file.Name()))
	if errors.Is(err, os.ErrExist) {
		return fmt.Errorf("%s: %w", name, os.ErrExist)
	}
	if err != nil {
		return fmt.Errorf("cannot publish %s", name)
	}
	return nil
}
