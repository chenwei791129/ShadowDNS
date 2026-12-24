package server

import (
	"testing"

	"github.com/chenwei791129/ShadowDNS/internal/config"
	"github.com/chenwei791129/ShadowDNS/internal/zone"
	"github.com/miekg/dns"
)

// newLegacyRootServer is newCollapseRootServer without collapse_cname_chain,
// so the CNAME fallback in handler.go answers the query.
func newLegacyRootServer(t *testing.T, rrs ...dns.RR) (string, func()) {
	t.Helper()
	rootZ := buildRootZone("example.com.", rrs...)
	srv := NewServer(ServerState{
		Matcher:     makeAnyMatcher("default"),
		ZoneOrigins: map[string][]string{"default": {"example.com."}},
		RootZones:   map[string]map[string]*zone.Zone{"default": {"example.com.": rootZ}},
		BackupZones: map[string]map[string]*zone.Zone{},
		Aliases:     config.AliasMap{},
	}, nil)
	udpAddr, _, cancel := startTestServer(t, srv)
	return udpAddr, cancel
}

// In-zone CNAME chain whose last target has no record of the queried type.
// Expect the CNAME kept, the zone SOA in authority, and NOERROR.
func TestCNAMENegative_TargetExistsWithoutQtypeHasSOA(t *testing.T) {
	udpAddr, cancel := newLegacyRootServer(t,
		makeCNAMERecord("www.example.com.", "lb.example.com.", 300),
		makeAAAARecord("lb.example.com.", "2001:db8::1", 60),
	)
	defer cancel()

	resp := query(t, "udp", udpAddr, "www.example.com.", dns.TypeA)
	if resp.Rcode != dns.RcodeSuccess {
		t.Fatalf("rcode = %s, want NOERROR", dns.RcodeToString[resp.Rcode])
	}
	if len(resp.Answer) != 1 {
		t.Fatalf("answers = %d, want the CNAME only: %v", len(resp.Answer), resp.Answer)
	}
	if _, ok := resp.Answer[0].(*dns.CNAME); !ok {
		t.Fatalf("Answer[0] = %T, want *dns.CNAME", resp.Answer[0])
	}
	if len(resp.Ns) != 1 {
		t.Fatalf("authority = %d records, want 1 SOA", len(resp.Ns))
	}
	if _, ok := resp.Ns[0].(*dns.SOA); !ok {
		t.Errorf("authority[0] = %T, want *dns.SOA", resp.Ns[0])
	}
}

// In-zone CNAME whose target does not exist at all. Expect NXDOMAIN with
// the CNAME kept and the SOA in authority.
func TestCNAMENegative_MissingTargetIsNXDOMAINWithSOA(t *testing.T) {
	udpAddr, cancel := newLegacyRootServer(t,
		makeCNAMERecord("www.example.com.", "gone.example.com.", 300),
	)
	defer cancel()

	resp := query(t, "udp", udpAddr, "www.example.com.", dns.TypeA)
	if resp.Rcode != dns.RcodeNameError {
		t.Fatalf("rcode = %s, want NXDOMAIN", dns.RcodeToString[resp.Rcode])
	}
	if len(resp.Answer) != 1 {
		t.Fatalf("answers = %d, want the CNAME: %v", len(resp.Answer), resp.Answer)
	}
	if len(resp.Ns) != 1 {
		t.Fatalf("authority = %d records, want 1 SOA", len(resp.Ns))
	}
	if _, ok := resp.Ns[0].(*dns.SOA); !ok {
		t.Errorf("authority[0] = %T, want *dns.SOA", resp.Ns[0])
	}
}
