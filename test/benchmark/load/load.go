// Package load runs the pinned dnspyre CLI against a prepared query list.
package load

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"sync"
	"syscall"
	"time"

	"github.com/chenwei791129/ShadowDNS/test/benchmark/dataset"
	"github.com/chenwei791129/ShadowDNS/test/benchmark/internal/benchpath"
	"github.com/chenwei791129/ShadowDNS/test/benchmark/stats"
)

type Config struct {
	Binary, Address, QueryFile, QType, Transport string
	Views                                        []dataset.View // nil runs one client without ECS
	Concurrency, Rate                            int            // totals across clients; zero rate is unlimited
	Duration                                     time.Duration
}

// Result measures client processes, not packets. Elapsed spans release of the
// start barrier through the last Wait (including report generation). StartSkew
// is the spread of successful Start returns, not the spread of first queries.
type Result struct {
	Inputs     []stats.Input `json:"-"`
	Elapsed    time.Duration `json:"elapsed_ns"`
	StartSkew  time.Duration `json:"start_skew_ns"`
	CPUSeconds float64       `json:"cpu_seconds"`
	CPUCores   float64       `json:"cpu_cores"`
	// In input order. These lifetime high-water marks need not coincide.
	ProcessPeakRSSBytes []*uint64 `json:"process_peak_rss_bytes"`
}

func (cfg Config) validate(n int) error {
	if !filepath.IsAbs(cfg.Binary) || !filepath.IsAbs(cfg.QueryFile) {
		return errors.New("dnspyre and query file paths must be absolute")
	}
	host, port, err := net.SplitHostPort(cfg.Address)
	if err != nil || host == "" || port == "" {
		return errors.New("expected a DNS server host:port")
	}
	if cfg.Transport != "udp" && cfg.Transport != "tcp" {
		return errors.New("transport must be udp or tcp")
	}
	if cfg.QType == "" || cfg.Duration <= 0 {
		return errors.New("query type and positive duration required")
	}
	if cfg.Concurrency < n || (cfg.Rate != 0 && cfg.Rate < n) {
		return fmt.Errorf("concurrency and nonzero rate must each be at least %d", n)
	}
	if cfg.Views != nil && len(cfg.Views) == 0 {
		return errors.New("ECS requires at least one view")
	}
	for _, view := range cfg.Views {
		if _, err := netip.ParsePrefix(view.ECS); err != nil {
			return errors.New("invalid ECS prefix")
		}
	}
	// An empty @file makes dnspyre fall back to its built-in domain list.
	info, err := os.Stat(cfg.QueryFile)
	if err != nil {
		return fmt.Errorf("check query file: %w", withoutPath(err))
	}
	if !info.Mode().IsRegular() || info.Size() == 0 {
		return errors.New("expected a nonempty query file")
	}
	return nil
}

// Share returns process i's allocation of a budget split among n clients.
func Share(total, i, n int) int {
	v := total / n
	if i < total%n {
		v++
	}
	return v
}

func (cfg Config) args(i, n int, csv string) []string {
	args := []string{
		"--server=" + cfg.Address, "--type=" + cfg.QType, "--duration=" + cfg.Duration.String(),
		"--concurrency=" + strconv.Itoa(Share(cfg.Concurrency, i, n)), "--rate-limit=" + strconv.Itoa(Share(cfg.Rate, i, n)),
		"--json", "--codes", "--csv=" + csv, "--min=1ns", "--max=10s", "--precision=3",
		"--no-distribution", "--no-progress", "--no-color",
	}
	if cfg.Transport == "tcp" {
		args = append(args, "--tcp")
	}
	if cfg.Views != nil {
		args = append(args, "--ecs="+cfg.Views[i].ECS)
	}
	return append(args, "@"+cfg.QueryFile)
}

type client struct {
	started, finished time.Time
	state             *os.ProcessState
	input             stats.Input
}

func (c *client) run(cmd *exec.Cmd, csv string) error {
	var stdout bytes.Buffer
	cmd.Stdout = &stdout
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("start: %w", withoutPath(err))
	}
	c.started = time.Now()
	waitErr := cmd.Wait()
	c.finished = time.Now()
	histogram, err := os.ReadFile(filepath.Join(cmd.Dir, csv))
	input := stats.Input{JSON: stdout.Bytes(), CSV: histogram}
	if waitErr != nil {
		// A client can finish its report before failing or being killed. Keep
		// complete reports only; a missing histogram also fails validation.
		if _, err := stats.Merge([]stats.Input{input}, time.Second); err == nil {
			c.input = input
		}
		return waitErr
	}
	if err != nil {
		return fmt.Errorf("read histogram: %w", withoutPath(err))
	}
	if stdout.Len() == 0 || len(histogram) == 0 {
		return errors.New("empty dnspyre report")
	}
	c.state = cmd.ProcessState
	c.input = input
	return nil
}

// Run starts one dnspyre process per view and reaps all clients on any failure.
func Run(ctx context.Context, cfg Config) (result Result, err error) {
	if cause := context.Cause(ctx); cause != nil {
		return Result{}, cause
	}
	n := max(1, len(cfg.Views))
	if err := cfg.validate(n); err != nil {
		return Result{}, err
	}
	dir, err := benchpath.MkdirTemp("shadowdns-load-*")
	if err != nil {
		return Result{}, fmt.Errorf("create client directory: %w", withoutPath(err))
	}
	defer func() {
		if removeErr := os.RemoveAll(dir); removeErr != nil {
			err = errors.Join(err, fmt.Errorf("remove client directory: %w", withoutPath(removeErr)))
		}
	}()

	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	clients := make([]client, n)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := range clients {
		csv := strconv.Itoa(i) + ".csv"
		cmd := exec.CommandContext(ctx, cfg.Binary, cfg.args(i, n, csv)...)
		cmd.Dir = dir
		wg.Go(func() {
			<-start
			if err := clients[i].run(cmd, csv); err != nil {
				cancel(fmt.Errorf("dnspyre client %d: %w", i+1, err))
			}
		})
	}
	begin := time.Now()
	close(start)
	wg.Wait()
	return collect(clients, begin, context.Cause(ctx))
}

func collect(clients []client, begin time.Time, cause error) (Result, error) {
	var result Result
	if cause != nil {
		// Preserve only finished reports, in their original worker slots, for
		// answer checks. A failed run has no publishable process metrics.
		for i, c := range clients {
			if c.input.JSON == nil {
				continue
			}
			if result.Inputs == nil {
				result.Inputs = make([]stats.Input, len(clients))
			}
			result.Inputs[i] = c.input
			result.Elapsed = max(result.Elapsed, c.finished.Sub(begin))
		}
		return result, cause
	}

	first, last := clients[0].started, clients[0].started
	for _, c := range clients {
		if c.started.Before(first) {
			first = c.started
		}
		if c.started.After(last) {
			last = c.started
		}
		result.Elapsed = max(result.Elapsed, c.finished.Sub(begin))
		result.Inputs = append(result.Inputs, c.input)
		result.CPUSeconds += (c.state.UserTime() + c.state.SystemTime()).Seconds()
		result.ProcessPeakRSSBytes = append(result.ProcessPeakRSSBytes, peakRSS(c.state))
	}
	result.StartSkew = last.Sub(first)
	result.CPUCores = result.CPUSeconds / result.Elapsed.Seconds()
	return result, nil
}

func peakRSS(state *os.ProcessState) *uint64 {
	usage, ok := state.SysUsage().(*syscall.Rusage)
	if !ok || usage.Maxrss <= 0 {
		return nil
	}
	switch runtime.GOOS {
	case "linux":
		return new(uint64(usage.Maxrss) * 1024) // Linux reports KiB.
	case "darwin":
		return new(uint64(usage.Maxrss)) // Darwin reports bytes.
	default:
		return nil
	}
}

func withoutPath(err error) error {
	if e, ok := errors.AsType[*os.PathError](err); ok {
		return e.Err
	}
	return err
}
