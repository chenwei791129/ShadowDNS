package artifact

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"runtime/debug"
	"strings"
	"testing"
	"time"
)

func TestCollect(t *testing.T) {
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	runner, err := os.ReadFile(self)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	server := filepath.Join(dir, "private-server")
	client := filepath.Join(dir, "private-client")
	for path, content := range map[string]string{server: "server", client: "client"} {
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	m, err := Collect(server, client)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := time.Parse(time.RFC3339, m.RecordedAt); err != nil || !strings.HasSuffix(m.RecordedAt, "Z") {
		t.Fatalf("expected UTC timestamp, got %q", m.RecordedAt)
	}
	if m.Environment.OS != runtime.GOOS || m.Environment.Arch != runtime.GOARCH || m.Environment.LogicalCPUs != runtime.NumCPU() {
		t.Fatalf("unexpected environment: %+v", m.Environment)
	}
	if v := runtime.Version(); goVersion.MatchString(v) &&
		(m.Environment.GoVersion == nil || *m.Environment.GoVersion != v ||
			m.Runner.GoVersion == nil || *m.Runner.GoVersion != v) {
		t.Fatal("missing runtime or runner Go version")
	}
	digest := func(b []byte) string { return fmt.Sprintf("%x", sha256.Sum256(b)) }
	if m.Runner.SHA256 != digest(runner) || m.Server != (Tool{SHA256: digest([]byte("server"))}) ||
		m.DNSPyre == nil || *m.DNSPyre != (Tool{SHA256: digest([]byte("client"))}) {
		t.Fatalf("unexpected binary metadata: %+v", m)
	}
	data, err := Encode("throughput", "COMPLETE", m, nil)
	if err != nil || strings.Contains(string(data), "private-") || strings.Contains(string(data), dir) {
		t.Fatalf("report contains a path or failed to encode: %v", err)
	}
	startup, err := Collect(self, "")
	if err != nil || startup.DNSPyre != nil {
		t.Fatalf("startup must not require or report a client: %v", err)
	}
	if startup.Server != (Tool{SHA256: digest(runner)}) {
		t.Fatal("expected only the specified Go launcher's digest")
	}
	missing := filepath.Join(dir, "private-missing")
	for _, paths := range [][2]string{{missing, ""}, {server, missing}, {dir, ""}} {
		if _, err := Collect(paths[0], paths[1]); err == nil || strings.Contains(err.Error(), dir) {
			t.Fatalf("expected a path-free fingerprint error, got %v", err)
		}
	}
}

func TestBuildInfoAllowlist(t *testing.T) {
	const rev = "0123456789abcdef0123456789abcdef01234567"
	info := debug.BuildInfo{
		Path:      "github.com/chenwei791129/ShadowDNS/cmd/shadowdns",
		GoVersion: "go1.27.4",
		Main:      debug.Module{Path: "github.com/chenwei791129/ShadowDNS", Version: "v0.0.0-20261222123456-0123456789ab+dirty"},
		Settings: []debug.BuildSetting{
			{Key: "vcs.revision", Value: rev},
			{Key: "-ldflags", Value: "-s -w -buildid= -X main.version=v1.2.3 -X main.secret=private"},
		},
	}
	var server Tool
	server.readBuild(&info, serverTool)
	if server.Version != nil || server.GoVersion == nil || *server.GoVersion != "go1.27.4" || server.Revision == nil || *server.Revision != rev {
		t.Fatalf("expected only Go version and revision before scraping: %+v", server)
	}
	info.Settings = nil
	var local, runner Tool
	local.readBuild(&info, serverTool)
	runner.readBuild(&info, runnerTool)
	if local.Version != nil || runner.Version == nil || *runner.Version != info.Main.Version {
		t.Fatal("only the runner should use the Go pseudo-version")
	}
	info.GoVersion = "go1.27.4 private.example"
	info.Main.Version = "v1.2.3-private"
	info.Settings = []debug.BuildSetting{
		{Key: "vcs.revision", Value: rev + "\nprivate"},
		{Key: "-ldflags", Value: "-X main.version=v1.2.3+private.example"},
	}
	var unsafe Tool
	unsafe.readBuild(&info, runnerTool)
	if unsafe != (Tool{}) {
		t.Fatal("unexpected build string survived filtering")
	}
}

func TestServerRejectsUnrelatedBuildInfo(t *testing.T) {
	const module = "github.com/chenwei791129/ShadowDNS"
	for _, tc := range []struct{ path, main string }{
		{"example.org/launcher", "example.org/launcher"},
		{module + "/cmd/other", module},
		{module + "/cmd/shadowdns", "example.org/other"},
	} {
		info := debug.BuildInfo{
			Path:      tc.path,
			Main:      debug.Module{Path: tc.main},
			GoVersion: "go1.27.4",
			Settings:  []debug.BuildSetting{{Key: "vcs.revision", Value: strings.Repeat("a", 40)}},
		}
		server := Tool{SHA256: "digest"}
		server.readBuild(&info, serverTool)
		if server != (Tool{SHA256: "digest"}) {
			t.Errorf("%s (module %s): expected only the file digest, got %+v", tc.path, tc.main, server)
		}
	}
}

func TestDNSPyreVersionFromBinary(t *testing.T) {
	const module = "github.com/tantalor93/dnspyre/v3"
	dep := &debug.Module{Path: module, Version: "v3.9.1"}
	info := debug.BuildInfo{
		Path:      module,
		GoVersion: "go1.27.4",
		Main:      debug.Module{Path: "example.org/tools", Version: "v1.2.3"},
		Settings:  []debug.BuildSetting{{Key: "vcs.revision", Value: strings.Repeat("a", 40)}},
	}
	check := func(want string) {
		t.Helper()
		client := Tool{SHA256: "digest"}
		client.readBuild(&info, dnspyreTool)
		if client.SHA256 != "digest" || client.GoVersion == nil || *client.GoVersion != info.GoVersion {
			t.Fatal("lost binary fingerprint or Go version")
		}
		if info.Path == module && info.Main.Path == module {
			if client.Revision == nil || *client.Revision != info.Settings[0].Value {
				t.Fatal("missing dnspyre revision")
			}
		} else if client.Revision != nil {
			t.Fatal("reported an unrelated revision as dnspyre's revision")
		}
		if want == "" && client.Version != nil {
			t.Errorf("unexpected dnspyre version %q (main %s)", *client.Version, info.Main.Path)
		} else if want != "" && (client.Version == nil || *client.Version != want) {
			t.Errorf("wrong dnspyre version, expected %q", want)
		}
	}
	check("")
	info.Deps = []*debug.Module{dep}
	check("v3.9.1")
	info.Path = "example.org/tools/other"
	check("")
	info.Path = module
	dep.Replace = &debug.Module{Path: "/private/local"}
	check("")
	checkReplacement := func(mod *debug.Module) {
		mod.Replace = &debug.Module{Path: "example.org/fork/v3", Version: "v3.10.0"}
		check("")
		mod.Replace = &debug.Module{Path: module, Version: "v3.10.0"}
		check("v3.10.0")

		original := mod.Version
		for _, tc := range []struct{ version, path, want string }{
			{"v3.12.0", "./dnspyre-drain-v1", "v3.12.0+shadowdns.drain1"},
			{"v3.12.1", "./dnspyre-drain-v1", ""},
			{"v3.12.0+shadowdns.drain1", "./dnspyre-drain-v1", ""},
			{"v3.12.0", "./dnspyre-drain-v2", ""},
			{"v3.12.0", "./dnspyre-drain-v1/", ""},
			{"v3.12.0", "dnspyre-drain-v1", ""},
			{"v3.12.0", "../dnspyre-drain-v1", ""},
			{"v3.12.0", "/private/dnspyre-drain-v1", ""},
		} {
			mod.Version = tc.version
			mod.Replace = &debug.Module{Path: tc.path, Version: "(devel)"}
			check(tc.want)
		}
		// Only the replacement identifies the patch, not a claimed version.
		mod.Version, mod.Replace = "v3.12.0+shadowdns.drain1", nil
		check("")
		mod.Version = original
	}
	checkReplacement(dep)
	info.Main = debug.Module{Path: module, Version: "v3.11.0"}
	check("v3.11.0")
	checkReplacement(&info.Main)
	info.Path = module + "/other"
	check("")
}

func TestEncodeEnvelope(t *testing.T) {
	result := map[string]map[string]uint64{"ready": {"gc_count": math.MaxUint64}}
	mdata := Metadata{Environment: Environment{GoVersion: AllowedGoVersion("go1.27.4 private.example")}}
	data, err := Encode("startup", "COMPLETE", mdata, result)
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]json.RawMessage
	if err := json.Unmarshal(data, &doc); err != nil {
		t.Fatal(err)
	}
	if len(doc) != 5 || string(doc["schema_version"]) != "1" || string(doc["suite"]) != `"startup"` ||
		string(doc["status"]) != `"COMPLETE"` || string(doc["result"]) != `{"ready":{"gc_count":18446744073709551615}}` {
		t.Fatalf("unexpected envelope: %s", data)
	}
	var m map[string]any
	if err := json.Unmarshal(doc["metadata"], &m); err != nil {
		t.Fatal(err)
	}
	tool := map[string]any{"sha256": "", "version": nil, "go_version": nil, "revision": nil}
	want := map[string]any{
		"recorded_at": "",
		"environment": map[string]any{"os": "", "arch": "", "logical_cpus": float64(0), "go_version": nil},
		"runner":      tool,
		"server":      tool,
		"dnspyre":     nil,
	}
	if !reflect.DeepEqual(m, want) {
		t.Fatalf("unexpected metadata: %s", doc["metadata"])
	}
}

func TestEncodeStatusAndErrors(t *testing.T) {
	if _, err := Encode("compare", "WARN", Metadata{}, nil); err != nil {
		t.Fatal(err)
	}
	for _, pair := range [][2]string{{"throughput", "PASS"}, {"compare", "COMPLETE"}, {"private", "INVALID"}} {
		if _, err := Encode(pair[0], pair[1], Metadata{}, nil); err == nil || strings.Contains(err.Error(), "private") {
			t.Fatalf("expected a safe envelope error, got %v", err)
		}
	}
	if _, err := Encode("soak", "INCONCLUSIVE", Metadata{}, math.NaN()); err == nil {
		t.Fatal("non-finite result must fail encoding")
	}
}
