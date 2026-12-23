// Package observe samples the benchmarked server without importing its internals.
package observe

import (
	"context"
	"fmt"
	"math"
	"net/http"
	"regexp"
	"time"

	"github.com/chenwei791129/ShadowDNS/test/benchmark/artifact"
	"github.com/chenwei791129/ShadowDNS/test/benchmark/dataset"
	dto "github.com/prometheus/client_model/go"
	"github.com/prometheus/common/expfmt"
	"github.com/prometheus/common/model"
)

// Snapshot records cumulative counters, not rates. Missing scalars are null;
// missing series have no map entry. View selections are split by ecs_geo.
type Snapshot struct {
	At              time.Time          `json:"at"`
	CPUSeconds      *float64           `json:"process_cpu_seconds_total"`
	HeapAllocBytes  *float64           `json:"heap_alloc_bytes"`
	GCCount         *uint64            `json:"gc_count"`
	GCPauseSeconds  *float64           `json:"gc_pause_seconds_total"`
	Goroutines      *float64           `json:"goroutines"`
	ZonesLoaded     map[string]float64 `json:"zones_loaded"`
	ZonesBackup     map[string]float64 `json:"zones_backup"`
	ViewSelected    map[string]float64 `json:"view_selected_without_ecs_geo"`
	ViewSelectedECS map[string]float64 `json:"view_selected_with_ecs_geo"`
	ECSIPv4Valid    *float64           `json:"ecs_ipv4_valid_total"`

	ServerVersion string `json:"-"`
	GoVersion     string `json:"-"`
	ReloadSuccess *int64 `json:"-"`
	ReloadFailure *int64 `json:"-"`

	// Publish only interval deltas for the load, never probe-inclusive totals.
	requests *int64
	rcodes   map[string]int64
	latency  *Latency
}

var serverVersion = regexp.MustCompile(`^(dev|v[0-9]{1,4}\.[0-9]{1,4}\.[0-9]{1,4}(-(alpha|beta|rc)\.?[0-9]{1,3})?)$`)

// Scrape reads one ShadowDNS Prometheus text exposition at the full metrics URL.
func Scrape(ctx context.Context, url string) (Snapshot, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return Snapshot{}, err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return Snapshot{}, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return Snapshot{}, fmt.Errorf("scrape metrics: %s", resp.Status)
	}
	at := time.Now()
	parser := expfmt.NewTextParser(model.UTF8Validation)
	families, err := parser.TextToMetricFamilies(resp.Body)
	if err != nil {
		return Snapshot{}, fmt.Errorf("parse metrics: %w", err)
	}
	s := Snapshot{
		At:              at,
		ZonesLoaded:     make(map[string]float64),
		ZonesBackup:     make(map[string]float64),
		ViewSelected:    make(map[string]float64),
		ViewSelectedECS: make(map[string]float64),
	}
	for name, family := range families {
		for _, metric := range family.GetMetric() {
			if name == "shadowdns_dns_request_duration_seconds" {
				if err := s.addLatency(metric.Histogram); err != nil {
					return Snapshot{}, err
				}
				continue
			}
			if name == "go_gc_duration_seconds" && metric.Summary != nil {
				s.GCCount = metric.Summary.SampleCount
				s.GCPauseSeconds = finite(metric.Summary.SampleSum)
				continue
			}
			v := value(metric)
			if name == "shadowdns_dns_requests_total" || name == "shadowdns_dns_responses_total" || name == "shadowdns_reload_total" {
				if v == nil || *v < 0 || *v != float64(int64(*v)) {
					return Snapshot{}, fmt.Errorf("invalid counter: %s", name)
				}
				switch name {
				case "shadowdns_reload_total":
					switch label(metric, "result") {
					case "success":
						s.ReloadSuccess = new(int64(*v))
					case "failure":
						s.ReloadFailure = new(int64(*v))
					}
				case "shadowdns_dns_requests_total":
					if s.requests == nil {
						s.requests = new(int64)
					}
					*s.requests += int64(*v)
				case "shadowdns_dns_responses_total":
					if s.rcodes == nil {
						s.rcodes = make(map[string]int64)
					}
					s.rcodes[label(metric, "rcode")] += int64(*v)
				}
				continue
			}
			if v == nil {
				continue
			}
			switch name {
			case "shadowdns_build_info":
				if len(family.Metric) == 1 && metric.Gauge != nil && *v == 1 {
					if version := label(metric, "version"); serverVersion.MatchString(version) {
						s.ServerVersion = version
					}
					if goVersion := artifact.AllowedGoVersion(label(metric, "goversion")); goVersion != nil {
						s.GoVersion = *goVersion
					}
				}
			case "process_cpu_seconds_total":
				s.CPUSeconds = v
			case "go_memstats_heap_alloc_bytes":
				s.HeapAllocBytes = v
			case "go_goroutines":
				s.Goroutines = v
			case "shadowdns_zones_loaded":
				s.ZonesLoaded[label(metric, "view")] = *v
			case "shadowdns_zones_backup":
				s.ZonesBackup[label(metric, "view")] = *v
			case "shadowdns_dns_view_selected_total":
				switch label(metric, "ecs_geo") {
				case "true":
					s.ViewSelectedECS[label(metric, "view")] = *v
				case "false":
					s.ViewSelected[label(metric, "view")] = *v
				}
			case "shadowdns_dns_ecs_queries_total":
				if label(metric, "family") == "ipv4" && label(metric, "status") == "valid" {
					s.ECSIPv4Valid = v
				}
			}
		}
	}
	return s, nil
}

func finite(v *float64) *float64 {
	if v == nil || math.IsNaN(*v) || math.IsInf(*v, 0) {
		return nil
	}
	return v
}

func value(m *dto.Metric) *float64 {
	switch {
	case m.Gauge != nil:
		return finite(m.Gauge.Value)
	case m.Counter != nil:
		return finite(m.Counter.Value)
	case m.Untyped != nil:
		return finite(m.Untyped.Value)
	}
	return nil
}

func label(m *dto.Metric, name string) string {
	for _, pair := range m.GetLabel() {
		if pair.GetName() == name {
			return pair.GetValue()
		}
	}
	return ""
}

// Validate checks loaded zones and counter deltas across a single interval.
func (s Snapshot) Validate(before Snapshot, m dataset.Manifest, ecs bool, perView int) error {
	if len(m.Views) == 0 {
		return fmt.Errorf("manifest has no views")
	}
	wantBackups := m.Zones - m.Roots
	for _, v := range m.Views {
		roots, hasRoots := s.ZonesLoaded[v.Name]
		backups, hasBackups := s.ZonesBackup[v.Name]
		if !hasRoots || !hasBackups {
			return fmt.Errorf("missing zone counts for view %q", v.Name)
		}
		if roots != float64(m.Roots) || backups != float64(wantBackups) {
			return fmt.Errorf("view %q: got %g roots and %g backups, want %d and %d", v.Name, roots, backups, m.Roots, wantBackups)
		}
		if ecs {
			// Prometheus creates the ECS series on the first matching query.
			delta := s.ViewSelectedECS[v.Name] - before.ViewSelectedECS[v.Name]
			if delta != float64(perView) {
				return fmt.Errorf("view %q: got %g ECS geo hits, want %d", v.Name, delta, perView)
			}
		}
	}
	if len(s.ZonesLoaded) != len(m.Views) || len(s.ZonesBackup) != len(m.Views) {
		return fmt.Errorf("unexpected views in zone counts")
	}
	fallback := m.Views[len(m.Views)-1].Name
	start, ok := before.ViewSelected[fallback]
	if !ok {
		return fmt.Errorf("missing fallback view %q baseline", fallback)
	}
	if delta := s.ViewSelected[fallback] - start; delta != float64(perView) {
		return fmt.Errorf("fallback view %q: got %g hits without ECS, want %d", fallback, delta, perView)
	}
	if ecs {
		if s.ECSIPv4Valid == nil {
			return fmt.Errorf("missing valid IPv4 ECS counter")
		}
		delta := *s.ECSIPv4Valid
		if before.ECSIPv4Valid != nil {
			delta -= *before.ECSIPv4Valid
		}
		if want := perView * len(m.Views); delta != float64(want) {
			return fmt.Errorf("got %g valid IPv4 ECS queries, want %d", delta, want)
		}
	}
	return nil
}
