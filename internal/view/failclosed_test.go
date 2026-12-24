package view

import (
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"go.uber.org/zap"

	"github.com/chenwei791129/ShadowDNS/internal/config"
)

// An acl reference that cannot be evaluated must never admit a client that some
// definition of the missing acl would reject, however deeply the reference is
// nested in exclusions (issue #84).
//
// "missing" stands for the undefined acl; "known" contains 192.0.2.1.
func TestResolve_UnevaluableReferenceNeverWidens(t *testing.T) {
	const known, other = "192.0.2.1", "198.51.100.1"
	cases := []struct {
		name, acls, match string
		admitted          []string
	}{
		{"positive", "", "missing; known;", []string{known}},
		{"negated", "", "! missing; any;", nil},
		{"negated after a match", "", "known; ! missing; any;", []string{known}},
		{"inside excluded acl", `acl "blocked" { known; missing; };`, "! blocked; any;", nil},
		{"inside excluded group", "", "! { known; missing; }; any;", nil},
		{"exclusion inside excluded group", "", "! { ! missing; any; }; any;", nil},
		{"matched before the excluded reference", `acl "blocked" { ! known; missing; };`, "! blocked; any;", []string{known}},
		{"excluded acl that can only reject", `acl "nobody" { ! missing; };`, "! nobody; any;", []string{known, other}},
		{"three negations", "", "! { ! { ! missing; any; }; any; }; any;", nil},
		{"same acl used both ways", `acl "a" { known; missing; };`, "a; ! a; any;", []string{known}},
		{"cycle inside excluded acl", `acl "a" { known; b; }; acl "b" { a; };`, "! a; any;", nil},
		{"cycle through an exclusion", `acl "admins" { ! blocked; known; }; acl "blocked" { admins; };`, "! blocked; any;", nil},
		{"view named like the acl it uses", `acl "v" { known; };`, "v;", []string{known}},
		{"negated cycle", `acl "a" { ! a; any; };`, "a;", nil},
		{"excluded empty acl inside excluded group", `acl "empty" { };`, "! { ! empty; any; }; any;", nil},
		{"no broken reference", "", "! { ! known; any; }; any;", []string{known}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "named.conf")
			conf := `acl "known" { 192.0.2.1; };` + "\n" + tc.acls + "\n" +
				`view "v" { match-clients { ` + tc.match + ` }; zone "example.com" { type master; file "/z"; }; };`
			if err := os.WriteFile(path, []byte(conf), 0o600); err != nil {
				t.Fatal(err)
			}
			cfg, err := config.LoadNamedConf(path, zap.NewNop())
			if err != nil {
				t.Fatal(err)
			}
			m := &Matcher{Views: []NamedRuleSet{{Name: "v", Rules: cfg.Views[0].MatchClients}}}
			for _, ip := range []string{known, other} {
				addr := netip.MustParseAddr(ip)
				want := slices.Contains(tc.admitted, ip)
				if got := m.Resolve(addr, addr) == "v"; got != want {
					t.Errorf("%s admitted = %v, want %v", ip, got, want)
				}
			}
		})
	}
}
