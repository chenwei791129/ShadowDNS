package server

import (
	"testing"

	"github.com/miekg/dns"

	"github.com/chenwei791129/ShadowDNS/internal/config"
	"github.com/chenwei791129/ShadowDNS/internal/testdns"
	"github.com/chenwei791129/ShadowDNS/internal/zone"
)

// A wildcard that exists only in the backup zone makes the names it covers exist,
// so a missing type is NODATA there and NXDOMAIN elsewhere (issue #89).
func TestWildcardOverride_NegativeAnswers(t *testing.T) {
	root := buildRootZone("example.com.")
	backup := &zone.Zone{Origin: "example.net.", Role: zone.RoleBackupOverride}
	backup.AddRR(testdns.RR(&dns.MX{
		Hdr:        dns.RR_Header{Name: "*.only.example.net.", Rrtype: dns.TypeMX, Class: dns.ClassINET, Ttl: 60},
		Preference: 10, Mx: "mail.example.net.",
	}))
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
		for _, tc := range []struct {
			name    string
			qtype   uint16
			rcode   int
			answers int
		}{
			{"foo.only.example.net.", dns.TypeMX, dns.RcodeSuccess, 1},
			{"foo.only.example.net.", dns.TypeA, dns.RcodeSuccess, 0},
			{"foo.other.example.net.", dns.TypeMX, dns.RcodeNameError, 0},
			{"foo.only.example.com.", dns.TypeMX, dns.RcodeNameError, 0},
		} {
			resp := query(t, "udp", addr, tc.name, tc.qtype)
			if resp.Rcode != tc.rcode || len(resp.Answer) != tc.answers {
				t.Errorf("collapse=%v %s %s: got %s with %d answers, want %s with %d", collapse, tc.name, dns.TypeToString[tc.qtype],
					dns.RcodeToString[resp.Rcode], len(resp.Answer), dns.RcodeToString[tc.rcode], tc.answers)
			}
		}
		cancel()
	}
}
