package server

import (
	"context"
	"net"

	"codeberg.org/miekg/dns"
	"golang.org/x/net/ipv4"
	"golang.org/x/net/ipv6"

	"github.com/chenwei791129/ShadowDNS/internal/dnsutil"
)

const udpReadSize = 4096 // largest query accepted

// udpServer answers queries on a UDP socket.
type udpServer struct {
	srv  *Server
	lib  *dns.Server
	conn *net.UDPConn
}

func newUDPServer(conn *net.UDPConn, srv *Server) *udpServer {
	u := &udpServer{srv: srv, conn: conn}
	u.lib = &dns.Server{
		PacketConn: conn,
		Net:        "udp",
		Handler:    u,
		UDPSize:    udpReadSize,
		// ServeDNS decides, so that rejections are sent the same way as answers.
		MsgAcceptFunc: func(*dns.Msg) dns.MsgAcceptAction { return dns.MsgAccept },
	}
	return u
}

// serve answers queries until ctx is done and shutdown is called. The library
// returns nil even when the socket was closed underneath it, so that is reported
// as an error.
func (u *udpServer) serve(ctx context.Context) error {
	if err := u.lib.ListenAndServe(); err != nil {
		return err
	}
	if ctx.Err() == nil {
		return net.ErrClosed
	}
	return nil
}

// shutdown stops serve. The socket is closed directly as well because the library
// only closes it when it is already serving.
func (u *udpServer) shutdown() {
	u.lib.Shutdown(context.Background())
	_ = u.conn.Close()
}

// ServeDNS implements dns.Handler. The library has only decoded the header and
// question so far.
func (u *udpServer) ServeDNS(_ context.Context, w dns.ResponseWriter, req *dns.Msg) {
	u.srv.acceptAndServe(newUDPWriter(w), req)
}

// udpWriter sends the response to one UDP query.
type udpWriter struct {
	dns.ResponseWriter
	session *dns.Session
}

// newUDPWriter wraps w so that every response is sent on its own. On Linux the
// session the library supplies would queue it for a sendmmsg batch, and the
// library drops the rest of a batch when one send fails: a query with source port
// 0, or whose answer the local firewall blocks, would take other clients' answers
// down with its own. Batching also costs latency when few queries are in flight.
func newUDPWriter(w dns.ResponseWriter) *udpWriter {
	s := w.Session()
	return &udpWriter{ResponseWriter: w, session: &dns.Session{Addr: s.Addr, OOB: s.OOB}}
}

func (w *udpWriter) Session() *dns.Session { return w.session }

// WriteMsg packs m unless the query path already did, and sends it.
func (w *udpWriter) WriteMsg(m *dns.Msg) error {
	if len(m.Data) == 0 {
		if err := dnsutil.PackMsg(m); err != nil {
			return err
		}
	}
	_, err := m.WriteTo(w)
	return err
}

// setUDPSourceControl asks the kernel for each query's destination address, so
// that the response leaves from the address the client queried. That matters when
// listening on a wildcard address. The library only does this for sockets it opens
// itself.
func setUDPSourceControl(conn *net.UDPConn) error {
	err6 := ipv6.NewPacketConn(conn).SetControlMessage(ipv6.FlagDst|ipv6.FlagInterface, true)
	err4 := ipv4.NewPacketConn(conn).SetControlMessage(ipv4.FlagDst|ipv4.FlagInterface, true)
	if err6 != nil && err4 != nil {
		return err4
	}
	return nil
}
