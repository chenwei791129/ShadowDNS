package server

import (
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/miekg/dns"
	"go.uber.org/zap"

	"github.com/chenwei791129/ShadowDNS/internal/config"
)

// buildHosts loads example.com and its backup zone example.net from the given
// records, reusing prev like a reload.
func buildHosts(t *testing.T, dir, root, backup string, flags config.AliasFlags, collapse bool, prev *ServerState) ServerState {
	t.Helper()
	var zones []config.Zone
	// The backup zone is listed first; loading must not depend on the order.
	for _, z := range [][2]string{{"example.net", backup}, {"example.com", root}} {
		path := filepath.Join(dir, z[0])
		if err := os.WriteFile(path, []byte("$TTL 60\n@ IN SOA ns1 admin 1 1 1 1 1\n@ IN NS ns1\n"+z[1]), 0o600); err != nil {
			t.Fatal(err)
		}
		zones = append(zones, config.Zone{Name: z[0], Type: "master", File: path})
	}
	cfg := singleViewConfig(zones)
	cfg.Options.AllowTransfer = []string{"127.0.0.1"}
	st, _, err := BuildState(cfg, config.AliasMap{"example.net.": "example.com."}, flags,
		config.CollapseFlags{"example.com.": collapse}, nil, prev, VerifyModeHash, nil, nil, zap.NewNop())
	if err != nil {
		t.Fatal(err)
	}
	st.Matcher = makeAnyMatcher("default")
	return st
}

func answerOf(resp *dns.Msg) string {
	var got []string
	for _, rr := range resp.Answer {
		got = append(got, strings.Join(strings.Fields(rr.String())[3:], " "))
	}
	return strings.Join(got, ", ")
}

// Address and CNAME records of a backup zone replace the root's at the same name
// if they differ (issue #108).
func TestBackupZone_DifferingHosts(t *testing.T) {
	const root = `@ IN A 192.0.2.1
@ IN AAAA 2001:db8::1
@ IN TXT "root"
www IN CNAME @
cdn IN CNAME a.example.org.
same IN CNAME deep.www
same-ip IN A 192.0.2.7
to-cdn IN CNAME cdn
to-wild IN CNAME x.w
was-cname IN CNAME cdn
was-a IN A 192.0.2.3
was-a IN TXT "root"
* IN A 192.0.2.9
* IN MX 10 mail
*.w IN CNAME a.example.org.
*.v IN A 192.0.2.5
*.v IN AAAA 2001:db8::5
*.c IN A 192.0.2.6
loop1 IN CNAME loop2
loop2 IN CNAME a.example.org.
to-was-a IN CNAME was-a
text IN TXT "root"
to-text IN CNAME text
to-backup IN CNAME cdn.example.net.
`
	const backup = `@ IN A 192.0.2.101
www IN CNAME @
cdn IN CNAME B.example.org.
same IN CNAME deep.www
same-ip IN A 192.0.2.7
to-cdn IN CNAME CDN
to-wild IN CNAME x.w
was-cname IN A 192.0.2.102
was-a IN CNAME cdn
*.w IN CNAME www
*.v IN A 192.0.2.105
*.c IN CNAME cdn
loop1 IN CNAME loop2
loop2 IN CNAME loop1
only-here IN A 192.0.2.103
text IN TXT "backup"
`
	for _, collapse := range []bool{false, true} {
		st := buildHosts(t, t.TempDir(), root, backup, nil, collapse, nil)
		if n := len(st.BackupZones["default"]["example.net."].Records); n != 10 {
			t.Errorf("kept records at %d names, want 10", n)
		}
		udp, tcp, cancel := startTestServer(t, NewServer(st, nil))
		for _, tc := range []struct {
			name                 string
			qtype                uint16
			want, wantIfCollapse string
		}{
			{"example.net.", dns.TypeA, "A 192.0.2.101", ""},
			{"example.net.", dns.TypeAAAA, "", ""}, // not the root's
			{"example.net.", dns.TypeTXT, `TXT "root"`, ""},
			{"example.com.", dns.TypeA, "A 192.0.2.1", ""},
			{"www.example.net.", dns.TypeA, "CNAME example.net., A 192.0.2.101", "A 192.0.2.101"},
			{"www.example.net.", dns.TypeAAAA, "CNAME example.net.", "-"},
			{"cdn.example.net.", dns.TypeA, "CNAME B.example.org.", ""},
			{"cdn.example.net.", dns.TypeCNAME, "CNAME B.example.org.", ""},
			{"to-cdn.example.net.", dns.TypeA, "CNAME cdn.example.net., CNAME B.example.org.", "CNAME B.example.org."},
			{"to-wild.example.net.", dns.TypeA, "CNAME x.w.example.net., CNAME www.example.net., CNAME example.net., A 192.0.2.101", "A 192.0.2.101"},
			{"was-cname.example.net.", dns.TypeA, "A 192.0.2.102", ""},
			{"was-cname.example.net.", dns.TypeCNAME, "", ""},
			{"was-cname.example.net.", dns.TypeMX, "", ""}, // neither the CNAME nor the wildcard
			{"was-a.example.net.", dns.TypeA, "CNAME cdn.example.net., CNAME B.example.org.", "CNAME B.example.org."},
			{"was-a.example.net.", dns.TypeTXT, "CNAME cdn.example.net., CNAME B.example.org.", "CNAME B.example.org."},
			// A chain meets the CNAME that replaces the root's TXT, and a TXT override.
			{"to-was-a.example.net.", dns.TypeTXT, "CNAME was-a.example.net., CNAME cdn.example.net., CNAME B.example.org.", "CNAME B.example.org."},
			{"to-text.example.net.", dns.TypeTXT, `CNAME text.example.net., TXT "backup"`, `TXT "backup"`},
			// The chain ends here, as it does without overrides.
			{"to-backup.example.net.", dns.TypeA, "CNAME cdn.example.net.", ""},
			{"y.w.example.net.", dns.TypeA, "CNAME www.example.net., CNAME example.net., A 192.0.2.101", "A 192.0.2.101"},
			{"y.w.example.net.", dns.TypeCNAME, "CNAME www.example.net.", "-"},
			{"y.v.example.net.", dns.TypeA, "A 192.0.2.105", ""},
			{"y.v.example.net.", dns.TypeAAAA, "", ""},
			{"y.c.example.net.", dns.TypeA, "CNAME cdn.example.net., CNAME B.example.org.", "CNAME B.example.org."},
			{"same-ip.example.net.", dns.TypeA, "A 192.0.2.7", ""},
			{"only-here.example.net.", dns.TypeA, "A 192.0.2.103", ""},
		} {
			want := tc.want
			if collapse && tc.wantIfCollapse != "" {
				want = strings.TrimPrefix(tc.wantIfCollapse, "-")
			}
			resp := query(t, "udp", udp, tc.name, tc.qtype)
			if got := answerOf(resp); got != want || resp.Rcode != dns.RcodeSuccess {
				t.Errorf("collapse=%v %s %s: got %s %q, want %q", collapse, tc.name, dns.TypeToString[tc.qtype], dns.RcodeToString[resp.Rcode], got, want)
			}
		}
		// loop2 is the backup zone's, loop1 is inherited.
		if n := len(query(t, "udp", udp, "loop1.example.net.", dns.TypeA).Answer); n > 8 {
			t.Errorf("collapse=%v: got %d records for a loop", collapse, n)
		}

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
				f := strings.Fields(rr.String())
				if name := strings.TrimSuffix(f[0], "example.net."); slices.Contains([]string{"", "cdn.", "was-cname.", "was-a.", "*.w.", "*.v."}, name) && f[3] != "SOA" && f[3] != "NS" {
					got = append(got, name+" "+strings.Join(f[3:], " "))
				}
			}
		}
		slices.Sort(got)
		want := []string{` A 192.0.2.101`, ` TXT "root"`, "*.v. A 192.0.2.105", "*.w. CNAME www.example.net.", "cdn. CNAME B.example.org.", "was-a. CNAME cdn.example.net.", "was-cname. A 192.0.2.102"}
		if !slices.Equal(got, want) {
			t.Errorf("AXFR:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
		}
		cancel()
	}
}

// Backup-only hosts can share a wildcard answer unless the wildcard depends on them (issue #114).
func TestBackupZone_HostsMissingInRoot(t *testing.T) {
	const root = `@ IN A 192.0.2.1
* IN A 192.0.2.9
nine IN A 192.0.2.9
two IN A 192.0.2.2
ext IN CNAME example.com.cdn.example.org.
*.stop IN TXT "root"
stop IN TXT "root"
*.six IN A 192.0.2.6
*.six IN AAAA 2001:db8::6
text IN TXT "root"
*.pair-a IN CNAME p.pair-b
*.pair-b IN CNAME p.pair-a
`
	const backup = `@ IN A 192.0.2.1
* IN A 192.0.2.9
*.pair-a IN CNAME p.pair-b
*.pair-b IN CNAME p.pair-a
p.pair-a IN A 192.0.2.12
p.pair-b IN A 192.0.2.12
*.own IN CNAME target.own
target.own IN A 192.0.2.13
same.own IN A 192.0.2.13
two IN A 192.0.2.202
same-ip IN A 192.0.2.9
same-chain IN CNAME same-ip
same-end IN CNAME nine
same-wild IN CNAME nothing-here
SAME-CASE IN CNAME Nine
elsewhere IN CNAME media.example.org.
to-elsewhere IN CNAME elsewhere
to-two IN CNAME two
to-ext IN CNAME ext
only4.six IN A 192.0.2.6
below.stop IN A 192.0.2.7
a.other IN A 192.0.2.9
*.other IN A 192.0.2.10
*.same IN A 192.0.2.9
text IN A 192.0.2.11
self IN CNAME self
`
	wantKept := []string{
		"*.other", "*.own", "a.other", "below.stop", "elsewhere", "only4.six",
		"p.pair-a", "p.pair-b", "self", "target.own", "text", "to-elsewhere", "to-ext", "to-two", "two",
	}
	for _, collapse := range []bool{false, true} {
		st := buildHosts(t, t.TempDir(), root, backup, config.AliasFlags{"example.net.": true}, collapse, nil)
		var kept []string
		for owner := range st.BackupZones["default"]["example.net."].Records {
			kept = append(kept, strings.TrimSuffix(owner, ".example.net."))
		}
		slices.Sort(kept)
		if !slices.Equal(kept, wantKept) {
			t.Errorf("kept %v, want %v", kept, wantKept)
		}
		udp, tcp, cancel := startTestServer(t, NewServer(st, nil))
		for name, want := range map[string]string{
			"same-ip": "A 192.0.2.9", "same-chain": "A 192.0.2.9", "same-end": "A 192.0.2.9", "missing": "A 192.0.2.9",
			"elsewhere": "CNAME media.example.org.", "to-elsewhere": "CNAME media.example.org.",
			"to-two": "A 192.0.2.202", "to-ext": "CNAME example.net.cdn.example.org.",
			"below.stop": "A 192.0.2.7", "a.other": "A 192.0.2.9", "b.other": "A 192.0.2.10", "b.same": "A 192.0.2.9",
			"text": "A 192.0.2.11",
			// Not replaced by a wildcard that leads back to them.
			"target.own": "A 192.0.2.13", "same.own": "A 192.0.2.13", "x.own": "A 192.0.2.13",
			"p.pair-a": "A 192.0.2.12", "p.pair-b": "A 192.0.2.12", "x.pair-a": "A 192.0.2.12",
		} {
			got := answerOf(query(t, "udp", udp, name+".example.net.", dns.TypeA))
			if i := strings.LastIndex(got, ", "); i >= 0 {
				got = got[i+2:]
			}
			if got != want {
				t.Errorf("collapse=%v %s A: got %q at the end, want %q", collapse, name, got, want)
			}
		}
		if got := answerOf(query(t, "udp", udp, "only4.six.example.net.", dns.TypeAAAA)); got != "" {
			t.Errorf("AAAA of a host with only an A record: got %q", got)
		}

		req := new(dns.Msg)
		req.SetAxfr("example.net.")
		ch, err := new(dns.Transfer).In(req, tcp)
		if err != nil {
			t.Fatal(err)
		}
		found := false
		for env := range ch {
			if env.Error != nil {
				t.Fatal(env.Error)
			}
			for _, rr := range env.RR {
				found = found || rr.Header().Name == "elsewhere.example.net."
			}
		}
		if !found {
			t.Error("AXFR lacks elsewhere.example.net.")
		}
		cancel()
	}
}

// With rewrite_rdata_labels, a CNAME can equal the root's after the rewrite and still
// lead elsewhere, because the root's is followed before the rewrite.
func TestBackupZone_EqualCNAMELeadsElsewhere(t *testing.T) {
	const root = `* IN CNAME www.example.com.cdn
www.example.com.cdn IN A 192.0.2.1
www.example.net.cdn IN A 192.0.2.2
`
	const backup = `* IN CNAME www.example.net.cdn.example.com.
host IN CNAME www.example.net.cdn.example.com.
`
	st := buildHosts(t, t.TempDir(), root, backup, config.AliasFlags{"example.net.": true}, true, nil)
	udp, _, cancel := startTestServer(t, NewServer(st, nil))
	defer cancel()
	if got, want := answerOf(query(t, "udp", udp, "host.example.net.", dns.TypeA)), "CNAME www.example.net.cdn.example.com."; got != want {
		t.Errorf("host.example.net. A: got %q, want %q", got, want)
	}
}

// Of several CNAMEs at one name, the last one counts, as for queries.
func TestBackupZone_SeveralCNAMEs(t *testing.T) {
	st := buildHosts(t, t.TempDir(), "* IN A 192.0.2.1\n",
		"* IN A 192.0.2.1\npool IN CNAME old\npool IN CNAME new.example.org.\nold IN A 192.0.2.1\nwww IN CNAME pool\n", nil, true, nil)
	udp, _, cancel := startTestServer(t, NewServer(st, nil))
	defer cancel()
	if got, want := answerOf(query(t, "udp", udp, "www.example.net.", dns.TypeA)), "CNAME new.example.org."; got != want {
		t.Errorf("www.example.net. A: got %q, want %q", got, want)
	}
}

// A CNAME from a backup zone can lead into a more specific zone, which has its own
// records. Adding that zone changes where the CNAME leads.
func TestBuildState_BackupComparedWithChildZone(t *testing.T) {
	dir := t.TempDir()
	write := func(name, records string) config.Zone {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte("$TTL 60\n@ IN SOA ns1 admin 1 1 1 1 1\n@ IN NS ns1\n"+records), 0o600); err != nil {
			t.Fatal(err)
		}
		return config.Zone{Name: name, Type: "master", File: path}
	}
	zones := []config.Zone{
		write("example.com", "* IN A 192.0.2.1\nmixed IN TXT x\n"),
		write("example.net", "www IN CNAME api.child\nplain IN A 192.0.2.1\nmixed IN A 192.0.2.1\nmixed IN CNAME v6\nv6 IN AAAA 2001:db8::1\n"),
		write("other.example", ""),
	}
	child := write("child.example.net", "api IN A 192.0.2.2\n")
	aliases := config.AliasMap{"example.net.": "example.com."}
	build := func(zones []config.Zone, prev *ServerState) (ServerState, []string) {
		st, _, err := BuildState(singleViewConfig(zones), maps.Clone(aliases), nil, nil, nil, prev, VerifyModeHash, nil, nil, zap.NewNop())
		if err != nil {
			t.Fatal(err)
		}
		var kept []string
		for owner := range st.BackupZones["default"]["example.net."].Records {
			kept = append(kept, strings.TrimSuffix(owner, ".example.net."))
		}
		slices.Sort(kept)
		return st, kept
	}
	first, kept := build(zones[:2], nil)
	// An address next to a CNAME: the CNAME can lead to the other address family.
	if want := []string{"mixed", "v6"}; !slices.Equal(kept, want) {
		t.Errorf("without the child zone: kept %v, want %v", kept, want)
	}
	unrelated, _ := build(zones, &first)
	if unrelated.BackupZones["default"]["example.net."] != first.BackupZones["default"]["example.net."] {
		t.Error("an unrelated new zone loaded the backup zone again")
	}
	added, kept := build(append(slices.Clone(zones), child), &unrelated)
	if want := []string{"mixed", "v6", "www"}; !slices.Equal(kept, want) {
		t.Errorf("with the child zone: kept %v, want %v", kept, want)
	}
	removed, kept := build(zones, &added)
	if slices.Contains(kept, "www") {
		t.Errorf("after removing the child zone: kept %v", kept)
	}
	// A backup zone of a backup zone is not served, so it changes nothing.
	aliases["child.example.net."] = "example.net."
	nested, kept := build(zones, &removed)
	if slices.Contains(kept, "www") || nested.BackupZones["default"]["example.net."] != removed.BackupZones["default"]["example.net."] {
		t.Errorf("with a nested alias: kept %v, or the backup zone was loaded again", kept)
	}
	// A backup zone without a zone declaration is served too.
	aliases["child.example.net."] = "other.example."
	if _, kept = build(zones, &removed); !slices.Contains(kept, "www") {
		t.Errorf("with a child zone from an alias group: kept %v", kept)
	}
}

// An override elsewhere in the backup zone does not change how a chain is followed.
func TestBackupZone_ChainIndependentOfOtherOverrides(t *testing.T) {
	root := `other IN TXT "root"
*.w IN CNAME www.example.com.cdn
www.example.com.cdn IN A 192.0.2.1
www.example.net.cdn IN A 192.0.2.2
long8 IN A 192.0.2.8
to-wildcard IN CNAME www.example.com.wild
*.wild IN A 192.0.2.3
`
	for i := range 8 {
		root += fmt.Sprintf("long%d IN CNAME long%d\n", i, i+1)
	}
	for _, collapse := range []bool{false, true} {
		var answers []string
		for _, backup := range []string{"", "other IN TXT \"backup\"\n"} {
			st := buildHosts(t, t.TempDir(), root, backup, config.AliasFlags{"example.net.": true}, collapse, nil)
			st.BackupOriginalCase = map[string]string{"example.net.": "Example.NET."}
			udp, _, cancel := startTestServer(t, NewServer(st, nil))
			got := ""
			for _, name := range []string{"long0.example.net.", "long1.example.net.", "to-wildcard.example.net.", "hOsT.w.eXample.net."} {
				for _, rr := range query(t, "udp", udp, name, dns.TypeA).Answer {
					got += rr.String() + "\n"
				}
			}
			answers = append(answers, got)
			cancel()
		}
		if answers[0] != answers[1] || !strings.Contains(answers[0], "192.0.2.1\n") {
			t.Errorf("collapse=%v: without overrides:\n%s\nwith one:\n%s", collapse, answers[0], answers[1])
		}
	}
}

// Which records a backup zone keeps depends on the root zone and on
// rewrite_rdata_labels, so a reload that changes only those must load it again.
func TestBuildState_BackupComparedAgain(t *testing.T) {
	const same, differs = "h IN CNAME example.com.cdn.example.org.\n", "h IN CNAME other.example.org.\n"
	const backup = "h IN CNAME example.net.cdn.example.org.\n"
	dir := t.TempDir()
	on := config.AliasFlags{"example.net.": true}
	kept := func(st ServerState) int { return len(st.BackupZones["default"]["example.net."].Records) }

	first := buildHosts(t, dir, same, backup, on, false, nil)
	if n := kept(first); n != 0 {
		t.Fatalf("kept %d names equal to the root's after the rewrite, want 0", n)
	}
	unchanged := buildHosts(t, dir, same, backup, on, false, &first)
	if unchanged.BackupZones["default"]["example.net."] != first.BackupZones["default"]["example.net."] {
		t.Error("the backup zone was loaded again although nothing changed")
	}
	rootChanged := buildHosts(t, dir, differs, backup, on, false, &unchanged)
	if n := kept(rootChanged); n != 1 {
		t.Errorf("kept %d names after the root changed, want 1", n)
	}
	rootBack := buildHosts(t, dir, same, backup, on, false, &rootChanged)
	if n := kept(rootBack); n != 0 {
		t.Errorf("kept %d names after the root changed back, want 0", n)
	}
	if n := kept(buildHosts(t, dir, same, backup, nil, false, &rootBack)); n != 1 {
		t.Errorf("kept %d names after rewrite_rdata_labels was turned off, want 1", n)
	}
}
