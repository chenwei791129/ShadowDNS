package server

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/miekg/dns"
	"go.uber.org/zap"

	"github.com/chenwei791129/ShadowDNS/internal/config"
	"github.com/chenwei791129/ShadowDNS/internal/ephemeral"
)

// An answer that ends in a CNAME to a name without an answer carries the zone's SOA,
// and NXDOMAIN if that name does not exist (issue #98). If a client could still get
// an answer for the target, the reply must not claim that there is none.
func TestCNAME_TargetWithoutAnswer(t *testing.T) {
	const rootRecords = `v6 IN AAAA 2001:db8::1
to-v6 IN CNAME v6
to-none IN CNAME none
twice IN CNAME to-none
to-ent IN CNAME b.ent
x.b.ent IN A 192.0.2.1
*.w IN CNAME none
*.t IN TXT "text"
to-wildcard IN CNAME q.t
external IN CNAME none.other.example.
self IN CNAME self
sub IN NS ns.sub
ns.sub IN A 192.0.2.9
to-delegated IN CNAME www.sub
to-child IN CNAME www.child
long0 IN CNAME long1
long1 IN CNAME long2
long2 IN CNAME long3
long3 IN CNAME long4
long4 IN CNAME long5
long5 IN CNAME long6
long6 IN CNAME long7
long7 IN CNAME long8
long8 IN A 192.0.2.8
to-acme IN CNAME acme
through-acme IN CNAME id.token
*.token IN CNAME none
to-own-ent IN CNAME own-ent
`
	const childRecords = "www IN A 192.0.2.3\n"
	dir := t.TempDir()
	var zones []config.Zone
	for name, records := range map[string]string{
		"example.com": rootRecords,
		// Exercise backup resolution both with and without overrides.
		"example.net":       "v6 IN TXT \"override\"\n_own IN CNAME none\n_x.own-ent IN TXT \"override\"\n",
		"example.org":       "",
		"child.example.com": childRecords,
		"child.example.net": childRecords,
		"child.example.org": childRecords,
	} {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte("$TTL 300\n@ IN SOA ns1 admin 1 1 1 1 60\n@ IN NS ns1\n"+records), 0o600); err != nil {
			t.Fatal(err)
		}
		zones = append(zones, config.Zone{Name: name, Type: "master", File: path})
	}
	st, _, err := BuildState(singleViewConfig(zones), config.AliasMap{"example.net.": "example.com.", "example.org.": "example.com."},
		nil, nil, nil, nil, VerifyModeHash, nil, nil, zap.NewNop())
	if err != nil {
		t.Fatal(err)
	}
	srv := NewServer(st, nil)
	srv.EphemeralStore = ephemeral.NewStore()
	origins := []string{"example.com.", "example.net.", "example.org."}
	for _, zone := range origins {
		srv.EphemeralStore.Put("acme."+zone, "token", 3600)
		srv.EphemeralStore.Put("id.token."+zone, "token", 3600)
	}
	addr, _, cancel := startTestServer(t, srv)
	defer cancel()

	for _, zone := range origins {
		for _, tc := range []struct {
			name    string
			qtype   uint16
			answers int
			rcode   int
			soa     bool
		}{
			{"to-v6", dns.TypeA, 1, dns.RcodeSuccess, true},
			{"to-v6", dns.TypeAAAA, 2, dns.RcodeSuccess, false},
			{"to-none", dns.TypeA, 1, dns.RcodeNameError, true},
			{"to-none", dns.TypeCNAME, 1, dns.RcodeSuccess, false},
			{"twice", dns.TypeA, 2, dns.RcodeNameError, true},
			{"to-ent", dns.TypeA, 1, dns.RcodeSuccess, true},
			{"b.ent", dns.TypeA, 0, dns.RcodeSuccess, true},
			{"q.w", dns.TypeA, 1, dns.RcodeNameError, true},
			{"to-wildcard", dns.TypeA, 1, dns.RcodeSuccess, true},
			{"external", dns.TypeA, 1, dns.RcodeSuccess, false},
			{"self", dns.TypeA, 8, dns.RcodeSuccess, false},
			{"to-delegated", dns.TypeA, 1, dns.RcodeSuccess, false},
			{"to-child", dns.TypeA, 1, dns.RcodeSuccess, false},
			{"long0", dns.TypeA, 8, dns.RcodeSuccess, false},
			{"to-acme", dns.TypeTXT, 1, dns.RcodeSuccess, false},
			// A client that follows the chain itself gets the ephemeral record.
			{"through-acme", dns.TypeTXT, 2, dns.RcodeSuccess, false},
			{"through-acme", dns.TypeA, 2, dns.RcodeNameError, true},
			{"to-acme", dns.TypeA, 1, dns.RcodeNameError, true},
		} {
			resp := query(t, "udp", addr, tc.name+"."+zone, tc.qtype)
			ok := len(resp.Answer) == tc.answers && resp.Rcode == tc.rcode
			if tc.soa {
				ok = ok && len(resp.Ns) == 1 && resp.Ns[0].Header().Rrtype == dns.TypeSOA &&
					resp.Ns[0].Header().Name == zone && resp.Ns[0].Header().Ttl == 60
			} else {
				ok = ok && len(resp.Ns) == 0
			}
			if !ok {
				t.Errorf("%s.%s %s: got %s, %d answers, authority %v; want %s, %d answers, SOA %v", tc.name, zone, dns.TypeToString[tc.qtype],
					dns.RcodeToString[resp.Rcode], len(resp.Answer), resp.Ns, dns.RcodeToString[tc.rcode], tc.answers, tc.soa)
			}
		}
	}
	// Only a record of the backup zone makes own-ent exist.
	for name, rcode := range map[string]int{
		"own-ent.example.net.": dns.RcodeSuccess, "to-own-ent.example.net.": dns.RcodeSuccess, "to-own-ent.example.org.": dns.RcodeNameError,
	} {
		if resp := query(t, "udp", addr, name, dns.TypeA); resp.Rcode != rcode || len(resp.Ns) != 1 {
			t.Errorf("%s: got %s, authority %v; want %s and the SOA", name, dns.RcodeToString[resp.Rcode], resp.Ns, dns.RcodeToString[rcode])
		}
	}
	if resp := query(t, "udp", addr, "_own.example.net.", dns.TypeA); resp.Rcode != dns.RcodeNameError || len(resp.Ns) != 1 {
		t.Errorf("CNAME override to a missing name: got %s, authority %v", dns.RcodeToString[resp.Rcode], resp.Ns)
	}
}
