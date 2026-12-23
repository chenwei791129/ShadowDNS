package runner

import (
	"context"
	"errors"
)

func Reload(ctx context.Context, opts Options, cfg ThroughputOptions, percent int) (Result, error) {
	if percent != 0 && percent != 1 && percent != 100 {
		return Result{}, errors.New("--change-percent must be 0, 1 or 100")
	}
	return runLoad(ctx, opts, cfg, Result{Reload: &ReloadResult{Percent: percent}})
}

func Soak(ctx context.Context, opts Options, cfg ThroughputOptions) (Result, error) {
	if cfg.Scenario != "mixed" || cfg.Rate <= 0 {
		return Result{}, errors.New("soak requires --scenario mixed and a positive --rate")
	}
	return runLoad(ctx, opts, cfg, Result{Soak: &SoakResult{}})
}

func runLoad(ctx context.Context, opts Options, cfg ThroughputOptions, result Result) (Result, error) {
	if err := cfg.NormalizeFor(opts.Profile, result.Reload != nil); err != nil {
		return Result{}, err
	}
	opts.ECS = cfg.Scenario == "mixed"
	result.Throughput = &ThroughputResult{ThroughputOptions: cfg}
	return run(ctx, opts, result)
}
