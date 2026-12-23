package server

import (
	"testing"

	dnsv2 "codeberg.org/miekg/dns"
	"github.com/miekg/dns"

	"github.com/chenwei791129/ShadowDNS/internal/dnsutil"
	"github.com/chenwei791129/ShadowDNS/internal/testdns"
)

// benchQuery builds a www.root.com./A query, with an OPT record when edns is set
// and an 8-byte client cookie when cookie is.
func benchQuery(edns bool, cookie string) *dns.Msg {
	req := new(dns.Msg)
	req.SetQuestion("www.root.com.", dns.TypeA)
	if edns {
		req.SetEdns0(ednsUDPSize, false)
	}
	if cookie != "" {
		addCookie(req, cookie)
	}
	return req
}

var benchCases = []struct {
	name string
	req  *dns.Msg
}{
	{"NoEDNS", benchQuery(false, "")},
	{"EDNSNoCookie", benchQuery(true, "")},
	{"EDNSWithCookie", benchQuery(true, "2464c4abcf10c957")},
}

// BenchmarkServeDNS measures the query path from a decoded request to a packed
// UDP response, without network I/O, metrics or query log. The response is built
// on the request, so each iteration starts from a shallow copy, as a real server
// starts from a fresh message per query.
func BenchmarkServeDNS(b *testing.B) {
	for _, bc := range benchCases {
		b.Run(bc.name, func(b *testing.B) {
			srv := NewServer(optTestState(), nil)
			w := &recordingWriter{}
			tmpl := testdns.Request(bc.req)
			buf := make([]byte, 0, dnsv2.MsgPrefixSize+udpReadSize)

			b.ReportAllocs()
			for b.Loop() {
				req := tmpl.Copy()
				req.Data = buf
				srv.Handle(w, req)
			}
			if len(w.Packed) == 0 {
				b.Fatal("no response written")
			}
		})
	}
}

// BenchmarkServeDNSWire is BenchmarkServeDNS including request decoding.
func BenchmarkServeDNSWire(b *testing.B) {
	for _, bc := range benchCases {
		b.Run(bc.name, func(b *testing.B) {
			srv := NewServer(optTestState(), nil)
			w := &recordingWriter{}
			wire, err := bc.req.Pack()
			if err != nil {
				b.Fatal(err)
			}
			buf := make([]byte, dnsv2.MsgPrefixSize+udpReadSize)

			b.ReportAllocs()
			for b.Loop() {
				copy(buf[dnsv2.MsgPrefixSize:], wire)
				req := &dnsv2.Msg{Data: buf[:dnsv2.MsgPrefixSize+len(wire)]}
				if err := dnsutil.UnpackRequest(req); err != nil {
					b.Fatal(err)
				}
				srv.Handle(w, req)
			}
			if len(w.Packed) == 0 {
				b.Fatal("no response written")
			}
		})
	}
}
