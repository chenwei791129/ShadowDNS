// Package testdns bridges tests that use github.com/miekg/dns as an independent
// DNS implementation to the library ShadowDNS runs on. Records cross as zone file
// text and messages as wire bytes, so both sides check each other. Test use only.
package testdns

import (
	"fmt"

	"codeberg.org/miekg/dns"
	dnsv1 "github.com/miekg/dns"

	"github.com/chenwei791129/ShadowDNS/internal/dnsutil"
)

// RR converts one record. It panics on failure, which is a broken fixture.
func RR(rr dnsv1.RR) dns.RR {
	out, err := dns.New(rr.String())
	if err != nil {
		panic(fmt.Sprintf("testdns: convert %v: %v", rr, err))
	}
	return out
}

// RRs converts a list of records.
func RRs(rrs []dnsv1.RR) []dns.RR {
	out := make([]dns.RR, len(rrs))
	for i, rr := range rrs {
		out[i] = RR(rr)
	}
	return out
}

// Request sends m over an imaginary wire and decodes it the way a listener does.
func Request(m *dnsv1.Msg) *dns.Msg {
	wire, err := m.Pack()
	if err != nil {
		panic(fmt.Sprintf("testdns: pack request: %v", err))
	}
	req := &dns.Msg{Data: append(make([]byte, dns.MsgPrefixSize), wire...)}
	if err := dnsutil.UnpackRequest(req); err != nil {
		panic(fmt.Sprintf("testdns: unpack request: %v", err))
	}
	return req
}

// Response packs m the way a listener does and decodes it with the independent
// library. It also returns the wire bytes.
func Response(m *dns.Msg) (*dnsv1.Msg, []byte, error) {
	if len(m.Data) == 0 {
		if err := dnsutil.PackMsg(m); err != nil {
			return nil, nil, err
		}
	}
	wire := append([]byte(nil), m.Data[dns.MsgPrefixSize:]...)
	out := new(dnsv1.Msg)
	return out, wire, out.Unpack(wire)
}

// Writer lets a handler running on the independent library's server answer
// through ShadowDNS's response path.
func Writer(w dnsv1.ResponseWriter) dnsutil.ResponseWriter { return writer{w} }

type writer struct{ dnsv1.ResponseWriter }

func (w writer) WriteMsg(m *dns.Msg) error {
	out, _, err := Response(m)
	if err != nil {
		return err
	}
	return w.ResponseWriter.WriteMsg(out)
}
