package server

import (
	"bufio"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"sync"
	"time"

	"codeberg.org/miekg/dns"

	"github.com/chenwei791129/ShadowDNS/internal/dnsutil"
)

const (
	tcpReadTimeout  = 2 * time.Second  // first query on a connection
	tcpIdleTimeout  = 8 * time.Second  // later queries
	tcpWriteTimeout = 10 * time.Second // per response, so a slow zone transfer still fits
	maxTCPQueries   = 128
)

// tcpServer answers queries on a TCP listener, one at a time per connection. The
// library's TCP server is not used because it closes a connection as soon as the
// client half-closes it, before the queries it already read are answered.
type tcpServer struct {
	ln  net.Listener
	srv *Server

	mu     sync.Mutex
	closed bool
	conns  map[net.Conn]struct{}
	wg     sync.WaitGroup
}

func newTCPServer(ln net.Listener, srv *Server) *tcpServer {
	return &tcpServer{ln: ln, srv: srv, conns: make(map[net.Conn]struct{})}
}

// serve accepts connections until shutdown closes the listener.
func (t *tcpServer) serve() error {
	for {
		conn, err := t.ln.Accept()
		if errors.Is(err, net.ErrClosed) {
			return err
		}
		if err != nil {
			// Typically out of file descriptors; give connections time to end.
			time.Sleep(5 * time.Millisecond)
			continue
		}
		t.mu.Lock()
		if t.closed {
			t.mu.Unlock()
			_ = conn.Close()
			continue
		}
		t.conns[conn] = struct{}{}
		t.wg.Add(1)
		t.mu.Unlock()
		go t.serveConn(conn)
	}
}

// shutdown closes the listener, lets every connection finish the query it is
// answering, and waits for all of them. It is safe to call more than once.
func (t *tcpServer) shutdown() {
	t.mu.Lock()
	t.closed = true
	_ = t.ln.Close()
	for conn := range t.conns {
		_ = conn.SetReadDeadline(time.Unix(1, 0))
	}
	t.mu.Unlock()
	t.wg.Wait()
}

func (t *tcpServer) serveConn(conn net.Conn) {
	defer func() {
		_ = conn.Close()
		t.mu.Lock()
		delete(t.conns, conn)
		t.mu.Unlock()
		t.wg.Done()
	}()

	w := &tcpWriter{conn}
	r := bufio.NewReaderSize(conn, dns.MinMsgSize)
	buf := make([]byte, dns.MsgPrefixSize+dns.MinMsgSize)
	timeout := tcpReadTimeout
	for range maxTCPQueries {
		t.mu.Lock()
		if t.closed {
			t.mu.Unlock()
			return
		}
		_ = conn.SetReadDeadline(time.Now().Add(timeout))
		t.mu.Unlock()

		if _, err := io.ReadFull(r, buf[:dns.MsgPrefixSize]); err != nil {
			return
		}
		n := dns.MsgPrefixSize + int(binary.BigEndian.Uint16(buf))
		if cap(buf) < n {
			buf = append(make([]byte, 0, n), buf[:dns.MsgPrefixSize]...)
		}
		buf = buf[:n]
		if _, err := io.ReadFull(r, buf[dns.MsgPrefixSize:]); err != nil {
			return
		}
		// The response is packed over the request, and written before the next
		// read, so one buffer serves the whole connection.
		req := &dns.Msg{Data: buf}
		t.srv.serveTCPMsg(w, req)
		timeout = tcpIdleTimeout
	}
}

// serveTCPMsg decodes the header, which the library does for UDP, and serves req.
func (s *Server) serveTCPMsg(w dnsutil.ResponseWriter, req *dns.Msg) {
	req.Options = dns.MsgOptionUnpackHeader
	if err := req.Unpack(); err != nil {
		return // not even a header to answer
	}
	req.Options = dns.MsgOptionUnpack
	s.acceptAndServe(w, req)
}

// tcpWriter writes length-prefixed responses to a TCP connection.
type tcpWriter struct {
	conn net.Conn
}

func (w *tcpWriter) LocalAddr() net.Addr  { return w.conn.LocalAddr() }
func (w *tcpWriter) RemoteAddr() net.Addr { return w.conn.RemoteAddr() }

func (w *tcpWriter) WriteMsg(m *dns.Msg) error {
	if len(m.Data) == 0 {
		if err := dnsutil.PackMsg(m); err != nil {
			return err
		}
	}
	_ = w.conn.SetWriteDeadline(time.Now().Add(tcpWriteTimeout))
	_, err := w.conn.Write(m.Data)
	if err != nil {
		// Part of the response may be out; nothing after it could be framed.
		_ = w.conn.Close()
	}
	return err
}
