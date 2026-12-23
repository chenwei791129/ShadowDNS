package runner

import (
	"errors"
	"fmt"
	"os/exec"
	"time"

	"github.com/chenwei791129/ShadowDNS/test/benchmark/dataset"
	"github.com/chenwei791129/ShadowDNS/test/benchmark/internal/benchpath"
)

type ThroughputOptions struct {
	DNSPyre      string        `json:"-"`
	Scenario     string        `json:"scenario"`
	Distribution string        `json:"distribution"`
	Transport    string        `json:"transport"`
	Concurrency  int           `json:"concurrency"`
	Rate         int           `json:"target_qps"`
	Duration     time.Duration `json:"duration_ns"`
	Warmup       time.Duration `json:"warmup_ns"`
}

// NormalizeFor checks a load step before starting the server or creating its dataset.
func (o *ThroughputOptions) NormalizeFor(profile string, reload bool) error {
	if err := o.normalize(); err != nil {
		return err
	}
	views, err := dataset.ViewCount(profile)
	if err != nil {
		return err
	}
	if o.Scenario == "mixed" {
		if o.Concurrency < views || (o.Rate > 0 && o.Rate < views) {
			return fmt.Errorf("mixed: --concurrency and nonzero --rate must each be at least %d (one per view)", views)
		}
	} else if reload && views > 1 {
		return errors.New("multi-view reload requires --scenario mixed")
	}
	return nil
}

func (o *ThroughputOptions) normalize() error {
	switch o.Scenario {
	case "direct", "cname", "multi", "nxdomain", "nodata", "wildcard", "aaaa", "txt", "mx", "ns", "soa", "mixed":
	default:
		return fmt.Errorf("unknown scenario %q", o.Scenario)
	}
	if o.Distribution == "" {
		o.Distribution = "uniform"
		if o.Scenario == "mixed" {
			o.Distribution = "hotspot"
		}
	}
	if o.Distribution != "uniform" && o.Distribution != "hotspot" {
		return errors.New("--distribution must be uniform or hotspot")
	}
	if o.Transport != "udp" && o.Transport != "tcp" {
		return errors.New("--transport must be udp or tcp")
	}
	if o.Concurrency <= 0 || o.Rate < 0 {
		return errors.New("--concurrency must be positive and --rate non-negative")
	}
	if o.Duration <= 0 || o.Warmup < 0 {
		return errors.New("--duration must be positive and --warmup non-negative")
	}
	if o.DNSPyre == "" {
		return errors.New("--dnspyre is required for load suites")
	}
	path, err := benchpath.Resolve(o.DNSPyre)
	if err != nil {
		return errors.New("--dnspyre: cannot resolve binary path")
	}
	if _, err := exec.LookPath(path); err != nil {
		return errors.New("--dnspyre: expected an executable file")
	}
	o.DNSPyre = path
	return nil
}
