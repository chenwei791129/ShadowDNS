package main

import (
	"cmp"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
)

// Pruning a backup zone must not take records away from another zone that reads
// the same file (issue #87).
func TestRunPruneBackup_SharedFiles(t *testing.T) {
	const head = "$TTL 60\n@ IN SOA ns1 admin 1 3600 600 86400 60\n@ IN NS ns1\n"
	const shared = "www IN A 192.0.2.1\ntxt IN TXT same\n"
	const withShared = head + "$INCLUDE shared\n"
	view := func(name string, zones ...string) string {
		s := `view "` + name + `" { match-clients { any; };` + "\n"
		for _, z := range zones {
			origin, file, _ := strings.Cut(z, "=")
			s += `zone "` + origin + `" { type master; file "` + file + `"; };` + "\n"
		}
		return s + "};\n"
	}
	// example.net and example.org are backups of example.com.
	viewA := view("a", "example.com=root", "example.net=backup")
	cases := []struct {
		name      string
		namedConf string
		files     map[string]string
		content   string // content of the file "shared", default: shared
		want      string // content of the file "shared" afterwards
		warn      bool
		keep      string // when set, a line the file "backup" must still contain
	}{
		{
			name:      "only the backup zone reads it",
			namedConf: viewA,
			files:     map[string]string{"root": head + shared, "backup": withShared},
			want:      "",
		},
		{
			name:      "root zone includes it",
			namedConf: viewA,
			files:     map[string]string{"root": withShared, "backup": withShared},
			want:      shared, warn: true,
		},
		{
			name:      "root zone includes it through another file and a symlink",
			namedConf: viewA,
			files:     map[string]string{"root": head + "$include \"middle\";\n", "middle": "$INCLUDE link\n", "backup": withShared},
			want:      shared, warn: true,
		},
		{
			name:      "standalone zone in another view includes it",
			namedConf: viewA + view("b", "standalone.example=other"),
			files:     map[string]string{"root": head + shared, "backup": withShared, "other": withShared},
			want:      shared, warn: true,
		},
		{
			// The records match the root in view a but not in view b, where they are
			// overrides.
			name:      "same backup zone in another view with a different root",
			namedConf: viewA + view("b", "example.com=root-b", "example.net=backup-b"),
			files: map[string]string{
				"root": head + shared, "backup": withShared,
				"root-b": head + "txt IN TXT different\nwww IN A 192.0.2.2\n", "backup-b": withShared,
			},
			want: shared, warn: true,
		},
		{
			name:      "another backup zone includes it",
			namedConf: view("a", "example.com=root", "example.net=backup", "example.org=backup-2"),
			files:     map[string]string{"root": head + shared, "backup": withShared, "backup-2": withShared},
			want:      shared, warn: true,
		},
		{
			// Apex NS for one zone, a delegation for the other. Reached by two
			// names, the file is still reported once.
			name:      "NS and TXT shared through a symlink under different origins",
			namedConf: view("a", "example.com=root", "example.net=backup", "example.org=backup-2"),
			files: map[string]string{
				"root":     head + "txt IN TXT ns\ntxt.child IN TXT ns\n",
				"backup":   head + "$INCLUDE shared child\n",
				"backup-2": head + "$INCLUDE link\n",
			},
			content: "@ IN NS ns1.example.com.\ntxt IN TXT ns\n",
			want:    "@ IN NS ns1.example.com.\ntxt IN TXT ns\n", warn: true,
		},
		{
			name:      "generated records extend a record set",
			namedConf: viewA,
			files: map[string]string{
				"root":   head + "h1 IN TXT primary\nwww IN A 192.0.2.1\n",
				"backup": head + "h1 IN TXT primary\n$GENERATE 1-2 h$ TXT extra\n$INCLUDE shared\n",
			},
			want: "txt IN TXT same\n", keep: "h1 IN TXT primary\n",
		},
		{
			name:      "generated records extend the root's record set",
			namedConf: viewA,
			files: map[string]string{
				"root":   head + "h1 IN TXT primary\nwww IN A 192.0.2.1\n$GENERATE 1-2 h$ 60 IN TYPE16 extra\n",
				"backup": head + "h1 IN TXT primary\n$INCLUDE shared\n",
			},
			want: "txt IN TXT same\n", keep: "h1 IN TXT primary\n",
		},
		{
			name:      "generated records of another type change nothing",
			namedConf: viewA,
			files: map[string]string{
				"root":   head + shared + "$GENERATE 1-2 h$ PTR p$ ; not TXT\n",
				"backup": withShared,
			},
			want: "",
		},
		{
			// Without the AAAA record, the shared A record would hide the root's.
			name:      "root zone shares one of two addresses",
			namedConf: viewA,
			files:     map[string]string{"root": withShared + "www IN AAAA 2001:db8::1\n", "backup": withShared + "www IN AAAA 2001:db8::1\n"},
			content:   "www IN A 192.0.2.1\n",
			want:      "www IN A 192.0.2.1\n", warn: true, keep: "www IN AAAA 2001:db8::1\n",
		},
		{
			name:      "root zone reads a file below two origins",
			namedConf: viewA,
			files: map[string]string{
				"root":   head + "$INCLUDE hosts east\n$INCLUDE hosts west\n",
				"hosts":  "www IN A 192.0.2.1\n",
				"backup": withShared,
			},
			content: "www.west IN A 192.0.2.2\n",
			want:    "www.west IN A 192.0.2.2\n",
		},
		{
			// www.west has two addresses in the backup zone, one in the root zone.
			name:      "backup zone reads a file below two origins",
			namedConf: viewA,
			files: map[string]string{
				"root":   head + "www.west IN A 192.0.2.1\nwww.east IN A 192.0.2.2\n",
				"backup": head + "www.west IN A 192.0.2.1\n$INCLUDE shared east\n$INCLUDE shared west\n",
			},
			content: "www IN A 192.0.2.2\nptr IN PTR www\n",
			want:    "www IN A 192.0.2.2\n", warn: true, keep: "www.west IN A 192.0.2.1\n",
		},
		{
			name:      "backup zone reads a file directly and through a symlink",
			namedConf: viewA,
			files: map[string]string{
				"root":   head + "www.west IN A 192.0.2.1\nwww.east IN A 192.0.2.2\n",
				"backup": head + "$INCLUDE shared east\n$INCLUDE link west\n",
			},
			content: "www IN A 192.0.2.2\n",
			want:    "www IN A 192.0.2.2\n", warn: true,
		},
		{
			// site1 TXT ends the search for a wildcard, so only the A record answers.
			name:      "generated records of another type below a wildcard",
			namedConf: viewA,
			files:     map[string]string{"root": head + "* IN A 192.0.2.1\n$GENERATE 1-2 site$ TXT tenant\n", "backup": withShared},
			content:   "www.site1 IN A 192.0.2.1\n",
			want:      "www.site1 IN A 192.0.2.1\n",
		},
		{
			name:      "CNAME into a separate child zone",
			namedConf: view("a", "example.com=root", "example.net=backup", "child.example.net=child"),
			files:     map[string]string{"root": head + "* IN A 192.0.2.1\n", "backup": withShared, "child": head + "api IN A 192.0.2.2\n"},
			content:   "www IN CNAME api.child\n",
			want:      "www IN CNAME api.child\n",
		},
		{
			name:      "generated addresses in the root",
			namedConf: viewA,
			files:     map[string]string{"root": head + "$GENERATE 1-2 h$ A 192.0.2.$\n", "backup": withShared},
			content:   "h1 IN A 192.0.2.99\n",
			want:      "h1 IN A 192.0.2.99\n",
		},
		{
			// The parser cleans the path first, so it opens "shared" here and not
			// "sub/shared", where the symlink leads.
			name:      "root zone includes it as symlink/../shared",
			namedConf: viewA,
			files: map[string]string{
				"root": head + "$INCLUDE DIR/dirlink/../shared\n", "backup": withShared,
				"sub/shared": "other IN A 192.0.2.9\n",
			},
			want: shared, warn: true,
		},
		{
			// Below _domainkey the CNAME is an override; at the top it is not.
			name:      "CNAME shared with a zone that reads it below an underscore origin",
			namedConf: view("a", "example.com=root", "example.net=backup", "example.org=backup-2"),
			files: map[string]string{
				"root":     head + "sel IN CNAME key.example.org.\n",
				"backup":   head + "$INCLUDE shared\n",
				"backup-2": head + "$ORIGIN _domainkey\n$INCLUDE shared\n",
			},
			content: "sel IN CNAME key.example.org.\n",
			want:    "sel IN CNAME key.example.org.\n", warn: true,
		},
		{
			name:      "CNAME shared with a zone that has an underscore name",
			namedConf: view("a", "example.com=root", "example.net=backup", "_domainkey.example.org=backup-2"),
			files:     map[string]string{"root": head + "sel IN CNAME key.example.org.\n", "backup": withShared, "backup-2": withShared},
			content:   "sel IN CNAME key.example.org.\n",
			want:      "sel IN CNAME key.example.org.\n", warn: true,
		},
		{
			name:      "CNAME read twice by one zone, once below an underscore origin",
			namedConf: viewA,
			files:     map[string]string{"root": head + "sel IN CNAME key.example.org.\n", "backup": head + "$INCLUDE shared\n$INCLUDE shared _domainkey\n"},
			content:   "sel IN CNAME key.example.org.\n",
			want:      "sel IN CNAME key.example.org.\n", warn: true,
		},
		{
			// The root matches the first reading only.
			name:      "file read twice by one zone below different origins",
			namedConf: viewA,
			files: map[string]string{
				"root":   head + "txt.foo IN TXT same\nsel._domainkey.foo IN CNAME key.example.org.\n",
				"backup": head + "$INCLUDE shared foo\n$INCLUDE shared bar\n",
			},
			content: "txt IN TXT same\nsel._domainkey IN CNAME key.example.org.\n",
			want:    "txt IN TXT same\nsel._domainkey IN CNAME key.example.org.\n", warn: true,
		},
		{
			// The server sees one TXT RRSet spread over both files, because the
			// include has an origin. It must not be deleted from "backup" only.
			name:      "record set continues in a shared file with its own origin",
			namedConf: viewA,
			files: map[string]string{
				"root":   head + "txt.sub IN TXT other\n$INCLUDE shared sub.example.com.\n",
				"backup": head + "txt.sub IN TXT other\n$INCLUDE shared sub\n",
			},
			want: shared, warn: true, keep: "txt.sub IN TXT other\n",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			write := func(name, content string) string {
				t.Helper()
				path := filepath.Join(dir, name)
				if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
					t.Fatal(err)
				}
				return path
			}
			if err := os.MkdirAll(filepath.Join(dir, "sub/deep"), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink("sub/deep", filepath.Join(dir, "dirlink")); err != nil {
				t.Fatal(err)
			}
			for name, content := range tc.files {
				write(name, strings.ReplaceAll(content, "DIR", dir))
			}
			sharedPath := write("shared", cmp.Or(tc.content, shared))
			if err := os.Symlink("shared", filepath.Join(dir, "link")); err != nil {
				t.Fatal(err)
			}
			namedConf := write("named.conf", `options { directory "`+dir+`"; };`+"\n"+tc.namedConf)
			config := write("shadowdns.yaml", "aliases:\n  example.com:\n    members: [example.net, example.org, _domainkey.example.org]\n")

			core, logs := observer.New(zapcore.WarnLevel)
			if err := runPruneBackup(io.Discard, namedConf, config, true, zap.New(core)); err != nil {
				t.Fatal(err)
			}
			got, err := os.ReadFile(sharedPath)
			if err != nil {
				t.Fatal(err)
			}
			if string(got) != tc.want {
				t.Errorf("shared file:\n%s\nwant:\n%s", got, tc.want)
			}
			wantWarnings := 0
			if tc.warn {
				wantWarnings = 1
			}
			if n := logs.FilterMessageSnippet("other zones also read").Len(); n != wantWarnings {
				t.Errorf("got %d warnings, want %d", n, wantWarnings)
			}
			if got, err := os.ReadFile(filepath.Join(dir, "backup")); err != nil || !strings.Contains(string(got), tc.keep) {
				t.Errorf("backup zone file must keep %q, got %q (%v)", tc.keep, got, err)
			}
		})
	}
}

// Zone paths are resolved while named.conf is loaded. Applying a relative
// directory a second time would miss the zones that share a file.
func TestRunPruneBackup_SharedFileWithRelativeDirectory(t *testing.T) {
	const head = "$TTL 60\n@ IN SOA ns1 admin 1 3600 600 86400 60\n@ IN NS ns1\n"
	const shared = "www IN A 192.0.2.1\n"
	t.Chdir(t.TempDir())
	if err := os.Mkdir("zones", 0o700); err != nil {
		t.Fatal(err)
	}
	for name, content := range map[string]string{
		"zones/root": head, "zones/backup": head + "$INCLUDE shared\n", "zones/other": head + "$INCLUDE shared\n",
		"zones/shared": shared,
		"named.conf": `options { directory "zones"; };
zone "example.com" { type master; file "root"; };
zone "example.net" { type master; file "backup"; };
zone "standalone.example" { type master; file "other"; };
`,
		"shadowdns.yaml": "aliases:\n  example.com:\n    members: [example.net]\n",
	} {
		if err := os.WriteFile(name, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := runPruneBackup(io.Discard, "named.conf", "shadowdns.yaml", true, zap.NewNop()); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile("zones/shared"); err != nil || string(got) != shared {
		t.Errorf("shared file = %q (%v), want it unchanged", got, err)
	}
}

// An override is redundant only if the root gives the same answer without it. The
// server rewrites names in root records but not in overrides.
func TestRunPruneBackup_ComparesRewrittenTargets(t *testing.T) {
	const head = "$TTL 60\n@ IN SOA ns1 admin 1 3600 600 86400 60\n@ IN NS ns1\n"
	for _, tc := range []struct {
		name, options, root, backup string
		kept                        bool
	}{
		{"both name the root's host", "", "sub IN MX 10 mail.example.com.", "sub IN MX 10 mail.example.com.", true},
		{"SRV naming the root's host", "", "_s._tcp IN SRV 1 1 80 srv.example.com.", "_s._tcp IN SRV 1 1 80 srv.example.com.", true},
		{"each names its own host", "", "sub IN MX 10 mail", "sub IN MX 10 mail", false},
		{"third-party host", "", "sub IN MX 10 mail.example.org.", "sub IN MX 10 mail.example.org.", false},
		{"embedded root name", "", "sub IN MX 10 example.com.mail.example.org.", "sub IN MX 10 example.com.mail.example.org.", false},
		{"embedded root name, rewritten", "    rewrite_rdata_labels: true\n", "sub IN MX 10 example.com.mail.example.org.", "sub IN MX 10 example.com.mail.example.org.", true},
		{"CNAME of a _name with its own target", "", "_v IN CNAME root.example.org.", "_v IN CNAME backup.example.org.", true},
		{"CNAME of a _name missing in the root", "", "", "_v IN CNAME backup.example.org.", true},
		{"CNAME of a _name inherited from the root", "", "_v IN CNAME same.example.org.", "_v IN CNAME same.example.org.", false},
		{"CNAME into the backup zone", "", "_a IN CNAME www.example.net.\nwww IN TXT token", "_a IN CNAME www.example.net.", true},
		{"CNAME leading to another override", "", "_a IN CNAME _b", "_a IN CNAME _b\n_b IN CNAME backup.example.org.", true},
		{"CNAME of an ordinary name with its own target", "", "v IN CNAME root.example.org.", "v IN CNAME backup.example.org.", true},
		{"CNAME of an ordinary name inherited from the root", "", "v IN CNAME www", "v IN CNAME www", false},
		{"CNAME of an ordinary name missing in the root", "", "", "v IN CNAME backup.example.org.", true},
		{"CNAME leading where the root's wildcard leads", "", "* IN A 192.0.2.1\nw IN A 192.0.2.1", "v IN CNAME w", false},
		{"CNAME leading elsewhere than the root's wildcard", "", "* IN A 192.0.2.1\nw IN A 192.0.2.2", "v IN CNAME w", true},
		{"wildcard missing in the root", "", "* IN A 192.0.2.1", "*.v IN A 192.0.2.2", true},
		{"different address", "", "v IN A 192.0.2.1", "v IN A 192.0.2.2", true},
		{"address set in another order", "", "v IN A 192.0.2.1\nv IN A 192.0.2.2", "v IN A 192.0.2.2\nv IN A 192.0.2.1", false},
		{"one address less", "", "v IN A 192.0.2.1\nv IN AAAA 2001:db8::1", "v IN A 192.0.2.1", true},
		{"address instead of a CNAME", "", "v IN CNAME www", "v IN A 192.0.2.2", true},
		{"TXT next to a CNAME that hides the root's", "", "sub IN TXT same", "sub IN TXT same\nsub IN CNAME backup.example.org.", true},
		{"TXT next to a generated CNAME", "", "h1 IN TXT same", "h1 IN TXT same\n$GENERATE 1-2 h$ CNAME backup.example.org.", true},
		{"TXT is never rewritten", "", "sub IN TXT mail.example.com.", "sub IN TXT mail.example.com.", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			for name, content := range map[string]string{
				"root": head + tc.root + "\n", "backup": head + tc.backup + "\n",
				"named.conf": `options { directory "` + dir + `"; };
zone "example.com" { type master; file "root"; };
zone "example.net" { type master; file "backup"; };
`,
				"shadowdns.yaml": "aliases:\n  example.com:\n    members: [example.net]\n" + tc.options,
			} {
				if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			if err := runPruneBackup(io.Discard, filepath.Join(dir, "named.conf"), filepath.Join(dir, "shadowdns.yaml"), true, zap.NewNop()); err != nil {
				t.Fatal(err)
			}
			got, err := os.ReadFile(filepath.Join(dir, "backup"))
			if err != nil {
				t.Fatal(err)
			}
			if kept := strings.Contains(string(got), tc.backup); kept != tc.kept {
				t.Errorf("record kept = %v, want %v", kept, tc.kept)
			}
		})
	}
}
