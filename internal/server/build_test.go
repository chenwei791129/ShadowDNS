package server

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"codeberg.org/miekg/dns"

	"github.com/chenwei791129/ShadowDNS/internal/config"
)

// ---------------------------------------------------------------------------
// Test helpers
// ---------------------------------------------------------------------------

// writeBuildTestZoneFile writes a minimal valid RFC 1035 zone file to dir and
// returns its path.
func writeBuildTestZoneFile(t *testing.T, dir, filename, origin, serial string) string {
	t.Helper()
	content := "$ORIGIN " + origin + "\n" +
		origin + " 300 IN SOA ns1." + origin + " admin." + origin +
		" " + serial + " 3600 900 604800 300\n" +
		origin + " 300 IN NS ns1." + origin + "\n"
	path := filepath.Join(dir, filename)
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("writeBuildTestZoneFile %q: %v", path, err)
	}
	return path
}

// singleViewConfig returns a minimal *config.Config with one "default" view
// containing the supplied zones.
func singleViewConfig(zones []config.Zone) *config.Config {
	return &config.Config{
		Views: []config.View{
			{
				Name:         "default",
				MatchClients: []config.Element{{Kind: config.ElemAny}},
				Zones:        zones,
			},
		},
	}
}

// writeSOALessZoneFile writes a zone file that contains records but no apex SOA
// to dir and returns its path. Such a file parses successfully, leaving
// z.SOA == nil, which a root zone must not be allowed to serve.
func writeSOALessZoneFile(t *testing.T, dir, filename, origin string) string {
	t.Helper()
	content := "$ORIGIN " + origin + "\n" +
		origin + " 300 IN NS ns1." + origin + "\n" +
		"www." + origin + " 300 IN A 192.0.2.1\n"
	path := filepath.Join(dir, filename)
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("writeSOALessZoneFile %q: %v", path, err)
	}
	return path
}

// ---------------------------------------------------------------------------
// SOA-less root zone rejected at load (fix-axfr-soa-less-zone-crash)
// ---------------------------------------------------------------------------

// TestBuildState_SOALessRootZoneRejected verifies that a zone classified as a
// root zone whose file has records but no apex SOA is rejected at load:
// BuildState returns a non-nil error whose message names the offending zone
// origin, so the invalid zone never becomes servable.
func TestBuildState_SOALessRootZoneRejected(t *testing.T) {
	dir := t.TempDir()

	zoneFile := writeSOALessZoneFile(t, dir, "example.com.zone", "example.com.")
	cfg := singleViewConfig([]config.Zone{
		{Name: "example.com", Type: "master", File: zoneFile},
	})

	_, _, err := BuildState(cfg, config.AliasMap{}, nil, nil, nil, nil, VerifyModeHash, nil, nil, nil)
	if err == nil {
		t.Fatal("expected BuildState to reject a SOA-less root zone; got nil error")
	}
	if !strings.Contains(err.Error(), "example.com.") {
		t.Errorf("error must name the offending zone origin %q; got %q", "example.com.", err.Error())
	}
}

// TestBuildState_SOALessRootZoneReloadRetainsPriorState verifies the fail-soft
// reload model: when a SIGHUP reload introduces a SOA-less root zone, BuildState
// returns an error and the previous state's zone pointers are left intact, so
// the caller keeps serving the prior good state.
func TestBuildState_SOALessRootZoneReloadRetainsPriorState(t *testing.T) {
	dir := t.TempDir()

	zoneFile := writeBuildTestZoneFile(t, dir, "example.com.zone", "example.com.", "1")
	cfg := singleViewConfig([]config.Zone{
		{Name: "example.com", Type: "master", File: zoneFile},
	})

	prevState, _, err := BuildState(cfg, config.AliasMap{}, nil, nil, nil, nil, VerifyModeHash, nil, nil, nil)
	if err != nil {
		t.Fatalf("initial BuildState: %v", err)
	}
	prevZone := prevState.RootZones["default"]["example.com."]
	if prevZone == nil {
		t.Fatal("example.com. missing from initial state; test setup error")
	}

	// Rewrite the zone file to drop the SOA — reload must now fail.
	if err := os.WriteFile(zoneFile, []byte(
		"$ORIGIN example.com.\n"+
			"example.com. 300 IN NS ns1.example.com.\n"+
			"www.example.com. 300 IN A 192.0.2.1\n",
	), 0o644); err != nil {
		t.Fatalf("rewrite zone file: %v", err)
	}

	_, _, err = BuildState(cfg, config.AliasMap{}, nil, nil, nil, &prevState, VerifyModeHash, nil, nil, nil)
	if err == nil {
		t.Fatal("expected reload BuildState to fail on a SOA-less root zone; got nil error")
	}

	// Previous state must be intact: its zone pointer is unchanged.
	if prevState.RootZones["default"]["example.com."] != prevZone {
		t.Error("prior state zone pointer was mutated by a failed reload (fail-soft violated)")
	}
}

// ---------------------------------------------------------------------------
// Task 4.1 — Diff-based zone pointer reuse preserves immutability
// ---------------------------------------------------------------------------

// TestBuildState_PointerReuseOnUnchangedZone verifies the core diff-based reload
// invariant: when a zone file is identical between two BuildState calls, the
// returned *zone.Zone pointer in the new state is identical (pointer-equal) to
// the one in the previous state, and the Records map is not mutated.
//
// This test is the RED phase for task 4.1 and fails until BuildState accepts
// prev *ServerState and mode VerifyMode parameters.
func TestBuildState_PointerReuseOnUnchangedZone(t *testing.T) {
	dir := t.TempDir()

	zoneFile := writeBuildTestZoneFile(t, dir, "example.com.zone", "example.com.", "1")

	cfg := singleViewConfig([]config.Zone{
		{Name: "example.com", Type: "master", File: zoneFile},
	})
	aliases := config.AliasMap{}

	// First build: prev == nil → full parse, fingerprints recorded.
	state1, _, err := BuildState(cfg, aliases, nil, nil, nil, nil, VerifyModeHash, nil, nil, nil)
	if err != nil {
		t.Fatalf("first BuildState: %v", err)
	}

	zone1 := state1.RootZones["default"]["example.com."]
	if zone1 == nil {
		t.Fatal("example.com. not found in state1.RootZones[\"default\"]")
	}
	recordsBefore := len(zone1.Records)

	// Second build: prev = &state1, zone file unchanged → pointer must be reused.
	state2, _, err := BuildState(cfg, aliases, nil, nil, nil, &state1, VerifyModeHash, nil, nil, nil)
	if err != nil {
		t.Fatalf("second BuildState: %v", err)
	}

	zone2 := state2.RootZones["default"]["example.com."]
	if zone2 == nil {
		t.Fatal("example.com. not found in state2.RootZones[\"default\"]")
	}

	// Pointer equality: unchanged zone must be the exact same *zone.Zone object.
	if zone1 != zone2 {
		t.Error("expected *zone.Zone to be pointer-equal for unchanged zone file; got distinct pointers (zone was re-parsed)")
	}

	// Immutability: the reused zone's Records map must not have grown or shrunk.
	if len(zone2.Records) != recordsBefore {
		t.Errorf("Records map was mutated: had %d keys before, %d after second BuildState", recordsBefore, len(zone2.Records))
	}
}

// ---------------------------------------------------------------------------
// Task 4.2 — First-reload / startup fallback
// ---------------------------------------------------------------------------

// TestBuildState_StartupFallback verifies that when prev == nil, every zone is
// parsed from disk and the returned ServerState carries a non-nil fingerprint
// for every zone so subsequent reloads can compare against them.
//
// This test is the RED phase for task 4.2 and fails until ServerState gains
// a Fingerprints field and BuildState records fingerprints on the first build.
func TestBuildState_StartupFallback(t *testing.T) {
	dir := t.TempDir()

	file1 := writeBuildTestZoneFile(t, dir, "alpha.com.zone", "alpha.com.", "1")
	file2 := writeBuildTestZoneFile(t, dir, "beta.com.zone", "beta.com.", "1")

	cfg := singleViewConfig([]config.Zone{
		{Name: "alpha.com", Type: "master", File: file1},
		{Name: "beta.com", Type: "master", File: file2},
	})

	state, _, err := BuildState(cfg, config.AliasMap{}, nil, nil, nil, nil, VerifyModeHash, nil, nil, nil)
	if err != nil {
		t.Fatalf("BuildState: %v", err)
	}

	// Both zones must be parsed and present.
	if state.RootZones["default"]["alpha.com."] == nil {
		t.Error("alpha.com. not found in state.RootZones after startup build")
	}
	if state.RootZones["default"]["beta.com."] == nil {
		t.Error("beta.com. not found in state.RootZones after startup build")
	}

	// The returned state must carry a fingerprint for each zone so the next
	// SIGHUP reload can detect changes.
	if state.Fingerprints == nil {
		t.Fatal("state.Fingerprints is nil; startup build must record fingerprints for all zones")
	}
	if state.Fingerprints["default"] == nil {
		t.Fatal("state.Fingerprints[\"default\"] is nil")
	}
	if _, ok := state.Fingerprints["default"]["alpha.com."]; !ok {
		t.Error("no fingerprint recorded for alpha.com. in startup state")
	}
	if _, ok := state.Fingerprints["default"]["beta.com."]; !ok {
		t.Error("no fingerprint recorded for beta.com. in startup state")
	}
}

// ---------------------------------------------------------------------------
// CNAME chain collapsing — collapse lookup wiring
// ---------------------------------------------------------------------------

// TestBuildState_CollapseFlagsStored verifies that BuildState writes the
// root-keyed collapse lookup into the returned state, so handlers can consult
// it via match.RootZone and SIGHUP reloads swap it atomically with the rest
// of the state snapshot.
func TestBuildState_CollapseFlagsStored(t *testing.T) {
	dir := t.TempDir()
	zoneFile := writeBuildTestZoneFile(t, dir, "example.com.zone", "example.com.", "1")
	cfg := singleViewConfig([]config.Zone{
		{Name: "example.com", Type: "master", File: zoneFile},
	})
	collapse := config.CollapseFlags{"example.com.": true}

	state, _, err := BuildState(cfg, config.AliasMap{}, nil, collapse, nil, nil, VerifyModeHash, nil, nil, nil)
	if err != nil {
		t.Fatalf("BuildState: %v", err)
	}
	if !state.CollapseFlags["example.com."] {
		t.Errorf("state.CollapseFlags[example.com.] = false, want true")
	}
}

// ---------------------------------------------------------------------------
// Task 4.3 — Rollback semantics on partial failure
// ---------------------------------------------------------------------------

// TestBuildState_RollbackOnPartialFailure verifies that when one zone fails to
// parse during a reload build, BuildState returns a non-nil error and the
// caller's previous state remains completely intact — no zone pointers are
// changed, no maps are mutated.
//
// This test is the RED phase for task 4.3. It will also validate task 4.4's
// implementation once BuildState accepts prev *ServerState.
func TestBuildState_RollbackOnPartialFailure(t *testing.T) {
	dir := t.TempDir()

	goodFile := writeBuildTestZoneFile(t, dir, "good.com.zone", "good.com.", "1")
	badFile := filepath.Join(dir, "bad.com.zone")
	if err := os.WriteFile(badFile, []byte(
		"$ORIGIN bad.com.\n"+
			"bad.com. 300 IN SOA ns1.bad.com. admin.bad.com. 1 3600 900 604800 300\n"+
			"bad.com. 300 IN NS ns1.bad.com.\n",
	), 0o644); err != nil {
		t.Fatalf("WriteFile bad.com zone: %v", err)
	}

	cfg := singleViewConfig([]config.Zone{
		{Name: "good.com", Type: "master", File: goodFile},
		{Name: "bad.com", Type: "master", File: badFile},
	})

	// First build succeeds: establishes a known good prev state.
	prevState, _, err := BuildState(cfg, config.AliasMap{}, nil, nil, nil, nil, VerifyModeHash, nil, nil, nil)
	if err != nil {
		t.Fatalf("initial BuildState: %v", err)
	}

	prevGoodZone := prevState.RootZones["default"]["good.com."]
	prevBadZone := prevState.RootZones["default"]["bad.com."]
	if prevGoodZone == nil || prevBadZone == nil {
		t.Fatal("zones missing from initial state; test setup error")
	}

	// Corrupt bad.com.zone so the second build fails mid-run.
	if err := os.WriteFile(badFile, []byte("INVALID ZONE CONTENT %%%"), 0o644); err != nil {
		t.Fatalf("corrupt zone file: %v", err)
	}

	// Second build must fail because bad.com.zone is now unparseable.
	_, _, err = BuildState(cfg, config.AliasMap{}, nil, nil, nil, &prevState, VerifyModeHash, nil, nil, nil)
	if err == nil {
		t.Fatal("expected BuildState to return an error when a zone file is unparseable; got nil")
	}

	// Previous state must be completely intact after the failed rebuild.
	// Neither the zone pointers nor the map structure may have been mutated.
	if prevState.RootZones["default"]["good.com."] != prevGoodZone {
		t.Error("good.com. zone pointer was modified in previous state by a failed rebuild (rollback violated)")
	}
	if prevState.RootZones["default"]["bad.com."] != prevBadZone {
		t.Error("bad.com. zone pointer was modified in previous state by a failed rebuild (rollback violated)")
	}
}

// A change confined to an $INCLUDE file must re-parse every zone that includes
// it, directly or through another include, and no other zone (issue #86).
func TestBuildState_IncludeChangeReparsesZone(t *testing.T) {
	for _, mode := range []VerifyMode{VerifyModeHash, VerifyModeSize} {
		t.Run(mode.String(), func(t *testing.T) {
			dir := t.TempDir()
			write := func(name, content string) string {
				t.Helper()
				path := filepath.Join(dir, name)
				if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
					t.Fatal(err)
				}
				return path
			}
			soa := "@ 300 IN SOA ns1 admin 1 3600 900 604800 300\n"
			leaf := write("leaf", "www 300 IN A 192.0.2.1\n")
			write("middle", "$INCLUDE leaf\n")
			cfg := singleViewConfig([]config.Zone{
				{Name: "direct.example", File: write("direct", soa+"$include \""+leaf+"\";\n")},
				{Name: "nested.example", File: write("nested", soa+"$INCLUDE middle\n")},
				{Name: "plain.example", File: write("plain", soa)},
			})
			build := func(prev *ServerState) (ServerState, BuildSummary) {
				t.Helper()
				st, sum, err := BuildState(cfg, nil, nil, nil, nil, prev, mode, nil, nil, nil)
				if err != nil {
					t.Fatal(err)
				}
				return st, sum
			}

			first, _ := build(nil)
			second, sum := build(&first)
			if sum.Reused != 3 || sum.Reparsed != 0 {
				t.Fatalf("nothing changed: got %+v, want 3 reused", sum)
			}

			// second reused its zones, so this also covers fingerprints carried
			// over from an earlier build.
			write("leaf", "www 300 IN A 192.0.2.100\n")
			third, sum := build(&second)
			if sum.Reused != 1 || sum.Reparsed != 2 {
				t.Fatalf("leaf changed: got %+v, want 1 reused and 2 reparsed", sum)
			}
			for _, origin := range []string{"direct.example.", "nested.example."} {
				rrs := third.RootZones["default"][origin].Lookup("www."+origin, dns.TypeA)
				if len(rrs) != 1 || !strings.HasSuffix(rrs[0].String(), "192.0.2.100") {
					t.Errorf("%s: got %v, want the new address", origin, rrs)
				}
			}

			if err := os.Remove(leaf); err != nil {
				t.Fatal(err)
			}
			if _, _, err := BuildState(cfg, nil, nil, nil, nil, &third, mode, nil, nil, nil); err == nil {
				t.Error("removing an included file must fail the reload")
			}
		})
	}
}

// A relative $INCLUDE follows the zone file. Moving a zone to another directory
// with an identical zone file must load and track the include found there.
func TestBuildState_IncludeFollowsMovedZoneFile(t *testing.T) {
	dir := t.TempDir()
	write := func(sub, name, content string) string {
		t.Helper()
		path := filepath.Join(dir, sub, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
		return path
	}
	config := func(sub, address string) *config.Config {
		main := write(sub, "main", "@ 300 IN SOA ns1 admin 1 3600 900 604800 300\n$INCLUDE leaf\n")
		write(sub, "leaf", "www 300 IN A "+address+"\n")
		return singleViewConfig([]config.Zone{{Name: "example.com", File: main}})
	}

	first, _, err := BuildState(config("old", "192.0.2.1"), nil, nil, nil, nil, nil, VerifyModeHash, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	second, _, err := BuildState(config("new", "192.0.2.100"), nil, nil, nil, nil, &first, VerifyModeHash, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	rrs := second.RootZones["default"]["example.com."].Lookup("www.example.com.", dns.TypeA)
	if len(rrs) != 1 || !strings.HasSuffix(rrs[0].String(), "192.0.2.100") {
		t.Errorf("got %v, want the address from the new directory", rrs)
	}
}
