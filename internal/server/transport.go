package server

import (
	"encoding/binary"

	"codeberg.org/miekg/dns"

	"github.com/chenwei791129/ShadowDNS/internal/dnsutil"
)

// acceptAndServe answers req, or rejects it by its header alone.
func (s *Server) acceptAndServe(w dnsutil.ResponseWriter, req *dns.Msg) {
	switch action := acceptMsg(req); action {
	case dns.MsgIgnore:
		return
	case dns.MsgAccept:
		if err := dnsutil.UnpackRequest(req); err != nil {
			req.Opcode = dns.OpcodeQuery
			_ = w.WriteMsg(rejection(req, dns.RcodeFormatError))
			return
		}
		s.Handle(w, req)
	default:
		_ = w.WriteMsg(rejection(req, uint16(action)))
	}
}

// rejection turns a request the query path never sees into a bare error response
// that echoes the header flags of the request, whatever its opcode.
func rejection(req *dns.Msg, rcode uint16) *dns.Msg {
	h := req.MsgHeader
	m := dnsutil.Reply(req, rcode)
	m.RecursionDesired = h.RecursionDesired
	m.CheckingDisabled = h.CheckingDisabled
	m.AuthenticatedData = h.AuthenticatedData
	m.Pseudo = nil
	return m
}

// acceptMsg decides from the header whether a message reaches the query path. Section
// counts are read from the wire because only the question is decoded so far.
func acceptMsg(m *dns.Msg) dns.MsgAcceptAction {
	if m.Response {
		return dns.MsgIgnore
	}
	counts := m.Data[dns.MsgPrefixSize+4:]
	questions := binary.BigEndian.Uint16(counts)
	answers := binary.BigEndian.Uint16(counts[2:])
	authority := binary.BigEndian.Uint16(counts[4:])
	additional := binary.BigEndian.Uint16(counts[6:])

	switch {
	case m.Opcode != dns.OpcodeQuery && m.Opcode != dns.OpcodeNotify:
		m.Question = nil // rejections carry only a header
		return dns.MsgRejectNotImplemented
	// NOTIFY may carry a SOA in the answer section (RFC 1996 section 3.7), IXFR
	// one in the authority section (RFC 1995 section 3).
	case questions != 1 || answers > 1 || authority > 1 || additional > 2:
		m.Question = nil
		m.Opcode = dns.OpcodeQuery
		return dns.MsgReject
	}
	return dns.MsgAccept
}
