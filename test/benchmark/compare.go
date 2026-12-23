package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/chenwei791129/ShadowDNS/test/benchmark/artifact"
	"github.com/chenwei791129/ShadowDNS/test/benchmark/compare"
	"github.com/chenwei791129/ShadowDNS/test/benchmark/dataset"
	"github.com/chenwei791129/ShadowDNS/test/benchmark/internal/benchpath"
	"github.com/chenwei791129/ShadowDNS/test/benchmark/probe"
	"github.com/chenwei791129/ShadowDNS/test/benchmark/runner"
)

type comparePlan struct {
	preset, baseline, candidate, output string
	opts                                runner.Options
	load                                runner.ThroughputOptions
	groups                              []compare.Group
	rounds                              int
	formal                              bool
}

type compareResult struct {
	compare.Decision
	publishedDir  string
	Rounds        []compare.Pair `json:"rounds"`
	Preset        string         `json:"preset"`
	Formal        bool           `json:"formal"`
	BaselineTool  artifact.Tool  `json:"baseline_tool"`
	CandidateTool artifact.Tool  `json:"candidate_tool"`
}

func runCompare(args []string) error {
	p, err := parseCompare(args)
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
	defer stop()
	result, err := p.run(ctx, runner.Throughput)
	stop()
	if result.Verdict != "" {
		fmt.Printf("Comparison: %s\n", result.Verdict)
	}
	if result.publishedDir != "" {
		fmt.Printf("Benchmark results: %s\n", result.publishedDir)
	}
	return err
}

func parseCompare(args []string) (comparePlan, error) {
	var p comparePlan
	f := flag.NewFlagSet("compare", flag.ContinueOnError)
	// The flag package echoes invalid values, which can include private paths.
	f.SetOutput(io.Discard)
	f.StringVar(&p.baseline, "baseline", "", "path to baseline ShadowDNS (required)")
	f.StringVar(&p.candidate, "candidate", "", "path to candidate ShadowDNS (required)")
	f.StringVar(&p.load.DNSPyre, "dnspyre", "", "path to pinned dnspyre (required)")
	f.StringVar(&p.output, "output", "", "directory for result.json and report.html (default: new directory under benchmark-results/)")
	f.StringVar(&p.preset, "preset", "standard", "quick (informal), standard or full")
	f.Int64Var(&p.opts.Seed, "seed", 42, "dataset seed")
	f.IntVar(&p.opts.GOMAXPROCS, "gomaxprocs", 0, "server Go parallelism (default: half the available CPUs, at least one)")
	f.StringVar(&p.opts.Profile, "profile", "", "override the preset dataset profile")
	f.DurationVar(&p.load.Warmup, "warmup", 0, "override warmup per measurement (0 disables)")
	f.DurationVar(&p.load.Duration, "duration", 0, "override measurement duration")
	f.IntVar(&p.rounds, "rounds", 0, "override paired rounds per scenario and mode")
	f.IntVar(&p.load.Concurrency, "concurrency", 16, "total UDP workers")
	f.IntVar(&p.load.Rate, "rate", 0, "total QPS (0 unlimited)")
	if err := f.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			f.SetOutput(os.Stderr)
			f.Usage()
			return p, err
		}
		return p, errors.New("invalid compare flags; see compare --help")
	}
	if f.NArg() != 0 {
		return p, errors.New("unexpected compare argument")
	}
	set := make(map[string]bool)
	f.Visit(func(f *flag.Flag) { set[f.Name] = true })
	if set["gomaxprocs"] && p.opts.GOMAXPROCS <= 0 {
		return p, errors.New("--gomaxprocs must be positive")
	}
	if err := p.applyPreset(set); err != nil {
		return p, err
	}
	if _, err := dataset.ViewCount(p.opts.Profile); err != nil {
		return p, errors.New("unknown --profile")
	}
	p.opts.Quiet = true
	p.load.Transport = "udp"
	// Every preset includes mixed, which has the strictest per-view budgets.
	cfg := p.load
	cfg.Scenario = "mixed"
	if err := cfg.NormalizeFor(p.opts.Profile, false); err != nil {
		return p, err
	}
	for _, binary := range []struct{ flag, path string }{{"baseline", p.baseline}, {"candidate", p.candidate}} {
		path := binary.path
		if path == "" {
			return p, fmt.Errorf("--%s is required", binary.flag)
		}
		if !filepath.IsAbs(path) {
			path = "./" + path // Never search PATH for a supplied filename.
		}
		if _, err := exec.LookPath(path); err != nil {
			return p, fmt.Errorf("--%s: expected an executable file", binary.flag)
		}
	}
	return p, nil
}

func (p *comparePlan) applyPreset(set map[string]bool) error {
	profile, rounds := "medium", 3
	warmup, duration := 30*time.Second, 60*time.Second
	modes := []string{"alias"}
	scenarios := []string{"direct", "cname", "mixed"}
	switch p.preset {
	case "quick":
		profile, rounds = "small", 1
		warmup, duration = 10*time.Second, 30*time.Second
		scenarios = []string{"mixed"}
	case "standard":
	case "full":
		profile, duration = "large", 180*time.Second
		modes = append(modes, "standalone")
		scenarios = append(scenarios, "multi", "nxdomain", "nodata", "wildcard", "aaaa", "txt", "mx", "ns", "soa")
	default:
		return errors.New("--preset must be quick, standard or full")
	}
	if !set["profile"] {
		p.opts.Profile = profile
	}
	if !set["rounds"] {
		p.rounds = rounds
	}
	if !set["warmup"] {
		p.load.Warmup = warmup
	}
	if !set["duration"] {
		p.load.Duration = duration
	}
	if p.rounds <= 0 {
		return errors.New("--rounds must be positive")
	}
	p.formal = p.preset != "quick" && p.opts.Profile == profile && p.rounds == rounds &&
		p.load.Warmup == warmup && p.load.Duration == duration && p.load.Concurrency == 16 && p.load.Rate == 0
	for _, mode := range modes {
		for _, scenario := range scenarios {
			p.groups = append(p.groups, compare.Group{Scenario: scenario, Mode: mode})
		}
	}
	return nil
}

type measureThroughput func(context.Context, runner.Options, runner.ThroughputOptions) (runner.Result, error)

func pinExecutable(src, dst string) error {
	// Reject devices and FIFOs before opening them, just as fingerprinting does.
	info, err := os.Stat(src)
	if err != nil || !info.Mode().IsRegular() {
		return errors.New("expected a regular file")
	}
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer func() { _ = in.Close() }()
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o700)
	if err != nil {
		return err
	}
	_, err = io.Copy(out, in)
	return errors.Join(err, out.Close())
}

func (p comparePlan) run(ctx context.Context, measure measureThroughput) (_ compareResult, err error) {
	// Fingerprint and run the same copies even if a build replaces the inputs between rounds.
	tmp, err := benchpath.MkdirTemp("shadowdns-compare-*")
	if err != nil {
		return compareResult{}, errors.New("cannot prepare comparison executables")
	}
	defer func() {
		if os.RemoveAll(tmp) != nil {
			err = errors.Join(err, errors.New("cannot remove comparison executables"))
		}
	}()
	for _, tool := range []struct {
		name string
		path *string
	}{{"baseline", &p.baseline}, {"candidate", &p.candidate}, {"dnspyre", &p.load.DNSPyre}} {
		dst := filepath.Join(tmp, tool.name)
		if err := pinExecutable(*tool.path, dst); err != nil {
			return compareResult{}, fmt.Errorf("compare --%s: cannot copy executable file", tool.name)
		}
		*tool.path = dst
	}
	meta, err := artifact.Collect(p.baseline, p.load.DNSPyre)
	if err != nil {
		return compareResult{}, fmt.Errorf("compare --baseline and --dnspyre: %w", err)
	}
	candidate, err := artifact.Collect(p.candidate, "")
	if err != nil {
		return compareResult{}, fmt.Errorf("compare --candidate: %w", err)
	}
	dir, err := prepareOutput(p.output, "compare")
	if err != nil {
		return compareResult{}, err
	}
	r := compareResult{Preset: p.preset, Formal: p.formal}
	var baselineVersions, candidateVersions runner.Versions
	var aborted error
rounds:
	for _, group := range p.groups {
		for i := range p.rounds {
			pair := compare.Pair{Round: i + 1, Scenario: group.Scenario, Mode: group.Mode, Order: "AB"}
			if i%2 == 1 {
				pair.Order = "BA"
			}
			for _, side := range pair.Order {
				name, binary, dest, versions := "baseline", p.baseline, &pair.Baseline, &baselineVersions
				if side == 'B' {
					name, binary, dest, versions = "candidate", p.candidate, &pair.Candidate, &candidateVersions
				}
				opts, cfg := p.opts, p.load
				opts.Mode, opts.Binary, cfg.Scenario = group.Mode, binary, group.Scenario
				result, err := measure(ctx, opts, cfg)
				versions.Merge(result.ServerVersions())
				*dest = recordSide(ctx, &pair, name, &result, err)
				if pair.FailedSide != "" {
					break
				}
			}
			r.Rounds = append(r.Rounds, pair)
			if pair.FailedSide != "" {
				aborted = fmt.Errorf("%s measurement aborted: %v", pair.FailedSide, pair.InvalidReasons)
				break rounds
			}
		}
	}
	r.BaselineTool = observedTool(meta.Server, baselineVersions)
	r.CandidateTool = observedTool(candidate.Server, candidateVersions)
	meta.Server = r.BaselineTool
	r.Decision = compare.Evaluate(r.Rounds, p.groups, p.rounds, p.formal)
	data, err := artifact.Encode("compare", r.Verdict, meta, r)
	if err != nil {
		return r, err
	}
	r.publishedDir, err = publishArtifacts(dir, data)
	if aborted != nil {
		err = errors.Join(aborted, err)
	} else if r.Verdict == "FAIL" || (p.formal && r.Verdict == "INCONCLUSIVE") {
		err = errors.Join(fmt.Errorf("comparison %s: %v", r.Verdict, r.Reasons), err)
	}
	return r, err
}

// Publish completed measurements only. Early answer failures have reproducible
// inputs, but no usable metrics, even if shutdown failed as well.
func recordSide(ctx context.Context, pair *compare.Pair, side string, result *runner.Result, err error) *runner.Result {
	if result.Throughput != nil {
		result.Throughput.Processes.Inputs = nil // Do not retain raw client reports across rounds.
	}
	if err == nil {
		// A signal during server shutdown can follow a successful measurement.
		if ctx.Err() != nil {
			pair.FailedSide = side
			pair.InvalidReasons = []string{"interrupted"}
		}
		return result
	}
	pair.FailedSide = side
	if errors.Is(err, probe.ErrInvalidAnswer) {
		pair.InvalidReasons = []string{"wrong_answer"}
		if errors.Is(err, runner.ErrWarmupAnswer) {
			pair.InvalidReasons = append(pair.InvalidReasons, runner.InvalidAnswerReason(err))
		}
		pair.Reproduction = result.Reproduction()
	} else if _, ok := errors.AsType[*runner.ShutdownError](err); ok {
		pair.InvalidReasons = []string{"shutdown_failed"}
		if ctx.Err() != nil && errors.Is(err, context.Cause(ctx)) {
			pair.InvalidReasons = []string{"interrupted"}
		}
		return result
	} else if ctx.Err() != nil {
		pair.InvalidReasons = []string{"interrupted"}
	} else {
		pair.InvalidReasons = []string{"measurement_failed"}
	}
	return nil
}
