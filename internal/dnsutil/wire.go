package dnsutil

import (
	"errors"
	"net"
	"strings"

	"codeberg.org/miekg/dns"
	dnsv2util "codeberg.org/miekg/dns/dnsutil"
	"codeberg.org/miekg/dns/rdata"
)

// ResponseWriter is what the query path needs from a transport. Implementations
// receive a structured message; an empty m.Data means it is not packed yet.
type ResponseWriter interface {
	LocalAddr() net.Addr
	RemoteAddr() net.Addr
	WriteMsg(m *dns.Msg) error
}

// UnpackRequest decodes m.Data and puts the question name in presentation form.
// The question is usable even when an error in a later section is returned.
func UnpackRequest(m *dns.Msg) error {
	err := m.Unpack()
	if len(m.Question) > 0 {
		h := m.Question[0].Header()
		h.Name = presentName(m.Data[dns.MsgPrefixSize:], msgHeaderSize, h.Name)
	}
	for i, o := range m.Pseudo {
		if e, ok := o.(*wireECS); ok {
			m.Pseudo[i] = &e.SUBNET
		}
	}
	return err
}

// NewQuestion returns a question for name and qtype, which may be a type the
// library does not know.
func NewQuestion(name string, qtype uint16) dns.RR {
	hdr := dns.Header{Name: name, Class: dns.ClassINET}
	if newRR, ok := dns.TypeToRR[qtype]; ok {
		rr := newRR()
		*rr.Header() = hdr
		return rr
	}
	return &dns.RFC3597{Hdr: hdr, RFC3597: rdata.RFC3597{RRType: qtype}}
}

// Reply turns req into its own empty reply, reusing its buffer so that the
// server gets it back after the write. Every EDNS setting is cleared: the caller
// decides what the response OPT carries.
func Reply(req *dns.Msg, rcode uint16) *dns.Msg {
	m := dnsv2util.SetReply(req)
	m.UDPSize, m.Version = 0, 0
	m.Security, m.CompactAnswers, m.Delegation = false, false, false
	// Not resliced: a section may alias a zone's stored records.
	m.Answer, m.Ns, m.Extra = nil, nil, nil
	if len(m.Question) > 1 {
		m.Question = m.Question[:1]
	}
	m.Rcode = rcode
	return m
}

// PackMsg packs m into m.Data. Unlike m.Pack it honors RFC 1035 escapes in
// domain names. Messages without any, nearly all of them, use m.Pack directly.
func PackMsg(m *dns.Msg) error {
	escaped := false
	forEachName(m, func(name *string) { escaped = escaped || HasEscape(*name) })
	if !escaped {
		return m.Pack()
	}
	return packEscaped(m)
}

// packEscaped packs a message whose names contain escapes. The library splits
// names at every dot, so literal dots (and backslashes, which it interprets in
// mailbox names) are packed as stand-in bytes that occur in no name of the
// message. Packing twice with different stand-ins shows where they ended up.
func packEscaped(m *dns.Msg) error {
	var used [256]bool
	var bad error
	forEachName(m, func(name *string) {
		for i := 0; i < len(*name); i++ {
			c := (*name)[i]
			if c == '\\' {
				var n int
				if c, n = unescape(*name, i); n == 0 {
					bad = errBadName
					return
				}
				i += n - 1
			}
			used[c] = true
		}
	})
	if bad != nil {
		return bad
	}
	var standIn [4]byte
	n := 0
	for c := 0; c < len(used) && n < len(standIn); c++ {
		if !used[c] && c != '.' && c != '\\' {
			standIn[n] = byte(c)
			n++
		}
	}
	if n < len(standIn) {
		return errors.New("dnsutil: names use every possible byte")
	}

	second := cloneWithNames(m, standIn[2], standIn[3])
	second.Data = nil
	if err := second.Pack(); err != nil {
		return err
	}
	first := cloneWithNames(m, standIn[0], standIn[1])
	question, answer, ns, extra := m.Question, m.Answer, m.Ns, m.Extra
	m.Question, m.Answer, m.Ns, m.Extra = first.Question, first.Answer, first.Ns, first.Extra
	err := m.Pack()
	m.Question, m.Answer, m.Ns, m.Extra = question, answer, ns, extra
	if err != nil {
		return err
	}
	for i, c := range second.Data {
		if m.Data[i] == c {
			continue
		}
		if c == standIn[2] {
			m.Data[i] = '.'
		} else {
			m.Data[i] = '\\'
		}
	}
	return nil
}

// cloneWithNames returns a copy of m whose names hold raw label bytes, with dot
// and backslash standing in for the literal characters.
func cloneWithNames(m *dns.Msg, dot, backslash byte) *dns.Msg {
	c := m.Copy()
	for _, section := range []*[]dns.RR{&c.Question, &c.Answer, &c.Ns, &c.Extra} {
		rrs := make([]dns.RR, len(*section))
		for i, rr := range *section {
			rrs[i] = rr.Clone()
		}
		*section = rrs
	}
	forEachName(c, func(name *string) {
		if !HasEscape(*name) {
			return
		}
		var b strings.Builder
		for i := 0; i < len(*name); i++ {
			c := (*name)[i]
			if c == '\\' {
				var n int
				c, n = unescape(*name, i)
				i += n - 1
				switch c {
				case '.':
					c = dot
				case '\\':
					c = backslash
				}
			}
			b.WriteByte(c)
		}
		*name = b.String()
	})
	return c
}

func forEachName(m *dns.Msg, fn func(name *string)) {
	for _, section := range [][]dns.RR{m.Question, m.Answer, m.Ns, m.Extra} {
		for _, rr := range section {
			fn(&rr.Header().Name)
			visitRDATANames(rr, fn)
		}
	}
}

// EqualRR reports whether a and b are the same record: equal owner, type, class and
// RDATA, ignoring the TTL and, as RFC 4343 requires, the letter case of domain
// names. The library compares names inside RDATA case-sensitively.
func EqualRR(a, b dns.RR) bool {
	if dns.Equal(a, b) {
		return true
	}
	hasName := false
	visitRDATANames(a, func(*string) { hasName = true })
	if !hasName {
		return false
	}
	lower := func(name *string) { *name = strings.ToLower(*name) }
	a, b = a.Clone(), b.Clone()
	visitRDATANames(a, lower)
	visitRDATANames(b, lower)
	return dns.Equal(a, b)
}

// UnfinishedName returns the owner or RDATA name in rr that ends with an escaped
// dot, or "". Such a name is relative, but the library's zone parser takes it for
// an absolute one, so its origin is missing and it cannot be packed.
func UnfinishedName(rr dns.RR) string {
	unfinished := ""
	check := func(name *string) {
		if Fqdn(*name) != *name {
			unfinished = *name
		}
	}
	check(&rr.Header().Name)
	visitRDATANames(rr, check)
	return unfinished
}

// visitRDATANames calls fn for every domain name in rr's RDATA.
// TestVisitRDATANamesCoversAllTypes fails when the library gains a type that is
// missing here.
func visitRDATANames(rr dns.RR, fn func(name *string)) {
	switch v := rr.(type) {
	case *dns.A, *dns.AAAA, *dns.TXT:
		// No names; listed first because they dominate real answers.
	case *dns.CNAME:
		fn(&v.Target)
	case *dns.SOA:
		fn(&v.Ns)
		fn(&v.Mbox)
	case *dns.NS:
		fn(&v.Ns)
	case *dns.MX:
		fn(&v.Mx)
	case *dns.SRV:
		fn(&v.Target)
	case *dns.PTR:
		fn(&v.Ptr)
	case *dns.HTTPS:
		fn(&v.Target)
	case *dns.SVCB:
		fn(&v.Target)
	case *dns.DNAME:
		fn(&v.Target)
	case *dns.NAPTR:
		fn(&v.Replacement)
	case *dns.RP:
		fn(&v.Mbox)
		fn(&v.Txt)
	case *dns.KX:
		fn(&v.Exchanger)
	case *dns.AFSDB:
		fn(&v.Hostname)
	case *dns.PX:
		fn(&v.Map822)
		fn(&v.Mapx400)
	case *dns.RT:
		fn(&v.Host)
	case *dns.RRSIG:
		fn(&v.SignerName)
	case *dns.SIG:
		fn(&v.SignerName)
	case *dns.NSEC:
		fn(&v.NextDomain)
	case *dns.NXT:
		fn(&v.NextDomain)
	case *dns.MB:
		fn(&v.Mb)
	case *dns.MG:
		fn(&v.Mg)
	case *dns.MR:
		fn(&v.Mr)
	case *dns.MF:
		fn(&v.Mf)
	case *dns.MD:
		fn(&v.Md)
	case *dns.MINFO:
		fn(&v.Rmail)
		fn(&v.Email)
	case *dns.TALINK:
		fn(&v.PreviousName)
		fn(&v.NextName)
	case *dns.NSAPPTR:
		fn(&v.Ptr)
	case *dns.LP:
		fn(&v.Fqdn)
	case *dns.DSYNC:
		fn(&v.Target)
	case *dns.HIP:
		for i := range v.RendezvousServers {
			fn(&v.RendezvousServers[i])
		}
	}
}
