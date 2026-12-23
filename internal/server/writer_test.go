package server

import (
	"net"
	"testing"

	"codeberg.org/miekg/dns"

	"github.com/chenwei791129/ShadowDNS/internal/dnsutil"
)

// stuckConn fails after a partial write.
type stuckConn struct {
	net.Conn
	closed bool
}

func (c *stuckConn) Write(b []byte) (int, error) { return len(b) / 2, net.ErrClosed }
func (c *stuckConn) Close() error                { c.closed = true; return c.Conn.Close() }

// TestTCPWriter_ClosesAfterPartialWrite guards the message framing: after half a
// response, anything sent later would be read at the wrong offset.
func TestTCPWriter_ClosesAfterPartialWrite(t *testing.T) {
	a, b := net.Pipe()
	defer func() { _ = b.Close() }()
	conn := &stuckConn{Conn: a}
	m := &dns.Msg{Question: []dns.RR{dnsutil.NewQuestion("example.com.", dns.TypeA)}}
	if err := (&tcpWriter{conn}).WriteMsg(m); err == nil || !conn.closed {
		t.Errorf("err = %v, closed = %v; want an error and a closed connection", err, conn.closed)
	}
}

// batchingConn is the library's writer with a session that would batch.
type batchingConn struct {
	dns.ResponseWriter
	session *dns.Session
}

func (c *batchingConn) Session() *dns.Session { return c.session }

// TestUDPWriter_BypassesBatchSender: the session handed to the library must be a
// new one, because only the library's own carries the batch sender.
func TestUDPWriter_BypassesBatchSender(t *testing.T) {
	lib := &dns.Session{Addr: &net.UDPAddr{Port: 1}, OOB: []byte{1}}
	got := newUDPWriter(&batchingConn{session: lib}).Session()
	if got == lib || got.Addr != lib.Addr || &got.OOB[0] != &lib.OOB[0] {
		t.Errorf("session = %+v, want a copy of Addr and OOB only", got)
	}
}
