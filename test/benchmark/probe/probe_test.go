package probe

import (
	"errors"
	"net"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/miekg/dns"

	"github.com/chenwei791129/ShadowDNS/test/benchmark/dataset"
)

var manifest = dataset.Manifest{Views: []dataset.View{
	{Name: "view0", ECS: "192.0.2.0/28", ProbeA: "192.0.2.1"},
	{Name: "view1", ECS: "192.0.2.16/28", ProbeA: "192.0.2.2"},
}}

func serve(t *testing.T, alter func(*dns.Msg)) string {
	t.Helper()
	conn, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := &dns.Server{PacketConn: conn, Handler: dns.HandlerFunc(func(w dns.ResponseWriter, req *dns.Msg) {
		resp := new(dns.Msg).SetReply(req)
		resp.Authoritative = true
		ip := "192.0.2.2"
		if opt := req.IsEdns0(); opt != nil {
			e := opt.Option[0].(*dns.EDNS0_SUBNET)
			if e.SourceNetmask != 28 || e.SourceScope != 0 || e.Family != 1 {
				t.Errorf("unexpected ECS: %v", e)
			}
			switch e.Address.String() {
			case "192.0.2.0":
				ip = "192.0.2.1"
			case "192.0.2.16":
			default:
				t.Errorf("unexpected prefix: %v", e)
			}
			e.SourceScope = 28
			resp.Extra = []dns.RR{opt}
		}
		answer(t, resp, ip)
		alter(resp)
		if err := w.WriteMsg(resp); err != nil {
			t.Error(err)
		}
	})}
	go func() {
		if err := srv.ActivateAndServe(); err != nil {
			t.Error(err)
		}
	}()
	t.Cleanup(func() {
		if err := srv.Shutdown(); err != nil {
			t.Error(err)
		}
	})
	return conn.LocalAddr().String()
}

func answer(t *testing.T, resp *dns.Msg, ip string) {
	q := resp.Question[0]
	start, _ := dns.PrevLabel(q.Name, 3)
	owner, zone := q.Name[:start], q.Name[start:]
	const soa = "IN SOA ns.@ hostmaster.@ 1 3600 600 86400 60"
	rr := func(line string) dns.RR {
		r, err := dns.NewRR(strings.ReplaceAll(line, "@", zone))
		if err != nil {
			t.Error(err)
		}
		return r
	}
	switch owner + " " + dns.TypeToString[q.Qtype] {
	case "probe. A", "single. A", "multi. A":
		// Reverse the chain to exercise order-independent comparison.
		resp.Answer = []dns.RR{rr("probe.@ 300 IN A " + ip)}
		if owner != "probe." {
			resp.Answer = append(resp.Answer, rr("single.@ 300 IN CNAME probe.@"))
		}
		if owner == "multi." {
			resp.Answer = append(resp.Answer, rr("multi.@ 300 IN CNAME single.@"))
		}
	case "reload-0000. TXT":
		resp.Answer = []dns.RR{rr(`reload-0000.@ 300 IN TXT "view1-z0000.example.test"`)}
	case "missing0. A", "ipv6. A", "reload-0001. TXT":
		if owner != "ipv6." {
			resp.Rcode = dns.RcodeNameError
		}
		resp.Ns = []dns.RR{rr("@ 60 " + soa)}
	case "host0.wild. A":
		resp.Answer = []dns.RR{rr("host0.wild.@ 300 IN A 198.51.100.2")}
	case "ipv6. AAAA":
		resp.Answer = []dns.RR{rr("ipv6.@ 300 IN AAAA 2001:db8::1")}
	case " TXT":
		resp.Answer = []dns.RR{rr(`@ 300 IN TXT "` + strings.TrimSuffix(zone, ".") + `"`)}
	case " MX":
		resp.Answer = []dns.RR{rr("@ 300 IN MX 10 ns.@")}
	case " NS":
		resp.Answer = []dns.RR{rr("@ 300 IN NS ns.@")}
	case " SOA":
		resp.Answer = []dns.RR{rr("@ 300 " + soa)}
	default:
		t.Errorf("unexpected question: %v", q)
	}
}

func TestReady(t *testing.T) {
	var count atomic.Int32
	addr := serve(t, func(m *dns.Msg) {
		if m.Question[0].Name != "probe.z0000.example.test." || m.Question[0].Qtype != dns.TypeA || m.IsEdns0() != nil {
			t.Errorf("unexpected readiness probe: %v", m)
		}
		if count.Add(1) == 2 {
			m.Answer[0].(*dns.A).A = net.ParseIP("192.0.2.1")
		}
	})
	if err := Ready(t.Context(), addr, manifest); err != nil {
		t.Fatal(err)
	}
	if err := Ready(t.Context(), addr, manifest); !errors.Is(err, ErrInvalidAnswer) || count.Load() != 2 {
		t.Fatalf("wrong fallback: got %v after %d probes", err, count.Load())
	}
}

func TestReadyRejectsEchoedQuery(t *testing.T) {
	addr := serve(t, func(m *dns.Msg) {
		m.Response = false
		m.Authoritative = false
		m.Answer = nil
	})
	if err := Ready(t.Context(), addr, manifest); !errors.Is(err, ErrInvalidAnswer) {
		t.Fatalf("server echoed query: got %v, want invalid answer", err)
	}
}

func TestReadySelfDial(t *testing.T) {
	conn, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := conn.LocalAddr()
	if err := conn.Close(); err != nil {
		t.Fatal(err)
	}
	client := dns.Client{Net: "udp", Dialer: &net.Dialer{LocalAddr: addr}}
	err = ready(t.Context(), addr.String(), manifest, client)
	if err == nil || errors.Is(err, ErrInvalidAnswer) {
		t.Fatalf("self-dial: got %v, want exchange failure", err)
	}
}

func TestCheck(t *testing.T) {
	var plain, ecs atomic.Int32
	addr := serve(t, func(m *dns.Msg) {
		if m.IsEdns0() == nil {
			plain.Add(1)
		} else {
			ecs.Add(1)
		}
	})
	for _, enabled := range []bool{false, true} {
		if err := Check(t.Context(), addr, "udp", manifest, enabled); err != nil {
			t.Fatal(err)
		}
		wantECS := int32(0)
		if enabled {
			wantECS = int32(QueriesPerView() * len(manifest.Views))
		}
		if QueriesPerView() != 22 || plain.Swap(0) != int32(QueriesPerView()) || ecs.Load() != wantECS {
			t.Fatalf("expected 11 scenarios in both zones per view (ECS=%t)", enabled)
		}
	}
}

func TestCheckReloadMarker(t *testing.T) {
	for _, tc := range []struct {
		name    string
		changed bool
		alter   func(*dns.Msg)
	}{
		{"TXT", true, nil},
		{"NXDOMAIN", false, nil},
		{"wrong TXT TTL", true, func(m *dns.Msg) { m.Answer[0].Header().Ttl = 299 }},
		{"wrong TXT view", true, func(m *dns.Msg) { m.Answer[0].(*dns.TXT).Txt = []string{"view0-z0000.example.test"} }},
		{"missing SOA", false, func(m *dns.Msg) { m.Ns = nil }},
		{"wrong SOA TTL", false, func(m *dns.Msg) { m.Ns[0].Header().Ttl = 300 }},
		{"wrong SOA zone", false, func(m *dns.Msg) { m.Ns[0].Header().Name = root }},
		{"wrong SOA data", false, func(m *dns.Msg) { m.Ns[0].(*dns.SOA).Serial++ }},
		{"NODATA", false, func(m *dns.Msg) { m.Rcode = dns.RcodeSuccess }},
		{"missing OPT", true, func(m *dns.Msg) { m.Extra = nil }},
		{"wrong ECS scope", false, func(m *dns.Msg) { m.IsEdns0().Option[0].(*dns.EDNS0_SUBNET).SourceScope = 0 }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			addr := serve(t, func(m *dns.Msg) {
				if tc.alter != nil {
					tc.alter(m)
				}
			})
			zone, owner := "z0001.example.test", "reload-0001"
			if tc.changed {
				zone, owner = "z0000.example.test", "reload-0000"
			}
			var wantErr error
			if tc.alter != nil {
				wantErr = ErrInvalidAnswer
			}
			err := CheckReloadMarker(t.Context(), addr, zone, owner, manifest.Views[1], true, tc.changed)
			if !errors.Is(err, wantErr) {
				t.Fatalf("marker verification: got %v, want %v", err, wantErr)
			}
		})
	}
}

func TestCheckRejectsWrongResponses(t *testing.T) {
	for name, alter := range map[string]func(*dns.Msg){
		"non-authoritative":   func(m *dns.Msg) { m.Authoritative = false },
		"recursion available": func(m *dns.Msg) { m.RecursionAvailable = true },
		"unsolicited OPT": func(m *dns.Msg) {
			if m.IsEdns0() == nil {
				m.SetEdns0(1232, false)
			}
		},
		"extra empty OPT": func(m *dns.Msg) {
			if m.IsEdns0() != nil {
				m.SetEdns0(1232, false)
			}
		},
		"wrong EDNS version": func(m *dns.Msg) {
			if opt := m.IsEdns0(); opt != nil {
				opt.SetVersion(1)
			}
		},
		"wrong UDP size": func(m *dns.Msg) {
			if opt := m.IsEdns0(); opt != nil {
				opt.SetUDPSize(4096)
			}
		},
		"duplicate ECS": func(m *dns.Msg) {
			if opt := m.IsEdns0(); opt != nil {
				opt.Option = append(opt.Option, opt.Option[0])
			}
		},
		"truncated": func(m *dns.Msg) { m.Truncated = true },
		"wrong ECS view": func(m *dns.Msg) {
			if m.IsEdns0() != nil && m.Question[0].Name == "probe."+root {
				m.Answer[0].(*dns.A).A = net.ParseIP("192.0.2.2")
			}
		},
		"missing OPT": func(m *dns.Msg) { m.Extra = nil },
		"no ECS echo": func(m *dns.Msg) {
			if opt := m.IsEdns0(); opt != nil {
				opt.Option = nil
			}
		},
		"root TXT leaked": func(m *dns.Msg) {
			if m.Question[0].Name == backup && m.Question[0].Qtype == dns.TypeTXT {
				m.Answer[0].(*dns.TXT).Txt = []string{"z0000.example.test"}
			}
		},
		"broken chain": func(m *dns.Msg) {
			if m.Question[0].Name == "multi."+backup {
				m.Answer[1].(*dns.CNAME).Target = "probe." + root
			}
		},
		"NODATA for NXDOMAIN": func(m *dns.Msg) { m.Rcode = dns.RcodeSuccess },
		"NODATA without SOA": func(m *dns.Msg) {
			if m.Rcode == dns.RcodeSuccess {
				m.Ns = nil
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			if err := Check(t.Context(), serve(t, alter), "udp", manifest, true); err == nil {
				t.Fatal("accepted incorrect response")
			}
		})
	}
}
