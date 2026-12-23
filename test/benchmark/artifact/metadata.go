// Package artifact produces portable benchmark reports.
package artifact

import (
	"crypto/sha256"
	"debug/buildinfo"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"regexp"
	"runtime"
	"runtime/debug"
	"time"
)

type Metadata struct {
	RecordedAt  string      `json:"recorded_at"`
	Environment Environment `json:"environment"`
	Runner      Tool        `json:"runner"`
	Server      Tool        `json:"server"`
	DNSPyre     *Tool       `json:"dnspyre"`
}

type Environment struct {
	OS          string  `json:"os"`
	Arch        string  `json:"arch"`
	LogicalCPUs int     `json:"logical_cpus"`
	GoVersion   *string `json:"go_version"`
}

type Tool struct {
	SHA256    string  `json:"sha256"`
	Version   *string `json:"version"`
	GoVersion *string `json:"go_version"`
	Revision  *string `json:"revision"`
}

const dnspyreModule = "github.com/tantalor93/dnspyre/v3"

type toolKind int

const (
	runnerTool toolKind = iota
	serverTool
	dnspyreTool
)

// Collect fingerprints the actual files without invoking any of the tools.
// Startup measurements have no load generator and pass an empty clientPath.
func Collect(serverPath, clientPath string) (Metadata, error) {
	self, err := os.Executable()
	if err != nil {
		return Metadata{}, errors.New("cannot locate benchmark runner")
	}
	m := Metadata{
		RecordedAt: time.Now().UTC().Format(time.RFC3339),
		Environment: Environment{
			OS: runtime.GOOS, Arch: runtime.GOARCH, LogicalCPUs: runtime.NumCPU(),
			GoVersion: AllowedGoVersion(runtime.Version()),
		},
	}
	m.Runner, err = fingerprint(self, runnerTool)
	if err != nil {
		return Metadata{}, errors.New("cannot fingerprint benchmark runner")
	}
	m.Server, err = fingerprint(serverPath, serverTool)
	if err != nil {
		return Metadata{}, errors.New("cannot fingerprint ShadowDNS binary")
	}
	if clientPath != "" {
		client, err := fingerprint(clientPath, dnspyreTool)
		if err != nil {
			return Metadata{}, errors.New("cannot fingerprint dnspyre binary")
		}
		m.DNSPyre = &client
	}
	return m, nil
}

func fingerprint(path string, kind toolKind) (Tool, error) {
	// A device or FIFO could block indefinitely before the benchmark starts.
	stat, err := os.Stat(path)
	if err != nil || !stat.Mode().IsRegular() {
		return Tool{}, errors.New("expected a regular file")
	}
	f, err := os.Open(path)
	if err != nil {
		return Tool{}, err
	}
	defer func() { _ = f.Close() }()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return Tool{}, err
	}
	t := Tool{SHA256: hex.EncodeToString(h.Sum(nil))}
	if info, err := buildinfo.Read(f); err == nil {
		t.readBuild(info, kind)
	}
	return t, nil
}

var (
	goVersion = regexp.MustCompile(`^go[0-9]{1,2}\.[0-9]{1,3}(\.[0-9]{1,3}|rc[0-9]{1,2}|beta[0-9]{1,2})?$`)

	// Allow release tags and Go pseudo-versions, not arbitrary SemVer suffixes.
	version  = regexp.MustCompile(`^v[0-9]{1,4}\.[0-9]{1,4}\.[0-9]{1,4}(-((0\.)?[0-9]{14}-[0-9a-f]{12}|(alpha|beta|rc)\.?[0-9]{1,3}))?(\+dirty)?$`)
	revision = regexp.MustCompile(`^([0-9a-f]{40}|[0-9a-f]{64})$`)
)

// AllowedGoVersion returns nil for Go versions outside the report allowlist.
func AllowedGoVersion(v string) *string {
	if goVersion.MatchString(v) {
		return &v
	}
	return nil
}

func (t *Tool) readBuild(info *debug.BuildInfo, kind toolKind) {
	const shadowDNS = "github.com/chenwei791129/ShadowDNS"
	if kind == serverTool && (info.Path != shadowDNS+"/cmd/shadowdns" || info.Main.Path != shadowDNS) {
		return
	}
	t.GoVersion = AllowedGoVersion(info.GoVersion)
	if kind == dnspyreTool && info.Path != dnspyreModule {
		return
	}
	if kind == dnspyreTool && info.Main.Path != dnspyreModule {
		// Never attribute the tools module's version or revision to dnspyre.
		for _, dep := range info.Deps {
			if dep.Path == dnspyreModule {
				t.Version = moduleVersion(dep)
				break
			}
		}
		return
	}
	// ShadowDNS reports its runtime version through shadowdns_build_info.
	if kind != serverTool {
		t.Version = moduleVersion(&info.Main)
	}
	for _, setting := range info.Settings {
		if setting.Key == "vcs.revision" && revision.MatchString(setting.Value) {
			t.Revision = &setting.Value
		}
	}
}

func moduleVersion(mod *debug.Module) *string {
	if mod.Replace != nil {
		// tools/dnspyre/build.sh builds the patched client from this directory.
		if mod.Path == dnspyreModule && mod.Version == "v3.12.0" && mod.Replace.Path == "./dnspyre-drain-v1" {
			return new("v3.12.0+shadowdns.drain1")
		}
		if mod.Replace.Path != mod.Path {
			return nil
		}
		mod = mod.Replace
	}
	if version.MatchString(mod.Version) {
		return &mod.Version
	}
	return nil
}

// Encode wraps the original suite result without converting counters to float64.
func Encode(suite, status string, metadata Metadata, result any) ([]byte, error) {
	switch suite {
	case "startup", "throughput", "capacity", "reload", "soak", "all":
		if status != "COMPLETE" && status != "INVALID" && status != "INCONCLUSIVE" {
			return nil, errors.New("invalid measurement status")
		}
	case "compare":
		if status != "PASS" && status != "FAIL" && status != "WARN" && status != "INCONCLUSIVE" {
			return nil, errors.New("invalid comparison status")
		}
	default:
		return nil, errors.New("invalid benchmark suite")
	}
	data, err := json.Marshal(struct {
		SchemaVersion int      `json:"schema_version"`
		Suite         string   `json:"suite"`
		Status        string   `json:"status"`
		Metadata      Metadata `json:"metadata"`
		Result        any      `json:"result"`
	}{1, suite, status, metadata, result})
	if err != nil {
		return nil, errors.New("cannot encode benchmark report")
	}
	return data, nil
}
