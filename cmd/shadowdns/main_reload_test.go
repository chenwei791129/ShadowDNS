package main

// Tests for the reload-coverage-and-metrics change: GeoIP reload with
// reachability-driven generation lifetime (the reload path closes no
// superseded generation; a retained reference stays usable), RRL limiter
// rebuild, query-log re-apply, reload metrics, SIGUSR1-after-reload semantics,
// and the shutdown-order contract.
//
// All fixture domains use RFC 2606 names; all paths live under t.TempDir().

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/maxmind/mmdbwriter/mmdbtype"
	"github.com/miekg/dns"
	dto "github.com/prometheus/client_model/go"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"

	"github.com/chenwei791129/ShadowDNS/internal/api"
	"github.com/chenwei791129/ShadowDNS/internal/ephemeral"
	"github.com/chenwei791129/ShadowDNS/internal/metrics"
	"github.com/chenwei791129/ShadowDNS/internal/querylog"
	"github.com/chenwei791129/ShadowDNS/internal/ratelimit"
	"github.com/chenwei791129/ShadowDNS/internal/server"
	"github.com/chenwei791129/ShadowDNS/internal/shadowdnscfg"
)

// ---------------------------------------------------------------------------
// fixture helpers
// ---------------------------------------------------------------------------

// buildDataMMDBs writes country/ASN mmdbs into dir carrying a record for
// 203.0.113.0/24 (TEST-NET-3), so a Lookup distinguishes an open handle
// (returns iso, true) from a closed one (returns "", false).
func buildDataMMDBs(t *testing.T, dir, iso string, asnNum uint32) {
	t.Helper()
	buildMMDBPair(t, dir, "203.0.113.0/24",
		mmdbtype.Map{"country": mmdbtype.Map{"iso_code": mmdbtype.String(iso)}},
		mmdbtype.Map{"autonomous_system_number": mmdbtype.Uint32(asnNum)},
	)
}

// patchNamedConfOptions rewrites named.conf from the given original contents,
// inserting extra directives just before "recursion no;" in the options block.
func patchNamedConfOptions(t *testing.T, dir, orig, extra string) {
	t.Helper()
	patched := strings.Replace(orig, "recursion no;", extra+"\n    recursion no;", 1)
	if patched == orig {
		t.Fatal("patchNamedConfOptions: anchor 'recursion no;' not found")
	}
	if err := os.WriteFile(filepath.Join(dir, "named.conf"), []byte(patched), 0o644); err != nil {
		t.Fatalf("write patched named.conf: %v", err)
	}
}

// readNamedConf returns the current named.conf contents in dir.
func readNamedConf(t *testing.T, dir string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(dir, "named.conf"))
	if err != nil {
		t.Fatalf("read named.conf: %v", err)
	}
	return string(data)
}

// attachQueryLog mirrors run()'s startup wiring for tests that call reload()
// directly: it opens the query log named by qlState's current cfg and installs
// the logger and sink on srv / qlState.
func attachQueryLog(t *testing.T, srv *server.Server, qlState *atomic.Pointer[queryLogState]) {
	t.Helper()
	st := qlState.Load()
	if st.cfg == nil {
		t.Fatal("attachQueryLog: fixture named.conf has no logging block")
	}
	lg, sink, err := querylog.New(st.cfg.FilePath, querylog.Config{
		PrintTime:     st.cfg.PrintTime,
		PrintCategory: st.cfg.PrintCategory,
		PrintSeverity: st.cfg.PrintSeverity,
	})
	if err != nil {
		t.Fatalf("attachQueryLog: %v", err)
	}
	srv.QueryLog.Store(lg)
	qlState.Store(&queryLogState{cfg: st.cfg, sink: sink})
	t.Cleanup(func() {
		if cur := qlState.Load(); cur.sink != nil {
			_ = cur.sink.Close()
		}
	})
}

// metricFamilies gathers all metric families from m keyed by name.
func metricFamilies(t *testing.T, m *metrics.Metrics) map[string]*dto.MetricFamily {
	t.Helper()
	mfs, err := m.Gather()
	if err != nil {
		t.Fatalf("gather: %v", err)
	}
	out := make(map[string]*dto.MetricFamily, len(mfs))
	for _, mf := range mfs {
		out[mf.GetName()] = mf
	}
	return out
}

// reloadCounterValue returns shadowdns_reload_total{result=<result>}.
func reloadCounterValue(t *testing.T, m *metrics.Metrics, result string) float64 {
	t.Helper()
	mf, ok := metricFamilies(t, m)["shadowdns_reload_total"]
	if !ok {
		t.Fatal("shadowdns_reload_total not found")
	}
	for _, metric := range mf.GetMetric() {
		for _, l := range metric.GetLabel() {
			if l.GetName() == "result" && l.GetValue() == result {
				return metric.GetCounter().GetValue()
			}
		}
	}
	t.Fatalf("series shadowdns_reload_total{result=%q} not found", result)
	return 0
}

// lastReloadGauge returns shadowdns_config_last_reload_success_timestamp_seconds.
func lastReloadGauge(t *testing.T, m *metrics.Metrics) float64 {
	t.Helper()
	mf, ok := metricFamilies(t, m)["shadowdns_config_last_reload_success_timestamp_seconds"]
	if !ok {
		t.Fatal("last-reload-success gauge not found")
	}
	return mf.GetMetric()[0].GetGauge().GetValue()
}

// geoipGaugeSeries returns database → build_time label values of
// shadowdns_geoip_db_info, asserting at most one series per database.
func geoipGaugeSeries(t *testing.T, m *metrics.Metrics) map[string]string {
	t.Helper()
	out := map[string]string{}
	mf, ok := metricFamilies(t, m)["shadowdns_geoip_db_info"]
	if !ok {
		return out
	}
	for _, metric := range mf.GetMetric() {
		var db, bt string
		for _, l := range metric.GetLabel() {
			switch l.GetName() {
			case "database":
				db = l.GetValue()
			case "build_time":
				bt = l.GetValue()
			}
		}
		if prev, dup := out[db]; dup {
			t.Errorf("database %q has multiple build_time series (%q and %q); stale series must be deleted", db, prev, bt)
		}
		out[db] = bt
	}
	return out
}

// ---------------------------------------------------------------------------
// 9.3 GeoIP reload
// ---------------------------------------------------------------------------

func TestReloadGeoIP(t *testing.T) {
	dir := setupReloadTestDir(t)
	geoDir := filepath.Join(dir, "geoip")
	// Replace the empty fixture mmdbs with data-bearing ones so handle
	// closure is observable through Lookup.
	buildDataMMDBs(t, geoDir, "JP", 64500)

	srv, geo, qlState, opts := startReloadTestServer(t, dir)
	defer geo.closeAll(zap.NewNop())
	m := metrics.New()
	srv.Metrics = m

	testIP := netip.MustParseAddr("203.0.113.50")
	gen1 := geo.country
	if iso, ok := gen1.Lookup(testIP); !ok || iso != "JP" {
		t.Fatalf("fixture lookup = (%q, %v), want (JP, true)", iso, ok)
	}

	// --- successful reload: new handles installed, retained generation stays
	// usable (the reload path closes nothing) ---
	if err := reload(context.Background(), opts, srv, geo, qlState, zap.NewNop()); err != nil {
		t.Fatalf("reload: %v", err)
	}
	if geo.country == gen1 {
		t.Error("geo.country still points at the startup handle; reload must open a new one")
	}
	if iso, ok := gen1.Lookup(testIP); !ok || iso != "JP" {
		t.Errorf("retained generation lookup after one reload = (%q, %v); the reload path must not close it", iso, ok)
	}

	wantSeries := map[string]string{
		"country": time.Unix(int64(geo.country.Metadata().BuildEpoch), 0).UTC().Format(time.RFC3339),
		"asn":     time.Unix(int64(geo.asn.Metadata().BuildEpoch), 0).UTC().Format(time.RFC3339),
	}
	got := geoipGaugeSeries(t, m)
	for db, want := range wantSeries {
		if got[db] != want {
			t.Errorf("geoip_db_info{database=%q} build_time = %q, want %q", db, got[db], want)
		}
	}

	// --- second reload: generation 1 is still usable (reachability-driven;
	// the reload path closed nothing across two successive reloads) ---
	if err := reload(context.Background(), opts, srv, geo, qlState, zap.NewNop()); err != nil {
		t.Fatalf("second reload: %v", err)
	}
	if iso, ok := gen1.Lookup(testIP); !ok || iso != "JP" {
		t.Errorf("retained generation lookup after two reloads = (%q, %v); the reload path must not close it", iso, ok)
	}

	// --- GeoIP failure preserves existing handles and counts a failure ---
	cur := geo.country
	failuresBefore := reloadCounterValue(t, m, "failure")
	if err := os.RemoveAll(geoDir); err != nil {
		t.Fatalf("remove geoip dir: %v", err)
	}
	err := reload(context.Background(), opts, srv, geo, qlState, zap.NewNop())
	if err == nil {
		t.Fatal("expected reload error when the GeoIP directory is gone")
	}
	if geo.country != cur {
		t.Error("GeoIP handles changed despite reload failure")
	}
	if got := reloadCounterValue(t, m, "failure"); got != failuresBefore+1 {
		t.Errorf("failure counter = %v, want %v", got, failuresBefore+1)
	}

	// --- empty geoip-directory counts as unset: with no geo rules in the
	// fixture (the view matches `any;`), the reload proceeds with nil
	// handles instead of failing (geoip-optional semantics) ---
	orig := readNamedConf(t, dir)
	patched := strings.Replace(orig, fmt.Sprintf("geoip-directory %q;", geoDir), `geoip-directory "";`, 1)
	if patched == orig {
		t.Fatal("failed to blank geoip-directory in named.conf fixture")
	}
	if werr := os.WriteFile(filepath.Join(dir, "named.conf"), []byte(patched), 0o644); werr != nil {
		t.Fatalf("write named.conf: %v", werr)
	}
	if err := reload(context.Background(), opts, srv, geo, qlState, zap.NewNop()); err != nil {
		t.Errorf("empty geoip-directory with no geo rules must reload successfully, got: %v", err)
	}
	if geo.country != nil || geo.asn != nil {
		t.Error("GeoIP handles must be nil after reloading with empty geoip-directory and no geo rules")
	}
}

// ---------------------------------------------------------------------------
// geoip-optional: reload transition states
// ---------------------------------------------------------------------------

// observedReload runs reload() with an observer-backed logger and returns the
// captured logs alongside the reload error.
func observedReload(t *testing.T, opts runOptions, srv *server.Server, geo *geoipRuntime, qlState *atomic.Pointer[queryLogState]) (*observer.ObservedLogs, error) {
	t.Helper()
	logger, logs := newObservedLogger()
	err := reload(context.Background(), opts, srv, geo, qlState, logger)
	return logs, err
}

// requireReloadCompleteGeoIPEnabled asserts the reload-completion log entry
// carries the geoip_enabled boolean field with the expected value.
func requireReloadCompleteGeoIPEnabled(t *testing.T, logs *observer.ObservedLogs, want bool) {
	t.Helper()
	entries := logs.FilterMessage("reload complete").All()
	if len(entries) != 1 {
		t.Fatalf("expected 1 'reload complete' entry, got %d", len(entries))
	}
	requireBoolField(t, entries[0], "geoip_enabled", want)
}

// countECSWarnings returns the number of warn-level entries mentioning ECS.
func countECSWarnings(logs *observer.ObservedLogs) int {
	n := 0
	for _, e := range logs.All() {
		if e.Level == zapcore.WarnLevel && strings.Contains(e.Message, "ECS") {
			n++
		}
	}
	return n
}

// TestReload_EnablesGeoIP covers the no-geo→geo transition: a server started
// without GeoIP reloads a config that adds geoip-directory and a geo-rule
// view; queries must then route through the new mmdb. The failure direction
// (mmdb missing) must keep the previous GeoIP-less state.
func TestReload_EnablesGeoIP(t *testing.T) {
	dir, masterZones := setupGeoIPOptionalTestDir(t, "", "any;")
	srv, geo, qlState, opts := startReloadTestServer(t, dir)
	defer geo.closeAll(zap.NewNop())
	m := metrics.New()
	srv.Metrics = m

	// --- failure direction first: directory set but no mmdb → keep-old ---
	emptyGeoDir := filepath.Join(dir, "geoip")
	if err := os.MkdirAll(emptyGeoDir, 0o755); err != nil {
		t.Fatalf("mkdir geoip: %v", err)
	}
	writeNamedConfFixture(t, dir, masterZones, fmt.Sprintf("geoip-directory %q;", emptyGeoDir))
	prevState := srv.CurrentState()
	if _, err := observedReload(t, opts, srv, geo, qlState); err == nil {
		t.Fatal("expected reload failure when geoip-directory has no mmdb files")
	}
	if geo.country != nil || geo.asn != nil {
		t.Error("GeoIP handles installed despite reload failure; previous GeoIP-less state must be kept")
	}
	if srv.CurrentState() != prevState {
		t.Error("state swapped despite reload failure")
	}
	if got := reloadCounterValue(t, m, "failure"); got != 1 {
		t.Errorf("failure counter = %v, want 1", got)
	}

	// --- success direction: mmdb present, view switches to a geo rule ---
	// 127.0.0.0/8 carries iso JP so the in-process test query (source
	// 127.0.0.1) can only succeed through the freshly opened mmdb.
	buildMMDBPair(t, emptyGeoDir, "127.0.0.0/8",
		mmdbtype.Map{"country": mmdbtype.Map{"iso_code": mmdbtype.String("JP")}},
		mmdbtype.Map{"autonomous_system_number": mmdbtype.Uint32(64500)},
	)
	writeMasterZonesFixture(t, dir, "view-th", "geoip country JP;")
	logs, err := observedReload(t, opts, srv, geo, qlState)
	if err != nil {
		t.Fatalf("reload enabling GeoIP: %v", err)
	}
	if geo.country == nil || geo.asn == nil {
		t.Fatal("GeoIP handles not installed by the enabling reload")
	}
	requireReloadCompleteGeoIPEnabled(t, logs, true)
	if series := geoipGaugeSeries(t, m); len(series) != 2 {
		t.Errorf("geoip_db_info series = %v, want country and asn", series)
	}
	// The view now matches only via `geoip country JP;`: a NOERROR answer
	// proves the query path resolves views through the new mmdb.
	resp := reloadQuery(t, srv, "example.com.", dns.TypeA)
	requireARecord(t, resp, "203.0.113.10")
}

// TestReload_DisablesGeoIP covers the geo→no-geo transition: the outgoing
// generation is dropped (not parked, not closed) so a retained reference to it
// stays usable, the metric series disappear, the completion log reports
// geoip_enabled=false, and the ECS warning fires when --ecs-enable is active. A
// consecutive geo↔no-geo round must not panic and must still close nothing.
func TestReload_DisablesGeoIP(t *testing.T) {
	dir := setupReloadTestDir(t)
	geoDir := filepath.Join(dir, "geoip")
	buildDataMMDBs(t, geoDir, "JP", 64500)
	geoConf := readNamedConf(t, dir)
	noGeoConf := strings.Replace(geoConf, fmt.Sprintf("geoip-directory %q;", geoDir), "", 1)
	if noGeoConf == geoConf {
		t.Fatal("failed to remove geoip-directory from named.conf fixture")
	}

	srv, geo, qlState, opts := startReloadTestServer(t, dir)
	defer geo.closeAll(zap.NewNop())
	opts.ECSEnable = true
	m := metrics.New()
	srv.Metrics = m
	m.SetGeoIPInfo(geoipBuildEpochs(geo.country, geo.asn))

	testIP := netip.MustParseAddr("203.0.113.50")
	gen1 := geo.country

	// --- disable: nil handles serve, series deleted, outgoing gen dropped
	// (not closed — a retained reference stays usable) ---
	if err := os.WriteFile(filepath.Join(dir, "named.conf"), []byte(noGeoConf), 0o644); err != nil {
		t.Fatalf("write named.conf: %v", err)
	}
	logs, err := observedReload(t, opts, srv, geo, qlState)
	if err != nil {
		t.Fatalf("reload disabling GeoIP: %v", err)
	}
	if geo.country != nil || geo.asn != nil {
		t.Error("GeoIP handles must be nil after the disabling reload")
	}
	if iso, ok := gen1.Lookup(testIP); !ok || iso != "JP" {
		t.Errorf("retained generation lookup after disabling reload = (%q, %v); the reload path must not close it", iso, ok)
	}
	if series := geoipGaugeSeries(t, m); len(series) != 0 {
		t.Errorf("geoip_db_info series = %v, want none after GeoIP is disabled", series)
	}
	requireReloadCompleteGeoIPEnabled(t, logs, false)
	if got := countECSWarnings(logs); got != 1 {
		t.Errorf("ECS-without-GeoIP warnings = %d, want 1", got)
	}
	// Queries still resolve through the any-rule view with nil handles.
	resp := reloadQuery(t, srv, "example.com.", dns.TypeA)
	requireARecord(t, resp, "203.0.113.10")

	// --- consecutive switch round: re-enable, then disable again ---
	if err := os.WriteFile(filepath.Join(dir, "named.conf"), []byte(geoConf), 0o644); err != nil {
		t.Fatalf("restore named.conf: %v", err)
	}
	logs, err = observedReload(t, opts, srv, geo, qlState)
	if err != nil {
		t.Fatalf("reload re-enabling GeoIP: %v", err)
	}
	if geo.country == nil {
		t.Fatal("GeoIP handles not installed by the re-enabling reload")
	}
	requireReloadCompleteGeoIPEnabled(t, logs, true)
	if got := countECSWarnings(logs); got != 0 {
		t.Errorf("ECS warnings on a GeoIP-enabled reload = %d, want 0", got)
	}
	// gen1 was dropped by the re-enabling reload, not closed; a retained
	// reference to it still answers lookups (reachability-driven).
	if iso, ok := gen1.Lookup(testIP); !ok || iso != "JP" {
		t.Errorf("retained generation lookup after the re-enabling reload = (%q, %v); the reload path must not close it", iso, ok)
	}

	if err := os.WriteFile(filepath.Join(dir, "named.conf"), []byte(noGeoConf), 0o644); err != nil {
		t.Fatalf("write named.conf: %v", err)
	}
	if _, err := observedReload(t, opts, srv, geo, qlState); err != nil {
		t.Fatalf("reload disabling GeoIP again: %v", err)
	}
	if geo.country != nil {
		t.Error("GeoIP handles must be nil after the second disabling reload")
	}
}

// TestReload_GeoRulesWithoutDirectory_FailsKeepOld verifies that a reloaded
// config declaring geo rules without geoip-directory fails with the explicit
// configuration error naming the view, keeps the previous state, and counts a
// reload failure.
func TestReload_GeoRulesWithoutDirectory_FailsKeepOld(t *testing.T) {
	dir := setupReloadTestDir(t)
	geoDir := filepath.Join(dir, "geoip")
	srv, geo, qlState, opts := startReloadTestServer(t, dir)
	defer geo.closeAll(zap.NewNop())
	m := metrics.New()
	srv.Metrics = m

	// Remove geoip-directory and switch the view to a geo rule.
	conf := readNamedConf(t, dir)
	noGeoDirConf := strings.Replace(conf, fmt.Sprintf("geoip-directory %q;", geoDir), "", 1)
	if noGeoDirConf == conf {
		t.Fatal("failed to remove geoip-directory from named.conf fixture")
	}
	if err := os.WriteFile(filepath.Join(dir, "named.conf"), []byte(noGeoDirConf), 0o644); err != nil {
		t.Fatalf("write named.conf: %v", err)
	}
	masterZones := filepath.Join(dir, "master.zones")
	mz, err := os.ReadFile(masterZones)
	if err != nil {
		t.Fatalf("read master.zones: %v", err)
	}
	patched := strings.Replace(string(mz), "any;", "geoip country TH;", 1)
	if patched == string(mz) {
		t.Fatal("failed to switch master.zones match-clients to a geo rule")
	}
	if err := os.WriteFile(masterZones, []byte(patched), 0o644); err != nil {
		t.Fatalf("write master.zones: %v", err)
	}

	prevState := srv.CurrentState()
	gen1 := geo.country
	rerr := reload(context.Background(), opts, srv, geo, qlState, zap.NewNop())
	requireGeoRuleConfigError(t, rerr, "view-other", masterZones)
	if srv.CurrentState() != prevState {
		t.Error("state swapped despite reload failure")
	}
	if geo.country != gen1 {
		t.Error("GeoIP handles changed despite reload failure")
	}
	if got := reloadCounterValue(t, m, "failure"); got != 1 {
		t.Errorf("failure counter = %v, want 1", got)
	}
}

func TestReloadReExpandsEnvironmentBackedAlias(t *testing.T) {
	dir := setupReloadTestDir(t)
	t.Setenv("ALIAS_MEMBER", "first.example.net")
	writeShadowConf(t, dir, `
aliases:
  example.com:
    members: ["${ALIAS_MEMBER}"]
`)
	srv, geo, qlState, opts := startReloadTestServer(t, dir)
	defer geo.closeAll(zap.NewNop())
	if err := reload(context.Background(), opts, srv, geo, qlState, zap.NewNop()); err != nil {
		t.Fatalf("first reload: %v", err)
	}
	if got := srv.CurrentState().Aliases["first.example.net."]; got != "example.com." {
		t.Fatalf("first alias = %q, want example.com.", got)
	}

	t.Setenv("ALIAS_MEMBER", "second.example.net")
	if err := reload(context.Background(), opts, srv, geo, qlState, zap.NewNop()); err != nil {
		t.Fatalf("second reload: %v", err)
	}
	state := srv.CurrentState()
	if got := state.Aliases["second.example.net."]; got != "example.com." {
		t.Errorf("second alias = %q, want example.com.", got)
	}
	if _, ok := state.Aliases["first.example.net."]; ok {
		t.Error("old environment-backed alias remained after reload")
	}
}

func TestReloadDoesNotReplaceStartupScopedEphemeralAPIConfig(t *testing.T) {
	dir := setupReloadTestDir(t)
	t.Setenv("API_TOKEN", "startup-token")
	apiAddr := freePortAddr(t)
	writeShadowConf(t, dir, fmt.Sprintf(`
aliases: {}
ephemeral_api:
  listen: %q
  allow: ["127.0.0.1"]
  token: "${API_TOKEN}"
`, apiAddr))
	srv, geo, qlState, opts := startReloadTestServer(t, dir)
	defer geo.closeAll(zap.NewNop())
	shadowCfg, err := shadowdnscfg.Load(opts.ConfigPath, zap.NewNop())
	if err != nil {
		t.Fatalf("load startup config: %v", err)
	}
	store := ephemeral.NewStore()
	srv.EphemeralStore = store
	apiSrv := api.NewServer(shadowCfg.EphemeralAPI, store, func() []string { return []string{"example.com."} }, zap.NewNop())
	apiCtx, apiCancel := context.WithCancel(context.Background())
	apiDone := make(chan struct{})
	go func() { defer close(apiDone); _ = apiSrv.Run(apiCtx) }()
	defer func() {
		apiCancel()
		select {
		case <-apiDone:
		case <-time.After(6 * time.Second):
		}
	}()
	baseURL := "http://" + apiAddr
	waitHTTPReady(t, baseURL)

	t.Setenv("API_TOKEN", "reloaded-token")
	if err := reload(context.Background(), opts, srv, geo, qlState, zap.NewNop()); err != nil {
		t.Fatalf("reload: %v", err)
	}
	request := func(token string) int {
		req, err := http.NewRequest(http.MethodPut, baseURL+"/v1/txt/_acme.example.com", strings.NewReader(`{"value":"test","ttl":300}`))
		if err != nil {
			t.Fatalf("NewRequest: %v", err)
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+token)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("Do: %v", err)
		}
		defer func() { _ = resp.Body.Close() }()
		return resp.StatusCode
	}
	if got := request("reloaded-token"); got != http.StatusUnauthorized {
		t.Errorf("new token status = %d, want %d", got, http.StatusUnauthorized)
	}
	if got := request("startup-token"); got == http.StatusUnauthorized {
		t.Errorf("startup token status = %d, want authenticated response", got)
	}
}

func TestReloadEnvironmentFailureKeepsStateAndEphemeralStore(t *testing.T) {
	dir := setupReloadTestDir(t)
	t.Setenv("ALIAS_MEMBER", "backup.example.net")
	writeShadowConf(t, dir, `
aliases:
  example.com:
    members: ["${ALIAS_MEMBER}"]
`)
	srv, _, store, geo, qlState, opts, cleanup := startEphemeralFixture(t, dir)
	defer cleanup()
	writeShadowConf(t, dir, `
aliases:
  example.com:
    members: ["${ALIAS_MEMBER}"]
ephemeral_api:
  listen: "127.0.0.1:18053"
  allow: ["127.0.0.1"]
`)
	m := metrics.New()
	srv.Metrics = m
	store.Put("_acme.example.com.", "synthetic-value", 300)
	previous := srv.CurrentState()

	if err := os.Unsetenv("ALIAS_MEMBER"); err != nil {
		t.Fatalf("Unsetenv: %v", err)
	}
	logger, logs := newObservedLogger()
	err := reload(context.Background(), opts, srv, geo, qlState, logger)
	if err == nil {
		t.Fatal("reload error = nil, want required-variable failure")
	}
	if srv.CurrentState() != previous {
		t.Error("state swapped after failed environment expansion")
	}
	if _, ok := store.Lookup("_acme.example.com."); !ok {
		t.Error("ephemeral store cleared after failed environment expansion")
	}
	if got := reloadCounterValue(t, m, "failure"); got != 1 {
		t.Errorf("reload failures = %v, want 1", got)
	}
	combined := observedDiagnostics(err, logs)
	if !strings.Contains(combined, "ALIAS_MEMBER") {
		t.Errorf("diagnostics = %q, want safe variable name", combined)
	}
	if strings.Contains(combined, "backup.example.net") || strings.Contains(combined, "synthetic-value") {
		t.Errorf("diagnostics disclose environment or ephemeral value: %q", combined)
	}
}

// ---------------------------------------------------------------------------
// 9.4 RRL limiter rebuild
// ---------------------------------------------------------------------------

func TestReloadRateLimiter(t *testing.T) {
	dir := setupReloadTestDir(t)
	srv, geo, qlState, opts := startReloadTestServer(t, dir)
	defer geo.closeAll(zap.NewNop())
	m := metrics.New()
	srv.Metrics = m
	orig := readNamedConf(t, dir)

	if srv.RateLimiter.Load() != nil {
		t.Fatal("fixture should start with no rate limiter")
	}

	// --- adding a rate-limit block installs a limiter wired to srv.Metrics ---
	patchNamedConfOptions(t, dir, orig,
		"rate-limit { responses-per-second 1; window 1; slip 0; ipv4-prefix-length 24; ipv6-prefix-length 56; };")
	if err := reload(context.Background(), opts, srv, geo, qlState, zap.NewNop()); err != nil {
		t.Fatalf("reload with rate-limit block: %v", err)
	}
	limiter1 := srv.RateLimiter.Load()
	if limiter1 == nil {
		t.Fatal("limiter not installed after reload")
	}
	// A fresh (empty) credit table allows the first response and drops the
	// second; the drop is recorded through the recorder, proving the rebuilt
	// limiter shares srv.Metrics.
	ip := netip.MustParseAddr("198.51.100.7")
	if got := limiter1.Decide(ip, ratelimit.CategoryResponses, "www.example.com."); got != ratelimit.Allow {
		t.Errorf("first decision = %v, want Allow (credit table must start empty)", got)
	}
	if got := limiter1.Decide(ip, ratelimit.CategoryResponses, "www.example.com."); got == ratelimit.Allow {
		t.Error("second decision = Allow, want over-limit (rps=1)")
	}
	if mf, ok := metricFamilies(t, m)["shadowdns_dns_rate_limit_total"]; !ok || len(mf.GetMetric()) == 0 {
		t.Error("rate-limit decision was not recorded on srv.Metrics; recorder must be preserved across rebuild")
	}

	// --- invalid rate-limit config fails the reload, old limiter unchanged ---
	patchNamedConfOptions(t, dir, orig,
		"rate-limit { responses-per-second 1; exempt-clients { not-an-ip; }; };")
	failuresBefore := reloadCounterValue(t, m, "failure")
	if err := reload(context.Background(), opts, srv, geo, qlState, zap.NewNop()); err == nil {
		t.Fatal("expected reload error for invalid exempt-clients entry")
	}
	if srv.RateLimiter.Load() != limiter1 {
		t.Error("limiter changed despite reload failure")
	}
	if got := reloadCounterValue(t, m, "failure"); got != failuresBefore+1 {
		t.Errorf("failure counter = %v, want %v", got, failuresBefore+1)
	}

	// --- removing the rate-limit block disables rate limiting ---
	if err := os.WriteFile(filepath.Join(dir, "named.conf"), []byte(orig), 0o644); err != nil {
		t.Fatalf("restore named.conf: %v", err)
	}
	if err := reload(context.Background(), opts, srv, geo, qlState, zap.NewNop()); err != nil {
		t.Fatalf("reload without rate-limit block: %v", err)
	}
	if srv.RateLimiter.Load() != nil {
		t.Error("limiter should be nil after the rate-limit block is removed")
	}
}

// ---------------------------------------------------------------------------
// 9.5 / 6.x query-log re-apply state transitions
// ---------------------------------------------------------------------------

func TestReloadQueryLog(t *testing.T) {
	t.Run("Unchanged", func(t *testing.T) {
		qlPath := filepath.Join(t.TempDir(), "queries.log")
		dir := setupReloadTestDir(t)
		addLoggingBlock(t, dir, qlPath)
		srv, geo, qlState, opts := startReloadTestServer(t, dir)
		defer geo.closeAll(zap.NewNop())
		attachQueryLog(t, srv, qlState)

		stBefore := qlState.Load()
		lgBefore := srv.QueryLog.Load()
		inodeBefore := inode(t, qlPath)

		if err := reload(context.Background(), opts, srv, geo, qlState, zap.NewNop()); err != nil {
			t.Fatalf("reload: %v", err)
		}
		if qlState.Load() != stBefore {
			t.Error("qlState replaced although the config is unchanged")
		}
		if srv.QueryLog.Load() != lgBefore {
			t.Error("query-log logger replaced although the config is unchanged")
		}
		if got := inode(t, qlPath); got != inodeBefore {
			t.Errorf("sink inode changed (%d → %d); unchanged config must perform no file operations", inodeBefore, got)
		}
	})

	t.Run("PathChanged", func(t *testing.T) {
		qlPathA := filepath.Join(t.TempDir(), "a.log")
		qlPathB := filepath.Join(t.TempDir(), "b.log")
		dir := setupReloadTestDir(t)
		addLoggingBlock(t, dir, qlPathA)
		srv, geo, qlState, opts := startReloadTestServer(t, dir)
		defer geo.closeAll(zap.NewNop())
		attachQueryLog(t, srv, qlState)
		oldSink := qlState.Load().sink
		lgBefore := srv.QueryLog.Load()

		conf := readNamedConf(t, dir)
		if err := os.WriteFile(filepath.Join(dir, "named.conf"),
			[]byte(strings.ReplaceAll(conf, qlPathA, qlPathB)), 0o644); err != nil {
			t.Fatalf("patch named.conf: %v", err)
		}

		if err := reload(context.Background(), opts, srv, geo, qlState, zap.NewNop()); err != nil {
			t.Fatalf("reload: %v", err)
		}
		if srv.QueryLog.Load() == lgBefore {
			t.Error("logger not replaced after path change")
		}
		if got := qlState.Load().cfg.FilePath; got != qlPathB {
			t.Errorf("qlState path = %q, want %q", got, qlPathB)
		}
		if _, err := os.Stat(qlPathB); err != nil {
			t.Errorf("new sink file not created: %v", err)
		}
		if _, err := oldSink.Write([]byte("x")); !errors.Is(err, os.ErrClosed) {
			t.Errorf("old sink Write err = %v, want os.ErrClosed (old sink must be closed)", err)
		}
	})

	t.Run("Removed", func(t *testing.T) {
		qlPath := filepath.Join(t.TempDir(), "queries.log")
		dir := setupReloadTestDir(t)
		origConf := readNamedConf(t, dir) // before the logging block
		addLoggingBlock(t, dir, qlPath)
		srv, geo, qlState, opts := startReloadTestServer(t, dir)
		defer geo.closeAll(zap.NewNop())
		attachQueryLog(t, srv, qlState)
		oldSink := qlState.Load().sink

		if err := os.WriteFile(filepath.Join(dir, "named.conf"), []byte(origConf), 0o644); err != nil {
			t.Fatalf("restore named.conf: %v", err)
		}
		if err := reload(context.Background(), opts, srv, geo, qlState, zap.NewNop()); err != nil {
			t.Fatalf("reload: %v", err)
		}
		if srv.QueryLog.Load() != nil {
			t.Error("logger should be nil after the logging block is removed")
		}
		st := qlState.Load()
		if st.cfg != nil || st.sink != nil {
			t.Errorf("qlState = %+v, want nil cfg and nil sink", st)
		}
		if _, err := oldSink.Write([]byte("x")); !errors.Is(err, os.ErrClosed) {
			t.Errorf("old sink Write err = %v, want os.ErrClosed", err)
		}
	})

	t.Run("Added", func(t *testing.T) {
		qlPath := filepath.Join(t.TempDir(), "queries.log")
		dir := setupReloadTestDir(t)
		srv, geo, qlState, opts := startReloadTestServer(t, dir)
		defer geo.closeAll(zap.NewNop())
		defer func() {
			if st := qlState.Load(); st.sink != nil {
				_ = st.sink.Close()
			}
		}()

		addLoggingBlock(t, dir, qlPath)
		if err := reload(context.Background(), opts, srv, geo, qlState, zap.NewNop()); err != nil {
			t.Fatalf("reload: %v", err)
		}
		if srv.QueryLog.Load() == nil {
			t.Error("logger not installed after the logging block was introduced")
		}
		st := qlState.Load()
		if st.cfg == nil || st.sink == nil {
			t.Fatalf("qlState = %+v, want non-nil cfg and sink", st)
		}
		if _, err := os.Stat(qlPath); err != nil {
			t.Errorf("query log file not created: %v", err)
		}
	})

	t.Run("FailedOpen", func(t *testing.T) {
		qlPath := filepath.Join(t.TempDir(), "queries.log")
		badPath := filepath.Join(t.TempDir(), "missing-subdir", "queries.log")
		dir := setupReloadTestDir(t)
		addLoggingBlock(t, dir, qlPath)
		srv, geo, qlState, opts := startReloadTestServer(t, dir)
		defer geo.closeAll(zap.NewNop())
		attachQueryLog(t, srv, qlState)
		stBefore := qlState.Load()
		lgBefore := srv.QueryLog.Load()
		m := metrics.New()
		srv.Metrics = m

		conf := readNamedConf(t, dir)
		if err := os.WriteFile(filepath.Join(dir, "named.conf"),
			[]byte(strings.ReplaceAll(conf, qlPath, badPath)), 0o644); err != nil {
			t.Fatalf("patch named.conf: %v", err)
		}

		err := reload(context.Background(), opts, srv, geo, qlState, zap.NewNop())
		if err == nil {
			t.Fatal("expected reload error for unopenable query-log path")
		}
		if srv.QueryLog.Load() != lgBefore {
			t.Error("logger replaced despite sink open failure")
		}
		if qlState.Load() != stBefore {
			t.Error("qlState replaced despite sink open failure")
		}
		if got := reloadCounterValue(t, m, "failure"); got != 1 {
			t.Errorf("failure counter = %v, want 1", got)
		}
		if _, serr := stBefore.sink.Write([]byte("still writable\n")); serr != nil {
			t.Errorf("previous sink must remain usable, Write err = %v", serr)
		}
	})

	t.Run("RotationWarning", func(t *testing.T) {
		qlPath := filepath.Join(t.TempDir(), "queries.log")
		dir := setupReloadTestDir(t)
		origConf := readNamedConf(t, dir)
		addLoggingBlock(t, dir, qlPath)
		srv, geo, qlState, opts := startReloadTestServer(t, dir)
		defer geo.closeAll(zap.NewNop())
		attachQueryLog(t, srv, qlState)
		oldSink := qlState.Load().sink

		// Rotation-only change: same path and print options, versions/size added.
		if err := os.WriteFile(filepath.Join(dir, "named.conf"), []byte(origConf), 0o644); err != nil {
			t.Fatalf("restore named.conf: %v", err)
		}
		addLoggingBlock(t, dir, qlPath, "versions 3 size 5m")

		buf := &threadSafeBuffer{}
		logger := newBufferLogger(zapcore.AddSync(buf))
		if err := reload(context.Background(), opts, srv, geo, qlState, logger); err != nil {
			t.Fatalf("reload: %v", err)
		}
		if !strings.Contains(buf.String(), "rotation parameters") {
			t.Error("rotation-ignored warning was not re-emitted on the rotation-only change path")
		}
		if qlState.Load().sink == oldSink {
			t.Error("rotation-only change must fall on the replace path (new sink)")
		}
		if !qlState.Load().cfg.RotationIgnored {
			t.Error("qlState.cfg.RotationIgnored not updated")
		}

		// Unchanged follow-up reload must not re-warn.
		buf2 := &threadSafeBuffer{}
		logger2 := newBufferLogger(zapcore.AddSync(buf2))
		if err := reload(context.Background(), opts, srv, geo, qlState, logger2); err != nil {
			t.Fatalf("second reload: %v", err)
		}
		if strings.Contains(buf2.String(), "rotation parameters") {
			t.Error("rotation-ignored warning re-emitted although the config is unchanged")
		}
	})
}

// ---------------------------------------------------------------------------
// 9.6 reload metrics integration
// ---------------------------------------------------------------------------

func TestReloadMetrics_Integration(t *testing.T) {
	dir := setupReloadTestDir(t)
	srv, geo, qlState, opts := startReloadTestServer(t, dir)
	defer geo.closeAll(zap.NewNop())
	m := metrics.New()
	srv.Metrics = m

	// --- success path: success counter +1, gauge set to ~now ---
	before := time.Now()
	if err := reload(context.Background(), opts, srv, geo, qlState, zap.NewNop()); err != nil {
		t.Fatalf("reload: %v", err)
	}
	if got := reloadCounterValue(t, m, "success"); got != 1 {
		t.Errorf("success counter = %v, want 1", got)
	}
	if got := reloadCounterValue(t, m, "failure"); got != 0 {
		t.Errorf("failure counter = %v, want 0", got)
	}
	gauge := lastReloadGauge(t, m)
	if diff := gauge - float64(before.Unix()); diff < 0 || diff > 2 {
		t.Errorf("gauge = %v, want within 2s after %v", gauge, before.Unix())
	}

	// --- failure path: failure counter +1, success counter and gauge frozen ---
	zoneFile := filepath.Join(dir, "example.com.zone")
	if err := os.WriteFile(zoneFile, []byte("NOT A ZONE"), 0o644); err != nil {
		t.Fatalf("break zone: %v", err)
	}
	if err := reload(context.Background(), opts, srv, geo, qlState, zap.NewNop()); err == nil {
		t.Fatal("expected reload failure for broken zone")
	}
	if got := reloadCounterValue(t, m, "failure"); got != 1 {
		t.Errorf("failure counter = %v, want 1", got)
	}
	if got := reloadCounterValue(t, m, "success"); got != 1 {
		t.Errorf("success counter = %v, want 1 (unchanged)", got)
	}
	if got := lastReloadGauge(t, m); got != gauge {
		t.Errorf("gauge = %v after failed reload, want unchanged %v", got, gauge)
	}
}

// TestReloadMetrics_StartupGaugeInitialised covers the startup-initialisation
// clause: before any SIGHUP, the last-reload-success gauge equals the startup
// time, not 0.
func TestReloadMetrics_StartupGaugeInitialised(t *testing.T) {
	dir := setupReloadTestDir(t)
	metricsAddr := freePortAddr(t)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	readyCh := make(chan struct{})
	opts := runOptions{
		NamedConfPath: filepath.Join(dir, "named.conf"),
		ConfigPath:    filepath.Join(dir, "shadowdns.yaml"),
		ListenAddr:    "127.0.0.1:0",
		MetricsAddr:   metricsAddr,
		Logger:        zap.NewNop(),
		ReadyCh:       readyCh,
	}
	start := time.Now()

	done := make(chan error, 1)
	go func() { done <- run(ctx, opts) }()
	waitReady(t, readyCh)

	// Scrape /metrics once the HTTP listener accepts connections.
	waitHTTPReady(t, "http://"+metricsAddr)
	resp, err := http.Get("http://" + metricsAddr + "/metrics")
	if err != nil {
		t.Fatalf("GET /metrics: %v", err)
	}
	b, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	body := string(b)

	var gauge float64
	found := false
	for _, line := range strings.Split(body, "\n") {
		if strings.HasPrefix(line, "shadowdns_config_last_reload_success_timestamp_seconds ") {
			if _, err := fmt.Sscanf(line, "shadowdns_config_last_reload_success_timestamp_seconds %g", &gauge); err == nil {
				found = true
			}
			break
		}
	}
	if !found {
		t.Fatalf("gauge not found in /metrics output:\n%s", body)
	}
	if gauge == 0 {
		t.Error("gauge = 0 before first SIGHUP; it must be initialised to the startup time")
	}
	if diff := gauge - float64(start.Unix()); diff < -2 || diff > 5 {
		t.Errorf("gauge = %v, want within a few seconds of startup %v", gauge, start.Unix())
	}

	cancel()
	select {
	case <-done: //nolint:errcheck // only waits for the exit
	case <-time.After(2 * time.Second):
		t.Fatal("run did not exit within 2s after cancel")
	}
}

// ---------------------------------------------------------------------------
// 9.7 SIGUSR1 after reload
// ---------------------------------------------------------------------------

func TestSigusr1AfterReload(t *testing.T) {
	t.Run("path change redirects reopen to the new sink", func(t *testing.T) {
		mainLog := filepath.Join(t.TempDir(), "main.log")
		qlPathA := filepath.Join(t.TempDir(), "a.log")
		qlPathB := filepath.Join(t.TempDir(), "b.log")
		dir := setupReloadTestDir(t)
		addLoggingBlock(t, dir, qlPathA)

		cancel, done := startServerWithQueryLog(t, dir, mainLog, qlPathA)
		defer cancel()

		// Reload onto path B.
		conf := readNamedConf(t, dir)
		if err := os.WriteFile(filepath.Join(dir, "named.conf"),
			[]byte(strings.ReplaceAll(conf, qlPathA, qlPathB)), 0o644); err != nil {
			t.Fatalf("patch named.conf: %v", err)
		}
		if err := syscall.Kill(syscall.Getpid(), syscall.SIGHUP); err != nil {
			t.Fatalf("send SIGHUP: %v", err)
		}
		// waitForFile alone is not a reload barrier: the path-B sink file is
		// created by a pre-swap fallible step, while qlState — which the
		// SIGUSR1 handler reads — is updated only after the state swap (and
		// the swap's forced GC can stretch that window on slow machines). A
		// SIGUSR1 sent in the window reopens the retired path-A sink and
		// flakes this test. "reload complete" is logged after every post-swap
		// install step, so wait for it before touching the sinks.
		waitForFile(t, qlPathB)
		waitForFileContains(t, mainLog, "reload complete")

		// The retired path-A sink is closed; remove its file so any
		// erroneous reopen of the old sink would be visible as a recreation.
		if err := os.Remove(qlPathA); err != nil {
			t.Fatalf("remove old query log: %v", err)
		}
		// Rotate B and ask for reopen.
		if err := os.Rename(qlPathB, qlPathB+".1"); err != nil {
			t.Fatalf("rename: %v", err)
		}
		if err := syscall.Kill(syscall.Getpid(), syscall.SIGUSR1); err != nil {
			t.Fatalf("send SIGUSR1: %v", err)
		}
		waitForFile(t, qlPathB)
		if _, err := os.Stat(qlPathA); err == nil {
			t.Error("old query log path was recreated by SIGUSR1; the retired sink must not be touched")
		}

		cancel()
		select {
		case <-done: //nolint:errcheck // only waits for the exit
		case <-time.After(2 * time.Second):
			t.Fatal("run did not exit within 2s after cancel")
		}
	})

	t.Run("query log introduced by reload is reopenable", func(t *testing.T) {
		qlPath := filepath.Join(t.TempDir(), "queries.log")
		dir := setupReloadTestDir(t) // no logging block at startup

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		readyCh := make(chan struct{})
		// Observer logger so the test can wait on the "reload complete"
		// entry — the reload barrier below needs it.
		logger, logs := newObservedLogger()
		opts := runOptions{
			NamedConfPath: filepath.Join(dir, "named.conf"),
			ConfigPath:    filepath.Join(dir, "shadowdns.yaml"),
			ListenAddr:    freePortAddr(t),
			Logger:        logger,
			// No LogReopener and no query log at startup: registration must
			// not depend on a startup sink.
			ReadyCh: readyCh,
		}
		done := make(chan error, 1)
		go func() { done <- run(ctx, opts) }()
		waitReady(t, readyCh)

		// Introduce the query log via reload.
		addLoggingBlock(t, dir, qlPath)
		if err := syscall.Kill(syscall.Getpid(), syscall.SIGHUP); err != nil {
			t.Fatalf("send SIGHUP: %v", err)
		}
		// waitForFile alone is not a reload barrier (the sink file is created
		// pre-swap; qlState is installed post-swap): a SIGUSR1 sent in the
		// window still sees no sink and reopens nothing. Wait for the
		// completion log entry, emitted after every post-swap install step.
		waitForFile(t, qlPath)
		waitForReloadComplete(t, logs)

		// Rotate it and confirm SIGUSR1 reopens the reload-created sink.
		if err := os.Rename(qlPath, qlPath+".1"); err != nil {
			t.Fatalf("rename: %v", err)
		}
		if err := syscall.Kill(syscall.Getpid(), syscall.SIGUSR1); err != nil {
			t.Fatalf("send SIGUSR1: %v", err)
		}
		waitForFile(t, qlPath)

		cancel()
		select {
		case <-done: //nolint:errcheck // only waits for the exit
		case <-time.After(2 * time.Second):
			t.Fatal("run did not exit within 2s after cancel")
		}
	})
}

// waitForFile polls until path exists or fails the test after 2s. Note that
// for a SIGHUP-created query-log file this only proves the pre-swap open step
// ran — it is NOT a reload-completion barrier; pair it with
// waitForFileContains/waitForReloadComplete on "reload complete" when the
// test's next step needs the post-swap installs (QueryLog/qlState) applied.
func waitForFile(t *testing.T, path string) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(path); err == nil {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("file %s did not appear within 2s", path)
}

// waitForFileContains polls until the file at path contains substr or fails
// the test after 5s.
func waitForFileContains(t *testing.T, path, substr string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if b, err := os.ReadFile(path); err == nil && strings.Contains(string(b), substr) {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("log %s did not contain %q within 5s", path, substr)
}

// waitForReloadComplete polls the observed logs until a "reload complete"
// entry appears or fails the test after 5s.
func waitForReloadComplete(t *testing.T, logs *observer.ObservedLogs) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if logs.FilterMessage("reload complete").Len() > 0 {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("no \"reload complete\" log entry within 5s")
}

// ---------------------------------------------------------------------------
// 9.8 reload with metrics disabled
// ---------------------------------------------------------------------------

func TestReloadNoMetrics(t *testing.T) {
	dir := setupReloadTestDir(t)
	srv, geo, qlState, opts := startReloadTestServer(t, dir)
	defer geo.closeAll(zap.NewNop())
	if srv.Metrics != nil {
		t.Fatal("fixture must run with metrics disabled")
	}

	// Success path: swaps state, no panic on the nil-receiver metrics calls.
	prevState := srv.CurrentState()
	if err := reload(context.Background(), opts, srv, geo, qlState, zap.NewNop()); err != nil {
		t.Fatalf("reload with metrics disabled: %v", err)
	}
	if srv.CurrentState() == prevState {
		t.Error("state not swapped by successful reload")
	}

	// Failure path: preserves state, still no panic.
	zoneFile := filepath.Join(dir, "example.com.zone")
	if err := os.WriteFile(zoneFile, []byte("NOT A ZONE"), 0o644); err != nil {
		t.Fatalf("break zone: %v", err)
	}
	prevState = srv.CurrentState()
	if err := reload(context.Background(), opts, srv, geo, qlState, zap.NewNop()); err == nil {
		t.Fatal("expected reload failure for broken zone")
	}
	if srv.CurrentState() != prevState {
		t.Error("state swapped despite reload failure")
	}
}

// ---------------------------------------------------------------------------
// 8.2 shutdown-order contract
// ---------------------------------------------------------------------------

func TestShutdownDuringReload(t *testing.T) {
	t.Run("parent ctx cancelled while reload runs", func(t *testing.T) {
		dir := setupReloadTestDir(t)
		srv, geo, qlState, opts := startReloadTestServer(t, dir)

		ctx, cancel := context.WithCancel(context.Background())
		shutdown := runSignalHandlers(ctx, opts, srv, geo, qlState, zap.NewNop())

		// Race a reload against the shutdown sequence.
		if err := syscall.Kill(syscall.Getpid(), syscall.SIGHUP); err != nil {
			t.Fatalf("send SIGHUP: %v", err)
		}
		cancel()

		finished := make(chan struct{})
		go func() { shutdown(); close(finished) }()
		select {
		case <-finished:
		case <-time.After(5 * time.Second):
			t.Fatal("shutdown did not complete within 5s")
		}

		// After the join, closing the resources must be race-free and safe.
		geo.closeAll(zap.NewNop())
		if st := qlState.Load(); st.sink != nil {
			_ = st.sink.Close()
		}
		// closeAll clears its fields; a second call must be a no-op.
		geo.closeAll(zap.NewNop())
	})

	t.Run("listener error path: parent ctx alive, shutdown must not deadlock", func(t *testing.T) {
		dir := setupReloadTestDir(t)
		srv, geo, qlState, opts := startReloadTestServer(t, dir)

		// Parent ctx stays alive — mimicking srv.Serve returning because a
		// listener died. Only the shutdown sequence cancels the child context.
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		shutdown := runSignalHandlers(ctx, opts, srv, geo, qlState, zap.NewNop())

		if err := syscall.Kill(syscall.Getpid(), syscall.SIGHUP); err != nil {
			t.Fatalf("send SIGHUP: %v", err)
		}

		finished := make(chan struct{})
		go func() { shutdown(); close(finished) }()
		select {
		case <-finished:
		case <-time.After(5 * time.Second):
			t.Fatal("shutdown deadlocked on the listener-error path (child context not cancelled?)")
		}

		geo.closeAll(zap.NewNop())
		if st := qlState.Load(); st.sink != nil {
			_ = st.sink.Close()
		}
	})
}
