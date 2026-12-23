package zone

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"codeberg.org/miekg/dns"
	dnsv1 "github.com/miekg/dns"

	"github.com/chenwei791129/ShadowDNS/internal/testdns"
)

// canonicalWire renders the record in m as text plus its uncompressed wire bytes:
// for some types the text looks the same for different bytes.
func canonicalWire(t *testing.T, m *dnsv1.Msg) string {
	t.Helper()
	wire, err := (&dnsv1.Msg{Answer: m.Answer}).Pack()
	if err != nil {
		t.Fatal(err)
	}
	return fmt.Sprintf("%s %x", m.Answer[0], wire)
}

// TestParseFileMatchesV1 loads zone file idioms that BIND accepts with ParseFile
// and with the independent library's parser, and compares the records after a
// trip over the wire, so that a parsed-but-misencoded record counts as different.
func TestParseFileMatchesV1(t *testing.T) {
	const soa = "@ IN SOA ns1 admin 1 2h 15m 1w 5m\n"
	for name, content := range map[string]string{
		"lower-case class and types": "$TTL 60\n@ in soa ns1 admin 1 2 3 4 5\nwww in a 192.0.2.1\nx In aaaa 2001:db8::1\nm 30 in mx 5 Mail\nn in 40 txt x\n",
		"TTL units":                  "$TTL 1h30m\n" + soa + "a 1D A 192.0.2.1\nb 2w3d4h5m6s A 192.0.2.2\nc 1H IN A 192.0.2.3\nd IN 1h A 192.0.2.4\n",
		"implicit TTL and owner":     soa + "\tIN NS ns1\n\tNS ns2\na 5 A 192.0.2.1\n  A 192.0.2.2\n  TXT t\n",
		"multi-line":                 "$TTL 60\n@ IN SOA ns1 admin (\n 1 ; serial\n 2 3 ; more\n 4\n 5 )\nt TXT ( \"a\"\n \"b;c\" ; comment\n d )\n",
		"CRLF":                       strings.ReplaceAll("$TTL 60\n"+soa+"a A 192.0.2.1\nt TXT \"x\"\n", "\n", "\r\n"),
		"no final newline":           "$TTL 60\n" + soa + "a A 192.0.2.1",
		"comments and blanks":        "; c\n\n$TTL 60 ; c\n" + soa + "a\tA\t192.0.2.1;c\n   \n",
		"TXT escapes": "$TTL 60\n" + soa + `a TXT "q\"q" "b\\b" "\001\200\255" un\;quoted "semi;colon" "tab	in"` + "\n" + `b TXT "" ""` + "\n" + `c TXT "\e\x"` + "\n" +
			"long TXT \"" + strings.Repeat("0123456789", 60) + "\"\n",
		"CAA and URI escapes": "$TTL 60\n" + soa + `a CAA 0 issue "ca.example\; validationmethods=dns-01"` + "\n" + `b CAA 128 iodef "mailto:\"x\"@e\065"` + "\n" + `c URI 1 2 "http://e/\"q\"\;\\\010"` + "\n" + `d CAA 0 issue ";"` + "\n",
		"octet strings":       "$TTL 60\n" + soa + `a HINFO "i\"386" "Li\;nux\001"` + "\n" + `b NAPTR 1 2 "u" "E2U+sip" "!^\\+(.*)$!sip:\\1@e!" .` + "\n" + `c SPF "v=spf1 \"x\""` + "\n" + "d X25 311061700956\n" + "e ISDN \"150862028003217\" \"004\"\n",
		"service bindings":    "$TTL 60\n" + soa + `a HTTPS 1 . port=8443 alpn="h2,h3" ipv4hint=192.0.2.1,192.0.2.2` + "\n" + `b SVCB 1 t alpn="a\\,b,c" key667="x\"y\001z" no-default-alpn mandatory=port,alpn port=1` + "\n" + `c HTTPS 0 t` + "\n" + `d HTTPS 1 t ech="AEj+DQBE" ipv6hint=2001:db8::1` + "\n",
		"escaped names":       "$TTL 60\n" + `@ SOA ns1 host\.master 1 2 3 4 5` + "\n" + `a\.b A 192.0.2.1` + "\n" + `c CNAME a\.b` + "\n" + `sp\032c A 192.0.2.2` + "\n" + `q\@r MX 1 x\.y` + "\n" + `* CNAME c` + "\n",
		"origin changes":      "$TTL 60\n" + soa + "$ORIGIN sub\na A 192.0.2.1\n@ TXT x\n$ORIGIN example.com.\nb CNAME a.sub\n",
		"generate escapes":    "$TTL 60\n" + soa + `$GENERATE 1-2 h$ TXT "cost \$5 $"` + "\n",
		"generate":            "$TTL 60\n" + soa + "$GENERATE 1-3 h$ A 192.0.2.$\n$GENERATE 0-4/2 p${10,3,d} CNAME h$\n",
		"unknown types":       "$TTL 60\n" + soa + "a TYPE65400 \\# 3 010203\nb CLASS1 TYPE1 \\# 4 C0000201\nc A \\# 4 C0000202\n",
		"DNSSEC":              "$TTL 60\n" + soa + "a DNSKEY 256 3 8 AwEAAcw5\na DS 1 8 2 ( ABCDEF0123456789ABCDEF0123456789\n ABCDEF0123456789ABCDEF0123456789 )\nn NSEC o A TXT TYPE65400\ns RRSIG A 8 2 60 20300101000000 20200101000000 1 example.com. AQID\nh NSEC3 1 0 5 ab CK0POJMG874LJREF7EFN8430QVIT8BSM A\nh NSEC3PARAM 1 0 5 -\n",
		"other types":         "$TTL 60\n" + soa + "a SSHFP 1 1 ABCD\nb TLSA 3 1 1 AB CD\nc LOC 51 30 12.748 N 0 7 39.611 W 10m 20m 30m 40m\nd CERT PGP 0 0 AQID\ne SMIMEA 3 1 1 ABCD\nf OPENPGPKEY AQID\ng CSYNC 66 3 A NS\ni CDS 1 8 2 ABCD\nj ZONEMD 1 1 1 ABCD\nk EUI48 00-00-5e-00-53-2a\nl NID 10 0014:4fff:ff20:ee64\nm L32 10 192.0.2.0\no LP 10 l\np HIP 2 200100107B1A74DF365639CC39F1D578 AQID r\nq DHCID AAIB\n",
		"duplicates by case":  "$TTL 60\n" + soa + "a CNAME App\na CNAME app\nm MX 1 X\nm MX 1 x\nn NS ns1\nn NS NS1\nt TXT X\nt TXT x\nA A 192.0.2.1\na A 192.0.2.1\n",
	} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "zone")
			if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
				t.Fatal(err)
			}

			zp := dnsv1.NewZoneParser(strings.NewReader(content), "example.com.", path)
			zp.SetDefaultTTL(0)
			var stored []dnsv1.RR
			for rr, ok := zp.Next(); ok; rr, ok = zp.Next() {
				if !slices.ContainsFunc(stored, func(s dnsv1.RR) bool { return dnsv1.IsDuplicate(s, rr) }) {
					stored = append(stored, rr)
				}
			}
			if err := zp.Err(); err != nil {
				t.Fatalf("fixture rejected by the independent parser: %v", err)
			}
			var want []string
			for _, rr := range stored {
				m := &dnsv1.Msg{Answer: []dnsv1.RR{rr}}
				wire, err := m.Pack()
				if err != nil {
					t.Fatalf("%v: %v", rr, err)
				}
				if err := m.Unpack(wire); err != nil {
					t.Fatalf("%v: %v", rr, err)
				}
				want = append(want, canonicalWire(t, m))
			}

			z, err := ParseFile(path, "example.com.", nil)
			if err != nil {
				t.Fatal(err)
			}
			var got []string
			for _, s := range z.Records {
				s.Each(func(_ uint16, rrs []dns.RR) {
					for _, rr := range rrs {
						m, _, err := testdns.Response(&dns.Msg{Answer: []dns.RR{rr}})
						if err != nil {
							t.Errorf("%v: %v", rr, err)
							continue
						}
						got = append(got, canonicalWire(t, m))
					}
				})
			}
			slices.Sort(got)
			slices.Sort(want)
			if !slices.Equal(got, want) {
				t.Errorf("records differ\ngot  %s\nwant %s", strings.Join(got, "\n     "), strings.Join(want, "\n     "))
			}
		})
	}
}

// TestParseFile_IncludeOriginAndOwnerlessFirstRecord covers include details that
// need two files: an origin argument, and an included file whose first record has
// no owner, which is skipped, not fatal.
func TestParseFile_IncludeOriginAndOwnerlessFirstRecord(t *testing.T) {
	dir := t.TempDir()
	for name, content := range map[string]string{
		"main":  "$TTL 60\n@ IN SOA ns1 admin 1 2 3 4 5\n$INCLUDE inner in.example.com.\n$INCLUDE blank\nz A 192.0.2.3\n",
		"inner": "a A 192.0.2.1\n",
		"blank": "; comment\n\tIN NS ns1\nb A 192.0.2.2\n",
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	z, err := ParseFile(filepath.Join(dir, "main"), "example.com.", nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, owner := range []string{"a.in.example.com.", "b.example.com.", "z.example.com."} {
		if len(z.Lookup(owner, dns.TypeA)) != 1 {
			t.Errorf("%s not loaded", owner)
		}
	}
	if _, ok := z.Records["."]; ok || len(z.Lookup("example.com.", dns.TypeNS)) != 0 {
		t.Error("the record without an owner was stored")
	}
}

// TestParseFile_EscapedFinalDotRejected: loaded as is, such a name could not be
// packed and queries for it would time out.
func TestParseFile_EscapedFinalDotRejected(t *testing.T) {
	for _, line := range []string{`foo\. A 192.0.2.1`, `x CNAME foo\.`} {
		path := filepath.Join(t.TempDir(), "zone")
		if err := os.WriteFile(path, []byte("$TTL 60\n@ IN SOA ns1 admin 1 2 3 4 5\n"+line+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := ParseFile(path, "example.com.", nil); err == nil || !strings.Contains(err.Error(), "escaped dot") {
			t.Errorf("%s: err = %v, want an escaped dot error", line, err)
		}
	}
}

// TestParseFile_KeywordOriginRejected: the parser would misread these origins, and
// for $INCLUDE silently keep the current one.
func TestParseFile_KeywordOriginRejected(t *testing.T) {
	for _, line := range []string{"$ORIGIN in", "$origin CH ; comment", "$INCLUDE other in", "$ORIGIN wallet"} {
		path := filepath.Join(t.TempDir(), "zone")
		if err := os.WriteFile(path, []byte("$TTL 60\n@ IN SOA ns1 admin 1 2 3 4 5\n"+line+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := ParseFile(path, "example.com.", nil); err == nil || !strings.Contains(err.Error(), "line 3: origin") {
			t.Errorf("%s: err = %v, want an error naming line 3", line, err)
		}
	}
}
