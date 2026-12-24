package server

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/miekg/dns"
	"go.uber.org/zap"

	"github.com/chenwei791129/ShadowDNS/internal/config"
	"github.com/chenwei791129/ShadowDNS/internal/transfer"
	"github.com/chenwei791129/ShadowDNS/internal/zone"
)

// A CNAME in a backup zone file is served at names with a label that starts with
// an underscore, where it replaces everything the root has (issue #106).
func TestBackupZone_UnderscoreCNAME(t *testing.T) {
	aliases := config.AliasMap{"example.net.": "example.com."}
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
		return zone.Classify(z, aliases, nil, zap.NewNop())
	}
	root := load("example.com.", `* IN A 192.0.2.9
www IN A 192.0.2.1
cdn IN CNAME www
_other IN CNAME root.example.org.
_text IN TXT "root"
_inherited IN CNAME www
_self IN CNAME www
loop1 IN CNAME loop2
loop2 IN CNAME loop1
`)
	backup := load("example.net.", `_new IN CNAME new.example.org.
_other IN CNAME Backup.Example.org.
_text IN CNAME text.example.org.
_local IN CNAME cdn
_embedded IN CNAME example.com.validation.example.org.
sel._domainkey IN CNAME key.example.org.
_self IN CNAME _self
_hop IN CNAME _new
_long1 IN CNAME _long2
_long2 IN CNAME loop1
_to-other IN CNAME _other
www IN CNAME ignored.example.org.
plain IN CNAME ignored.example.org.
*._wild IN CNAME ignored.example.org.
`)
	acl, err := transfer.NewACL([]string{"127.0.0.1"})
	if err != nil {
		t.Fatal(err)
	}

	for _, collapse := range []bool{false, true} {
		srv := NewServer(ServerState{
			Matcher:          makeAnyMatcher("default"),
			ZoneOrigins:      map[string][]string{"default": {root.Origin, backup.Origin}},
			RootZones:        map[string]map[string]*zone.Zone{"default": {root.Origin: root}},
			BackupZones:      map[string]map[string]*zone.Zone{"default": {backup.Origin: backup}},
			Aliases:          aliases,
			AliasFlags:       config.AliasFlags{backup.Origin: true}, // rewrite_rdata_labels
			CollapseFlags:    config.CollapseFlags{root.Origin: collapse},
			AllowTransferACL: acl,
		}, nil)
		udp, tcp, cancel := startTestServer(t, srv)

		// ask returns the answer as "TYPE data" items without the owner.
		ask := func(name string, qtype uint16) string {
			var got []string
			for _, rr := range query(t, "udp", udp, name, qtype).Answer {
				f := strings.Fields(rr.String())
				got = append(got, strings.Join(f[3:], " "))
			}
			return strings.Join(got, ", ")
		}
		self, hop := "CNAME _self.example.net.", "CNAME _new.example.net., CNAME new.example.org."
		toOther := "CNAME _other.example.net., CNAME Backup.Example.org."
		local := "CNAME cdn.example.net., CNAME www.example.net., A 192.0.2.1"
		inherited := "CNAME www.example.net., A 192.0.2.1"
		if collapse {
			local, inherited = "A 192.0.2.1", "A 192.0.2.1"
			self, hop, toOther = "", "CNAME new.example.org.", "CNAME Backup.Example.org."
		}
		for _, tc := range []struct {
			name  string
			qtype uint16
			want  string
		}{
			{"_new.example.net.", dns.TypeCNAME, "CNAME new.example.org."},
			{"_NEW.example.net.", dns.TypeA, "CNAME new.example.org."},
			{"_new.example.com.", dns.TypeA, "A 192.0.2.9"},
			{"_other.example.net.", dns.TypeCNAME, "CNAME Backup.Example.org."},
			{"_other.example.net.", dns.TypeTXT, "CNAME Backup.Example.org."},
			{"_text.example.net.", dns.TypeTXT, "CNAME text.example.org."},
			{"_local.example.net.", dns.TypeA, local},
			{"_inherited.example.net.", dns.TypeA, inherited},
			// The target's own override comes first, not the root's record.
			{"_self.example.net.", dns.TypeA, self},
			{"_hop.example.net.", dns.TypeA, hop},
			{"_to-other.example.net.", dns.TypeA, toOther},
			{"_embedded.example.net.", dns.TypeCNAME, "CNAME example.com.validation.example.org."},
			{"sel._domainkey.example.net.", dns.TypeTXT, "CNAME key.example.org."},
			{"www.example.net.", dns.TypeA, "A 192.0.2.1"},
			{"plain.example.net.", dns.TypeA, "A 192.0.2.9"},
			{"x._wild.example.net.", dns.TypeA, "A 192.0.2.9"},
		} {
			if got := ask(tc.name, tc.qtype); got != tc.want {
				t.Errorf("collapse=%v %s %s: got %q, want %q", collapse, tc.name, dns.TypeToString[tc.qtype], got, tc.want)
			}
		}

		// Overrides and root records share the limit of 8 CNAMEs.
		want8 := zone.MaxCNAMEDepth
		if collapse {
			want8 = 1
		}
		if n := len(query(t, "udp", udp, "_long1.example.net.", dns.TypeA).Answer); n != want8 {
			t.Errorf("collapse=%v: got %d records for a loop behind two overrides, want %d", collapse, n, want8)
		}

		// The transfer has the same records, once, and nothing else at these names.
		req := new(dns.Msg)
		req.SetAxfr("example.net.")
		ch, err := new(dns.Transfer).In(req, tcp)
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		for env := range ch {
			if env.Error != nil {
				t.Fatal(env.Error)
			}
			for _, rr := range env.RR {
				if f := strings.Fields(rr.String()); strings.Contains(f[0], "_") {
					got = append(got, f[0]+" "+strings.Join(f[3:], " "))
				}
			}
		}
		slices.Sort(got)
		want := []string{
			"_embedded.example.net. CNAME example.com.validation.example.org.",
			"_hop.example.net. CNAME _new.example.net.",
			"_inherited.example.net. CNAME www.example.net.",
			"_local.example.net. CNAME cdn.example.net.",
			"_long1.example.net. CNAME _long2.example.net.",
			"_long2.example.net. CNAME loop1.example.net.",
			"_new.example.net. CNAME new.example.org.",
			"_other.example.net. CNAME Backup.Example.org.",
			"_self.example.net. CNAME _self.example.net.",
			"_text.example.net. CNAME text.example.org.",
			"_to-other.example.net. CNAME _other.example.net.",
			"sel._domainkey.example.net. CNAME key.example.org.",
		}
		if !slices.Equal(got, want) {
			t.Errorf("AXFR:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
		}
		cancel()
	}
}
