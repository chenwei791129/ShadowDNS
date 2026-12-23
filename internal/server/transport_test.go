package server

import (
	"encoding/binary"
	"io"
	"net"
	"testing"
	"time"

	dnsv2 "codeberg.org/miekg/dns"
	"github.com/miekg/dns"
)

// TestTransport_HeaderRejections sends raw messages the listeners must answer (or
// ignore) before the query path sees them.
func TestTransport_HeaderRejections(t *testing.T) {
	addr, _, cancel := newOPTTestServer(t)
	defer cancel()

	query := func(edit func(*dns.Msg)) []byte {
		m := new(dns.Msg)
		m.SetQuestion("www.root.com.", dns.TypeA)
		edit(m)
		wire, err := m.Pack()
		if err != nil {
			t.Fatal(err)
		}
		return wire
	}
	extra := &dns.A{Hdr: dns.RR_Header{Name: "x.", Rrtype: dns.TypeA, Class: dns.ClassINET}, A: net.IPv4(192, 0, 2, 1)}

	withExtra := query(func(m *dns.Msg) { m.Extra = []dns.RR{extra} })
	for _, tc := range []struct {
		name  string
		wire  []byte
		rcode int // -1: no response
	}{
		{"plain query", query(func(*dns.Msg) {}), dns.RcodeSuccess},
		{"response bit", query(func(m *dns.Msg) { m.Response = true }), -1},
		{"update", query(func(m *dns.Msg) { m.Opcode = dns.OpcodeUpdate }), dns.RcodeNotImplemented},
		{"no question", query(func(m *dns.Msg) { m.Question = nil }), dns.RcodeFormatError},
		{"two questions", query(func(m *dns.Msg) { m.Question = append(m.Question, m.Question[0]) }), dns.RcodeFormatError},
		{"two answers", query(func(m *dns.Msg) { m.Answer = []dns.RR{extra, extra} }), dns.RcodeFormatError},
		{"three additional", query(func(m *dns.Msg) { m.Extra = []dns.RR{extra, extra, extra} }), dns.RcodeFormatError},
		{"truncated additional", withExtra[:len(withExtra)-2], dns.RcodeFormatError},
	} {
		t.Run(tc.name, func(t *testing.T) {
			conn, err := net.Dial("udp", addr)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = conn.Close() }()
			if _, err := conn.Write(tc.wire); err != nil {
				t.Fatal(err)
			}
			timeout := 2 * time.Second
			if tc.rcode < 0 {
				timeout = 200 * time.Millisecond
			}
			_ = conn.SetReadDeadline(time.Now().Add(timeout))
			buf := make([]byte, 512)
			n, err := conn.Read(buf)
			if tc.rcode < 0 {
				if err == nil {
					t.Fatal("got a response, want none")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			resp := new(dns.Msg)
			if err := resp.Unpack(buf[:n]); err != nil {
				t.Fatal(err)
			}
			if !resp.RecursionDesired {
				t.Error("RD bit of the request not echoed")
			}
			if resp.Rcode != tc.rcode || !resp.Response {
				t.Errorf("rcode = %s, want %s", dns.RcodeToString[resp.Rcode], dns.RcodeToString[tc.rcode])
			}
		})
	}
}

// TestTCP_HalfClosedClientGetsAnswers sends several queries and closes the write
// side before reading, which is how simple clients end a request. Every query,
// including one with a malformed question, must be answered, in order.
func TestTCP_HalfClosedClientGetsAnswers(t *testing.T) {
	_, addr, cancel := newOPTTestServer(t)
	defer cancel()

	conn, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()

	const queries = 20
	var out []byte
	for id := range uint16(queries) {
		m := new(dns.Msg)
		m.SetQuestion("www.root.com.", dns.TypeA)
		m.Id = id
		wire, err := m.Pack()
		if err != nil {
			t.Fatal(err)
		}
		if id == 7 {
			wire = wire[:14] // cut inside the question name
		}
		out = append(binary.BigEndian.AppendUint16(out, uint16(len(wire))), wire...)
	}
	if _, err := conn.Write(out); err != nil {
		t.Fatal(err)
	}
	if err := conn.(*net.TCPConn).CloseWrite(); err != nil {
		t.Fatal(err)
	}

	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	in, err := io.ReadAll(conn)
	if err != nil {
		t.Fatal(err)
	}
	for id := range uint16(queries) {
		if len(in) < 2 || len(in) < 2+int(binary.BigEndian.Uint16(in)) {
			t.Fatalf("connection ended before response %d", id)
		}
		n := 2 + int(binary.BigEndian.Uint16(in))
		resp := new(dns.Msg)
		if err := resp.Unpack(in[2:n]); err != nil {
			t.Fatal(err)
		}
		in = in[n:]
		want := dns.RcodeSuccess
		if id == 7 {
			want = dns.RcodeFormatError
		}
		if resp.Id != id || resp.Rcode != want {
			t.Errorf("response %d: id %d rcode %s, want %s", id, resp.Id, dns.RcodeToString[resp.Rcode], dns.RcodeToString[want])
		}
	}
}

// TestECS_WireAddressLength sends ECS options as raw bytes, because packers mask or
// reject these forms: octets beyond the prefix must be zero, and missing ones count
// as zero.
func TestECS_WireAddressLength(t *testing.T) {
	for _, tc := range []struct {
		name   string
		option []byte
		on     int // rcode with ECS enabled
		off    int // and disabled
	}{
		{"exact", []byte{0, 1, 24, 0, 203, 0, 113}, dns.RcodeSuccess, dns.RcodeSuccess},
		{"stray bits after the prefix", []byte{0, 1, 24, 0, 203, 0, 113, 9}, dns.RcodeFormatError, dns.RcodeSuccess},
		{"address with prefix 0", []byte{0, 1, 0, 0, 203, 0, 113, 9}, dns.RcodeFormatError, dns.RcodeSuccess},
		{"short address", []byte{0, 1, 24, 0, 203, 0}, dns.RcodeSuccess, dns.RcodeSuccess},
		{"family 0 opt-out", []byte{0, 0, 0, 0}, dns.RcodeSuccess, dns.RcodeSuccess},
		{"prefix out of range", []byte{0, 1, 250, 0}, dns.RcodeFormatError, dns.RcodeFormatError},
		{"unknown family", []byte{0, 3, 0, 0}, dns.RcodeFormatError, dns.RcodeFormatError},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := ednsQuery("www.root.com.", dns.TypeA, 1232)
			m.IsEdns0().Option = []dns.EDNS0{&dns.EDNS0_LOCAL{Code: dns.EDNS0SUBNET, Data: tc.option}}
			wire, err := m.Pack()
			if err != nil {
				t.Fatal(err)
			}
			for enabled, want := range map[bool]int{true: tc.on, false: tc.off} {
				srv := NewServer(optTestState(), nil)
				srv.ECSEnabled = enabled
				w := &recordingWriter{}
				srv.acceptAndServeWire(t, w, wire)
				resp := new(dns.Msg)
				if err := resp.Unpack(w.Packed); err != nil {
					t.Fatal(err)
				}
				if resp.Rcode != want {
					t.Errorf("enabled=%v: rcode = %s, want %s", enabled, dns.RcodeToString[resp.Rcode], dns.RcodeToString[want])
				}
			}
		})
	}
}

// acceptAndServeWire decodes the question like a listener and serves the query.
func (s *Server) acceptAndServeWire(t *testing.T, w *recordingWriter, wire []byte) {
	t.Helper()
	req := &dnsv2.Msg{Data: append(make([]byte, dnsv2.MsgPrefixSize), wire...)}
	req.Options = dnsv2.MsgOptionUnpackQuestion
	if err := req.Unpack(); err != nil {
		t.Fatal(err)
	}
	req.Options = dnsv2.MsgOptionUnpack
	s.acceptAndServe(w, req)
}
