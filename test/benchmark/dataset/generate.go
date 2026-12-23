// Package dataset generates self-contained synthetic ShadowDNS inputs.
package dataset

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
)

type Manifest struct {
	Version       int    `json:"version"`
	Profile       string `json:"profile"`
	Mode          string `json:"mode"`
	Seed          int64  `json:"seed"`
	Zones         int    `json:"zones"`
	Roots         int    `json:"roots"`
	Views         []View `json:"views"`
	LogicalRR     int    `json:"logical_rr"`
	SourceRR      int    `json:"source_rr"`
	ContentSHA256 string `json:"content_sha256"`
}

type View struct {
	Name    string `json:"name"`
	Country string `json:"country"`
	ECS     string `json:"ecs"`
	ProbeA  string `json:"probe_a"`
}

type scale struct {
	zones, views, averageRR int
}

var profiles = map[string]scale{
	"tiny":   {10, 1, 1000},
	"small":  {100, 3, 1000},
	"medium": {1000, 5, 1000},
	"large":  {5000, 7, 1200},
	"xlarge": {10000, 7, 1200},
}

func lookupProfile(profile string) (scale, error) {
	p, ok := profiles[profile]
	if !ok {
		return scale{}, fmt.Errorf("unknown profile %q", profile)
	}
	return p, nil
}

// ViewCount lets callers validate per-view budgets before generating any files.
func ViewCount(profile string) (int, error) {
	p, err := lookupProfile(profile)
	return p.views, err
}

// Generate writes a dataset into a new or empty directory. Run the server
// from this directory so geoip-directory resolves without absolute paths.
func Generate(ctx context.Context, out, profile, mode string, seed int64) (Manifest, error) {
	if err := ctx.Err(); err != nil {
		return Manifest{}, err
	}
	p, err := lookupProfile(profile)
	if err != nil {
		return Manifest{}, err
	}
	if mode != "alias" && mode != "standalone" {
		return Manifest{}, fmt.Errorf("unknown mode %q", mode)
	}
	if out == "" {
		return Manifest{}, errors.New("--output is required")
	}
	if err := os.MkdirAll(out, 0o755); err != nil {
		return Manifest{}, err
	}
	// Resolve symlinks before Join can collapse a following ".." lexically.
	out, err = filepath.EvalSymlinks(out)
	if err != nil {
		return Manifest{}, err
	}
	if entries, err := os.ReadDir(out); err != nil {
		return Manifest{}, err
	} else if len(entries) != 0 {
		return Manifest{}, errors.New("output directory is not empty")
	}
	for _, dir := range []string{"geoip", "zones", "queries"} {
		if err := os.Mkdir(filepath.Join(out, dir), 0o755); err != nil {
			return Manifest{}, err
		}
	}
	files := make(checksums)
	if err := writeGeoIP(filepath.Join(out, "geoip"), p.views); err != nil {
		return Manifest{}, err
	}
	for _, path := range []string{"geoip/GeoLite2-Country.mmdb", "geoip/GeoLite2-ASN.mmdb"} {
		data, err := os.ReadFile(filepath.Join(out, path))
		if err != nil {
			return Manifest{}, err
		}
		files[path] = sha256.Sum256(data)
	}

	m := Manifest{Version: 1, Profile: profile, Mode: mode, Seed: seed, Zones: p.zones}
	zones := p.layout(seed)
	if err := files.writeZones(ctx, out, zones, p.views, &m); err != nil {
		return Manifest{}, err
	}
	if err := ctx.Err(); err != nil {
		return Manifest{}, err
	}
	for scenario, queries := range queryLists(zones) {
		if err := ctx.Err(); err != nil {
			return Manifest{}, err
		}
		if err := files.write(out, "queries/"+scenario+".txt", queries.Bytes()); err != nil {
			return Manifest{}, err
		}
	}
	m.ContentSHA256 = files.digest()
	data, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return Manifest{}, err
	}
	return m, os.WriteFile(filepath.Join(out, "manifest.json"), append(data, '\n'), 0o644)
}

func (files checksums) writeZones(ctx context.Context, out string, zones []zone, views int, m *Manifest) error {
	var named, config bytes.Buffer
	named.WriteString("options { geoip-directory \"geoip\"; listen-on { 127.0.0.1; }; notify no; };\n")
	if m.Mode == "alias" {
		config.WriteString("aliases:\n")
		var group string
		for _, z := range zones {
			if z.name == z.root {
				m.Roots++
				continue
			}
			if z.root != group {
				group = z.root
				fmt.Fprintf(&config, "  %s:\n    members:\n", group)
			}
			fmt.Fprintf(&config, "      - %s\n", z.name)
		}
	} else {
		m.Roots = len(zones)
		config.WriteString("aliases: {}\n")
	}
	for i := range views {
		v := View{fmt.Sprintf("view%d", i), viewCountries[i], viewSubnet(i), fmt.Sprintf("192.0.2.%d", i+1)}
		m.Views = append(m.Views, v)
		match := "geoip country " + v.Country
		if i == views-1 {
			match = "any"
		}
		fmt.Fprintf(&named, "view %q {\n  match-clients { %s; };\n", v.Name, match)
		for _, z := range zones {
			if err := ctx.Err(); err != nil {
				return err
			}
			path := "zones/" + v.Name + "-" + z.name
			fmt.Fprintf(&named, "  zone %q { type master; file %q; };\n", z.name, path)
			data := z.records(v, m.Mode)
			if err := files.write(out, path, data); err != nil {
				return err
			}
			m.LogicalRR += z.count
			m.SourceRR += bytes.Count(data, []byte{'\n'}) - 1 // Exclude $TTL.
		}
		named.WriteString("};\n")
	}

	if err := files.write(out, "named.conf", named.Bytes()); err != nil {
		return err
	}
	return files.write(out, "shadowdns.yaml", config.Bytes())
}

type checksums map[string][sha256.Size]byte

func (c checksums) write(out, path string, data []byte) error {
	c[path] = sha256.Sum256(data)
	return os.WriteFile(filepath.Join(out, path), data, 0o644)
}

// Hash sorted sha256sum lines for every input except the manifest itself.
func (c checksums) digest() string {
	h := sha256.New()
	for _, path := range slices.Sorted(maps.Keys(c)) {
		_, _ = fmt.Fprintf(h, "%x  %s\n", c[path], path)
	}
	return fmt.Sprintf("%x", h.Sum(nil))
}
