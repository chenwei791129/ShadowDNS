package view

import (
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"go.uber.org/zap"

	"github.com/chenwei791129/ShadowDNS/internal/config"
)

// Address match lists must admit the same clients as BIND (issue #102). The
// expected values were observed with BIND 9.18.
func TestResolve_AddressMatchListsLikeBIND(t *testing.T) {
	const (
		one     = "192.0.2.1"
		two     = "192.0.2.2"
		nobody  = ""
		all     = one + " " + two
		aclOne  = `acl "a" { 192.0.2.1; };`
		aclNone = `acl "n" { none; };`
	)
	for _, tc := range []struct{ acls, match, admitted string }{
		{"", "none;", nobody},
		{"", "none; 192.0.2.1;", nobody},
		{"", "192.0.2.1; none; 192.0.2.2;", one},
		{"", "none; any;", nobody},
		{"", `"none"; any;`, nobody},
		{"", "! none;", all},
		{"", "! any; 192.0.2.1;", nobody},
		{"", "{ none; }; any;", all},
		{"", "! { none; }; any;", all},
		{"", "{ none; 192.0.2.1; }; any;", all},
		{aclNone, "n; any;", all},
		{aclNone, "! n; any;", all},

		{"", "{ }; any;", all},
		{"", "! { }; any;", all},
		{`acl "e" { };`, "! e; any;", all},
		{`acl "e" { };`, "! { ! e; any; }; any;", nobody},

		{"", "{ ! 192.0.2.1; }; any;", all},
		{"", "! { ! 192.0.2.1; any; }; any;", one},
		{"", "{ ! { 192.0.2.1; }; any; };", two},
		{aclOne, "! a; any;", two},
		{aclOne + `acl "b" { ! a; any; };`, "! b; any;", one},
		{aclOne + `acl "b" { ! a; any; };`, "b;", two},
	} {
		t.Run(tc.acls+tc.match, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "named.conf")
			conf := tc.acls + "\n" + `view "v" { match-clients { ` + tc.match + ` }; zone "example.com" { type master; file "/z"; }; };`
			if err := os.WriteFile(path, []byte(conf), 0o600); err != nil {
				t.Fatal(err)
			}
			cfg, err := config.LoadNamedConf(path, zap.NewNop())
			if err != nil {
				t.Fatal(err)
			}
			m := &Matcher{Views: []NamedRuleSet{{Name: "v", Rules: cfg.Views[0].MatchClients}}}
			var admitted []string
			for _, ip := range []string{one, two} {
				if addr := netip.MustParseAddr(ip); m.Resolve(addr, addr) == "v" {
					admitted = append(admitted, ip)
				}
			}
			if got := strings.Join(admitted, " "); got != tc.admitted {
				t.Errorf("admits %q, want %q", got, tc.admitted)
			}
		})
	}
}
