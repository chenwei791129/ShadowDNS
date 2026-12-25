package alias

import (
	"os"
	"path/filepath"
	"testing"

	"codeberg.org/miekg/dns"
	"go.uber.org/zap"

	"github.com/chenwei791129/ShadowDNS/internal/config"
	"github.com/chenwei791129/ShadowDNS/internal/zone"
)

// A wildcard override must answer queries, because zone transfers contain it
// (issue #89). Both the plain and the collapsing resolver are covered.
func TestResolveWildcard_Override(t *testing.T) {
	load := func(origin, records string) *zone.Zone {
		t.Helper()
		path := filepath.Join(t.TempDir(), "zone")
		if err := os.WriteFile(path, []byte("$TTL 60\n@ IN SOA ns1 admin 1 1 1 1 1\n"+records), 0o600); err != nil {
			t.Fatal(err)
		}
		z, err := zone.ParseFile(path, origin, nil)
		if err != nil {
			t.Fatal(err)
		}
		return zone.Classify(z, config.AliasMap{"example.net.": "example.com."}, nil, zap.NewNop())
	}
	root := load("example.com.", `* IN TXT "root"
* IN A 192.0.2.1
*.plain IN TXT "root plain"
*.cname IN CNAME target
target IN TXT "root target"
`)
	backup := load("example.net.", `* IN TXT "backup"
*.cname IN TXT "backup cname"
*.only IN MX 10 mail
`)

	cases := []struct {
		name  string
		qtype uint16
		rdata string // "" for no records
		owner string // rate-limit account
	}{
		{"Foo.example.net.", dns.TypeTXT, `"backup"`, "*.example.net."},
		{"a.b.example.net.", dns.TypeTXT, `"backup"`, "*.example.net."},
		{"foo.example.net.", dns.TypeA, "192.0.2.1", "*.example.com."},
		{"foo.plain.example.net.", dns.TypeTXT, `"root plain"`, "*.plain.example.com."},
		{"foo.cname.example.net.", dns.TypeTXT, `"backup cname"`, "*.cname.example.net."},
		{"foo.only.example.net.", dns.TypeMX, "10 mail.example.net.", "*.only.example.net."},
		// The closer wildcard exists only in the backup zone and has no TXT.
		{"foo.only.example.net.", dns.TypeTXT, "", ""},
	}
	for _, tc := range cases {
		check := func(resolver string, rrs []dns.RR, owner string) {
			t.Helper()
			if tc.rdata == "" {
				if len(rrs) != 0 {
					t.Errorf("%s %s %s: got %v, want no records", resolver, tc.name, dns.TypeToString[tc.qtype], rrs)
				}
				return
			}
			if len(rrs) != 1 || rrs[0].Data().String() != tc.rdata || rrs[0].Header().Name != tc.name || owner != tc.owner {
				t.Errorf("%s %s %s: got %v (owner %q), want %s (owner %q)", resolver, tc.name, dns.TypeToString[tc.qtype], rrs, owner, tc.rdata, tc.owner)
			}
		}
		rrs, owner, _ := ResolveWildcard(tc.name, tc.qtype, "example.net.", "example.net.", backup, root, false)
		check("plain", rrs, owner)
		rrs, _, owner, _ = ResolveWildcardCollapse(tc.name, tc.qtype, "example.net.", "example.net.", backup, root, false)
		check("collapse", rrs, owner)
	}

	rrs := backup.Lookup("*.example.net.", dns.TypeTXT)
	if len(rrs) != 1 || rrs[0].Header().Name != "*.example.net." {
		t.Errorf("stored wildcard TXT after answering: got %v, want one record at *.example.net.", rrs)
	}
}
