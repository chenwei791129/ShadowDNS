package server

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/miekg/dns"
	"go.uber.org/zap"

	"github.com/chenwei791129/ShadowDNS/internal/config"
	"github.com/chenwei791129/ShadowDNS/internal/zone"
)

// A name that exists, with records of another type or only because a name below it
// does, must not get a wildcard answer (RFC 4592, issue #90). BIND 9.18 gives the
// same answers for the root zone.
//
// Backup zones are exempt: "only-in-backup.ent.w" stands for the hostnames that
// real backup zone files have and their root zones lack. The exemption does not cover
// names with an address or CNAME in the root zone (issue #109).
func TestWildcard_BlockedByExistingNames(t *testing.T) {
	load := func(origin, records string) *zone.Zone {
		t.Helper()
		path := filepath.Join(t.TempDir(), "zone")
		if err := os.WriteFile(path, []byte("$TTL 60\n@ IN SOA ns1 admin 1 1 1 1 1\n@ IN NS ns1\n"+records), 0o600); err != nil {
			t.Fatal(err)
		}
		z, err := zone.ParseFile(path, origin, nil)
		if err != nil {
			t.Fatal(err)
		}
		return zone.Classify(z, config.AliasMap{"example.net.": "example.com."}, nil, zap.NewNop())
	}
	root := load("example.com.", `* IN A 192.0.2.9
host IN TXT "x"
a.ent.w IN A 192.0.2.1
*.w IN A 192.0.2.8
*.w IN AAAA 2001:db8::8
*.w IN MX 10 mail
to-addr IN CNAME a.ent.w
to-host IN CNAME host
to-nohost IN CNAME nohost
`)
	backup := load("example.net.", `_dmarc.mail IN TXT "backup"
only-in-backup.ent.w IN CNAME somewhere.example.org.
`)
	addr, cancel := newRootBackupServer(t, root, backup)
	defer cancel()

	for _, tc := range []struct {
		name  string
		rcode int
		want  string // address, "" for none
	}{
		{"nohost.example.com.", dns.RcodeSuccess, "192.0.2.9"},
		{"a.nohost.example.com.", dns.RcodeSuccess, "192.0.2.9"},
		{"host.example.com.", dns.RcodeSuccess, ""},
		{"x.host.example.com.", dns.RcodeNameError, ""},
		{"w.example.com.", dns.RcodeSuccess, ""},
		{"foo.w.example.com.", dns.RcodeSuccess, "192.0.2.8"},
		{"ent.w.example.com.", dns.RcodeSuccess, ""},
		{"zz.ent.w.example.com.", dns.RcodeNameError, ""},
		{"a.ent.w.example.com.", dns.RcodeSuccess, "192.0.2.1"},

		{"nohost.example.net.", dns.RcodeSuccess, "192.0.2.9"},
		{"only-in-backup.ent.w.example.net.", dns.RcodeSuccess, "192.0.2.8"},
		{"host.example.net.", dns.RcodeSuccess, "192.0.2.9"},
		{"x.host.example.net.", dns.RcodeNameError, ""},
		{"mail.example.net.", dns.RcodeSuccess, "192.0.2.9"},
		{"a.ent.w.example.net.", dns.RcodeSuccess, "192.0.2.1"},
	} {
		resp := query(t, "udp", addr, tc.name, dns.TypeA)
		got := ""
		if len(resp.Answer) > 0 {
			got = resp.Answer[0].(*dns.A).A.String()
		}
		if resp.Rcode != tc.rcode || got != tc.want {
			t.Errorf("%s A: got %s %q, want %s %q", tc.name, dns.RcodeToString[resp.Rcode], got, dns.RcodeToString[tc.rcode], tc.want)
		}
	}

	// The same rules apply to a CNAME target, also when the chain is collapsed.
	for _, collapse := range []bool{false, true} {
		srv := NewServer(ServerState{
			Matcher:       makeAnyMatcher("default"),
			ZoneOrigins:   map[string][]string{"default": {root.Origin, backup.Origin}},
			RootZones:     map[string]map[string]*zone.Zone{"default": {root.Origin: root}},
			BackupZones:   map[string]map[string]*zone.Zone{"default": {backup.Origin: backup}},
			Aliases:       config.AliasMap{backup.Origin: root.Origin},
			CollapseFlags: config.CollapseFlags{root.Origin: collapse},
		}, nil)
		addr, _, cancel := startTestServer(t, srv)
		for name, want := range map[string]bool{
			"to-host.example.com.": false, "to-nohost.example.com.": true,
			"to-host.example.net.": true, "to-nohost.example.net.": true,
		} {
			resp := query(t, "udp", addr, name, dns.TypeA)
			got := slices.ContainsFunc(resp.Answer, func(rr dns.RR) bool {
				a, ok := rr.(*dns.A)
				return ok && a.A.String() == "192.0.2.9"
			})
			if resp.Rcode != dns.RcodeSuccess || got != want {
				t.Errorf("collapse=%v %s A: got %s %v, want the wildcard's address: %v", collapse, name, dns.RcodeToString[resp.Rcode], resp.Answer, want)
			}
		}
		for _, origin := range []string{root.Origin, backup.Origin} {
			target := "a.ent.w." + origin
			for _, name := range []string{target, "to-addr." + origin} {
				for _, qtype := range []uint16{dns.TypeAAAA, dns.TypeMX} {
					resp := query(t, "udp", addr, name, qtype)
					for _, rr := range resp.Answer {
						if c, ok := rr.(*dns.CNAME); !ok || c.Target != target {
							t.Errorf("collapse=%v %s %s: got %v, want no wildcard record", collapse, name, dns.TypeToString[qtype], rr)
						}
					}
					if resp.Rcode != dns.RcodeSuccess || len(resp.Ns) != 1 {
						t.Errorf("collapse=%v %s %s: got %s, authority %v; want NODATA", collapse, name, dns.TypeToString[qtype], dns.RcodeToString[resp.Rcode], resp.Ns)
					}
				}
			}
		}
		cancel()
	}
}
