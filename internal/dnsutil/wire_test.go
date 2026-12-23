package dnsutil_test

import (
	"math/rand/v2"
	"reflect"
	"strings"
	"testing"

	"codeberg.org/miekg/dns"
	"codeberg.org/miekg/dns/rdata"
	dnsv1 "github.com/miekg/dns"

	"github.com/chenwei791129/ShadowDNS/internal/dnsutil"
	"github.com/chenwei791129/ShadowDNS/internal/testdns"
)

// randomName returns a valid name in the independent library's presentation form
// whose labels hold arbitrary bytes, biased towards the special ones.
func randomName(t *testing.T, r *rand.Rand) string {
	t.Helper()
	var wire []byte
	for range 1 + r.IntN(4) {
		n := 1 + r.IntN(8)
		wire = append(wire, byte(n))
		for range n {
			if r.IntN(2) == 0 {
				wire = append(wire, `.\ @"();'`[r.IntN(9)])
			} else {
				wire = append(wire, byte(r.IntN(256)))
			}
		}
	}
	name, _, err := dnsv1.UnpackDomainName(append(wire, 0), 0)
	if err != nil {
		t.Fatal(err)
	}
	return name
}

// TestEscapedNamesMatchV1 checks both directions of the wire boundary against the
// independent library: the decoded question name, and the names of a response
// whose owner, target and SOA names all need escaping.
func TestEscapedNamesMatchV1(t *testing.T) {
	r := rand.New(rand.NewPCG(1, 2))
	for range 2000 {
		q, a, b := randomName(t, r), randomName(t, r), randomName(t, r)

		query := new(dnsv1.Msg)
		query.SetQuestion(q, dnsv1.TypeA)
		req := testdns.Request(query)
		if got := req.Question[0].Header().Name; got != q {
			t.Fatalf("question = %q, want %q", got, q)
		}

		want := new(dnsv1.Msg)
		want.SetReply(query)
		want.Answer = []dnsv1.RR{
			&dnsv1.CNAME{Hdr: dnsv1.RR_Header{Name: q, Rrtype: dnsv1.TypeCNAME, Class: dnsv1.ClassINET, Ttl: 5}, Target: a},
			&dnsv1.TXT{Hdr: dnsv1.RR_Header{Name: a, Rrtype: dnsv1.TypeTXT, Class: dnsv1.ClassINET, Ttl: 5}, Txt: []string{`\\.\001\002`}},
		}
		want.Ns = []dnsv1.RR{&dnsv1.SOA{Hdr: dnsv1.RR_Header{Name: b, Rrtype: dnsv1.TypeSOA, Class: dnsv1.ClassINET, Ttl: 5}, Ns: a, Mbox: b, Serial: 1}}

		m := dnsutil.Reply(req, dns.RcodeSuccess)
		m.Answer = []dns.RR{
			&dns.CNAME{Hdr: dns.Header{Name: q, Class: dns.ClassINET, TTL: 5}, CNAME: rdata.CNAME{Target: a}},
			&dns.TXT{Hdr: dns.Header{Name: a, Class: dns.ClassINET, TTL: 5}, TXT: rdata.TXT{Txt: []string{`\\.\001\002`}}},
		}
		soa := new(dns.SOA)
		soa.Hdr = dns.Header{Name: b, Class: dns.ClassINET, TTL: 5}
		soa.Ns, soa.Mbox, soa.Serial = a, b, 1
		m.Ns = []dns.RR{soa}

		got, _, err := testdns.Response(m)
		if err != nil {
			t.Fatalf("q=%q a=%q b=%q: %v", q, a, b, err)
		}
		got.Compress = want.Compress
		if got.String() != want.String() {
			t.Fatalf("response differs\ngot  %v\nwant %v", got, want)
		}
		if soa.Ns != a || m.Question[0].Header().Name != q {
			t.Fatal("PackMsg changed the message's names")
		}
	}
}

// TestNormalizeNameMatchesV1 feeds raw text, as the DoH JSON name parameter does.
func TestNormalizeNameMatchesV1(t *testing.T) {
	r := rand.New(rand.NewPCG(3, 4))
	names := []string{"", ".", "..", "a..b", ".a", "a", "a.", `a\.`, `a\`, `a\\.`, `x\.a.example.com`, "Mixed.Case.",
		"a\nb.", `a\065b.`, strings.Repeat("a", 63) + ".", strings.Repeat("a", 64) + ".",
		strings.Repeat(strings.Repeat("a", 49)+".", 5), strings.Repeat(strings.Repeat("a", 50)+".", 5)}
	for range 20000 {
		b := make([]byte, 1+r.IntN(12))
		for i := range b {
			b[i] = `ab.\01 `[r.IntN(7)]
		}
		names = append(names, string(b))
	}
	for _, name := range names {
		fqdn := dnsv1.Fqdn(name)
		if got := dnsutil.Fqdn(name); got != fqdn {
			t.Fatalf("Fqdn(%q) = %q, want %q", name, got, fqdn)
		}
		want, wantOK := "", false
		var wire [256]byte
		if _, ok := dnsv1.IsDomainName(fqdn); ok && name != "" {
			if off, err := dnsv1.PackDomainName(fqdn, wire[:], 0, nil, false); err == nil {
				want, _, err = dnsv1.UnpackDomainName(wire[:off], 0)
				wantOK = err == nil
			}
		}
		if name == "" {
			continue // rejected by the caller before normalization
		}
		got, ok := dnsutil.NormalizeName(name)
		if ok != wantOK || got != want {
			t.Fatalf("NormalizeName(%q) = %q, %v; want %q, %v", name, got, ok, want, wantOK)
		}
	}
}

func TestNextLabelMatchesV1(t *testing.T) {
	r := rand.New(rand.NewPCG(5, 6))
	for range 5000 {
		name := randomName(t, r)
		for off, end := 0, false; !end; {
			wantOff, wantEnd := dnsv1.NextLabel(name, off)
			off, end = dnsutil.NextLabel(name, off)
			if off != wantOff || end != wantEnd {
				t.Fatalf("NextLabel(%q) = %d, %v; want %d, %v", name, off, end, wantOff, wantEnd)
			}
		}
	}
}

// TestVisitRDATANamesCoversAllTypes sets every name-tagged field of every known
// type to an escaped name and expects PackMsg to honor all of them.
func TestVisitRDATANamesCoversAllTypes(t *testing.T) {
	var fill func(v reflect.Value) int
	fill = func(v reflect.Value) int {
		n := 0
		for i := range v.NumField() {
			f, tag := v.Field(i), v.Type().Field(i).Tag.Get("dns")
			switch {
			case f.Type() == reflect.TypeFor[dns.Header]():
			case strings.HasSuffix(tag, "name") && f.Kind() == reflect.String:
				f.SetString(`x\.a.example.`)
				n++
			case strings.HasSuffix(tag, "name"):
				f.Set(reflect.ValueOf([]string{`x\.a.example.`}))
				n++
			case f.Kind() == reflect.Struct && v.Type().Field(i).Anonymous:
				n += fill(f)
			}
		}
		return n
	}
	tested := 0
	for code, newRR := range dns.TypeToRR {
		rr := newRR()
		switch rr.(type) {
		case *dns.TSIG, *dns.TKEY, *dnsutil.LegacyRR:
			continue // never served from a zone; no name fields
		}
		names := fill(reflect.ValueOf(rr).Elem())
		if names == 0 {
			continue
		}
		tested++
		rr.Header().Name, rr.Header().Class = "owner.example.", dns.ClassINET
		m := &dns.Msg{Answer: []dns.RR{rr}}
		m.Options = dns.MsgOptionPackExpand
		if err := dnsutil.PackMsg(m); err != nil {
			t.Errorf("%s: %v", dns.TypeToString[code], err)
			continue
		}
		if got := strings.Count(string(m.Data), "\x03x.a\x07example\x00"); got != names {
			t.Errorf("%s: %d of %d names packed with a literal dot", dns.TypeToString[code], got, names)
		}
	}
	if tested < 20 {
		t.Fatalf("only %d types tested", tested)
	}
}

func TestLegacyRRsMatchV1(t *testing.T) {
	for _, s := range []string{
		"h.example. 60 IN IPSECKEY 10 1 2 192.0.2.38 AQNRU3mG7TVTO2BkR47usntb102uFJtu",
		"h.example. 60 IN IPSECKEY 10 0 2 . AQNRU3mG7TVTO2BkR47usntb102uFJtu",
		"h.example. 60 IN IPSECKEY 10 3 2 gw.example. AQNRU3mG 7TVTO2BkR47usntb102uFJtu",
		`h.example. 60 IN IPSECKEY 10 3 2 g\.w.example. AQNRU3mG7TVTO2BkR47usntb102uFJtu`,
		"h.example. 60 IN IPSECKEY 10 2 2 2001:db8::1 AQNRU3mG7TVTO2BkR47usntb102uFJtu",
		"h.example. 60 IN AMTRELAY 10 0 1 203.0.113.15",
		"h.example. 60 IN AMTRELAY 10 0 0 .",
		"h.example. 60 IN APL 1:192.0.2.0/25 !1:198.51.100.0/28 2:2001:db8::/32 1:0.0.0.0/0",
		"h.example. 60 IN APL 1:192.0.2.1/24",
		"h.example. 60 IN APL 1:2001:db8::/32",
		"h.example. 60 IN IPSECKEY 10 1 2 2001:db8::1 AQNR",
		"h.example. 60 IN AMTRELAY 10 2 1 203.0.113.15",
	} {
		want, wantErr := dnsv1.NewRR(s)
		got, err := dns.New(s)
		if (err != nil) != (wantErr != nil) {
			t.Errorf("%s: err = %v, want %v", s, err, wantErr)
		}
		if err != nil || wantErr != nil {
			continue
		}
		resp, _, err := testdns.Response(&dns.Msg{Answer: []dns.RR{got}})
		if err != nil {
			t.Errorf("%s: %v", s, err)
			continue
		}
		if resp.Answer[0].String() != want.String() {
			t.Errorf("wire decodes to %s, want %s", resp.Answer[0], want)
		}
		if !strings.Contains(s, "7TV") && got.String() != want.String() {
			t.Errorf("text %s, want %s", got, want)
		}
		if !dns.Equal(got, got.Clone()) {
			t.Errorf("%s: clone differs", s)
		}
	}
}

// The independent library drops the relay field when the discovery bit is set, so
// this one is checked against RFC 8777 section 4.2 directly.
func TestAMTRELAYDiscoveryBit(t *testing.T) {
	rr, err := dns.New("h.example. 60 IN AMTRELAY 128 1 3 relay.example.")
	if err != nil {
		t.Fatal(err)
	}
	if got, want := rr.Data().(dnsutil.LegacyData).Wire, "\x80\x83\x05relay\x07example\x00"; got != want {
		t.Errorf("RDATA = %q, want %q", got, want)
	}
}
