package load

import (
	"context"
	"net"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/chenwei791129/ShadowDNS/test/benchmark/stats"
	"github.com/miekg/dns"
)

// TestDnspyreDrain checks that the patched dnspyre stops sending when the
// duration ends but still waits for the query in flight. It needs a real
// binary, so it runs only when DNSPYRE_DRAIN_BINARY holds its absolute path.
//
// One worker sends one query at a time. The duration starts before the first
// query arrives, so a reply delayed by more than the duration is always late,
// and any second query was sent after the end.
func TestDnspyreDrain(t *testing.T) {
	binary := os.Getenv("DNSPYRE_DRAIN_BINARY")
	if binary == "" {
		t.Skip("DNSPYRE_DRAIN_BINARY is not set")
	}
	const (
		duration       = 500 * time.Millisecond
		lateReply      = 2 * duration
		requestTimeout = 5 * time.Second // dnspyre's default
	)
	queries := filepath.Join(t.TempDir(), "queries.txt")
	if err := os.WriteFile(queries, []byte("www.example.com.\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name       string
		delay      time.Duration
		drop       bool
		rate       int
		minElapsed time.Duration
	}{
		{name: "late reply", delay: lateReply, minElapsed: lateReply},
		{name: "lost reply", drop: true, minElapsed: requestTimeout},
		// The limiter releases the second query one second after the first.
		{name: "rate limited", rate: 1},
	} {
		for _, transport := range []string{"udp", "tcp"} {
			t.Run(tc.name+"/"+transport, func(t *testing.T) {
				t.Parallel()
				var received atomic.Int64
				address := serveDNS(t, transport, func(w dns.ResponseWriter, req *dns.Msg) {
					received.Add(1)
					if tc.drop {
						return
					}
					time.Sleep(tc.delay)
					resp := new(dns.Msg).SetReply(req)
					resp.Answer = []dns.RR{&dns.A{
						Hdr: dns.RR_Header{Name: req.Question[0].Name, Rrtype: dns.TypeA, Class: dns.ClassINET},
						A:   net.IPv4(192, 0, 2, 1),
					}}
					_ = w.WriteMsg(resp) // A client that gave up shows in its report.
				})
				ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
				defer cancel()
				result, err := Run(ctx, Config{
					Binary: binary, Address: address, QueryFile: queries, QType: "A", Transport: transport,
					Concurrency: 1, Rate: tc.rate, Duration: duration,
				})
				if err != nil {
					t.Fatal(err)
				}
				got, err := stats.Merge(result.Inputs, result.Elapsed)
				if err != nil {
					t.Fatal(err)
				}
				var wantIOErrors int64
				if tc.drop {
					wantIOErrors = 1
				}
				if got.Requests != 1 || got.IOErrors != wantIOErrors || got.RCodes["NOERROR"] != 1-wantIOErrors {
					t.Errorf("requests=%d I/O errors=%d rcodes=%v, want 1 request and %d I/O errors",
						got.Requests, got.IOErrors, got.RCodes, wantIOErrors)
				}
				if n := received.Load(); n != 1 {
					t.Errorf("server received %d queries, want 1", n)
				}
				if result.Elapsed < tc.minElapsed {
					t.Errorf("elapsed %v excludes the drain, want at least %v", result.Elapsed, tc.minElapsed)
				}
			})
		}
	}
}

func serveDNS(t *testing.T, transport string, handler dns.HandlerFunc) string {
	t.Helper()
	srv := &dns.Server{Handler: handler}
	var address string
	if transport == "tcp" {
		listener, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		srv.Listener, address = listener, listener.Addr().String()
	} else {
		conn, err := net.ListenPacket("udp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		srv.PacketConn, address = conn, conn.LocalAddr().String()
	}
	started := make(chan struct{})
	srv.NotifyStartedFunc = func() { close(started) }
	done := make(chan error, 1)
	go func() { done <- srv.ActivateAndServe() }()
	select {
	case <-started:
	case err := <-done:
		t.Fatalf("start DNS server: %v", err)
	}
	t.Cleanup(func() {
		if err := srv.Shutdown(); err != nil {
			t.Errorf("stop DNS server: %v", err)
		}
		if err := <-done; err != nil {
			t.Errorf("serve DNS: %v", err)
		}
	})
	return address
}
