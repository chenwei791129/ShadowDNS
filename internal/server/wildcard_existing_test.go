package server

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/miekg/dns"
	"go.uber.org/zap"

	"github.com/chenwei791129/ShadowDNS/internal/alias"
	"github.com/chenwei791129/ShadowDNS/internal/config"
	"github.com/chenwei791129/ShadowDNS/internal/zone"
)

// A name that exists, with records of another type or only because a name below it
// does, must not get a wildcard answer (RFC 4592, issue #90). BIND 9.18 gives the
// same answers for the root zone.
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
		return zone.Classify(z, config.AliasMap{"example.net.": "example.com."}, zap.NewNop())
	}
	root := load("example.com.", `* IN A 192.0.2.9
host IN TXT "x"
a.ent.w IN A 192.0.2.1
*.w IN A 192.0.2.8
to-host IN CNAME host
to-mail IN CNAME mail
to-nohost IN CNAME nohost
to-wild IN CNAME x.wild
* IN TXT "root"
`)
	// The A record is discarded, so "dropped" and "gone" do not exist.
	backup := load("example.net.", `_dmarc.mail IN TXT "backup"
only IN TXT "backup"
*.wild IN TXT "backup"
gone.dropped IN A 192.0.2.77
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
		{"host.example.net.", dns.RcodeSuccess, ""},
		{"zz.ent.w.example.net.", dns.RcodeNameError, ""},
		{"only.example.net.", dns.RcodeSuccess, ""},
		{"mail.example.net.", dns.RcodeSuccess, ""},
		{"x.mail.example.net.", dns.RcodeNameError, ""},
		{"mail.example.com.", dns.RcodeSuccess, "192.0.2.9"},
		{"dropped.example.net.", dns.RcodeSuccess, "192.0.2.9"},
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

	// A CNAME target that exists without the queried type gets no wildcard either.
	// "mail" exists in the backup zone only.
	for name, answers := range map[string]int{
		"to-host.example.com.": 1, "to-mail.example.com.": 2, "to-nohost.example.com.": 2,
		"to-host.example.net.": 1, "to-mail.example.net.": 1, "to-nohost.example.net.": 2,
	} {
		if resp := query(t, "udp", addr, name, dns.TypeA); len(resp.Answer) != answers {
			t.Errorf("%s A: got %v, want %d records", name, resp.Answer, answers)
		}
	}

	// The backup's closer wildcard hides the root's "*", and following a CNAME uses
	// root records only, so nothing is left to add.
	if resp := query(t, "udp", addr, "to-wild.example.net.", dns.TypeTXT); len(resp.Answer) != 1 {
		t.Errorf("to-wild.example.net. TXT: got %v, want only the CNAME", resp.Answer)
	}

	// The same rule applies when the chain is collapsed.
	for name, answers := range map[string]int{"to-mail": 0, "to-nohost": 1} {
		rrs, nodata, _ := alias.ResolveCNAMEFallbackCollapse(name+".example.net.", dns.TypeA, "example.net.", "example.net.", backup, root, false)
		if len(rrs) != answers || nodata != (answers == 0) {
			t.Errorf("%s collapsed: got %v (nodata=%v), want %d records", name, rrs, nodata, answers)
		}
	}
}
