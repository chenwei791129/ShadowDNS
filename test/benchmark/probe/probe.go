// Package probe checks the synthetic dataset through the server's DNS endpoint.
package probe

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"slices"
	"strings"

	"github.com/miekg/dns"

	"github.com/chenwei791129/ShadowDNS/test/benchmark/dataset"
)

const (
	root    = "z0000.example.test."
	backup  = "z0001.example.test."
	udpSize = 1232
)

// ErrInvalidAnswer distinguishes a bad DNS answer from a failed exchange.
var ErrInvalidAnswer = errors.New("invalid DNS answer")

// ErrInvalidPrefix indicates a malformed synthetic ECS prefix, not a DNS failure.
var ErrInvalidPrefix = errors.New("invalid IPv4 ECS prefix")

func parseSubnet(prefix string) (*dns.EDNS0_SUBNET, error) {
	p, err := netip.ParsePrefix(prefix)
	if err != nil || !p.Addr().Is4() || p.Bits() == 0 {
		return nil, ErrInvalidPrefix
	}
	return &dns.EDNS0_SUBNET{Code: dns.EDNS0SUBNET, Family: 1,
		SourceNetmask: uint8(p.Bits()), Address: p.Masked().Addr().AsSlice()}, nil
}

// Ready makes one UDP attempt without ECS. The runner controls retries and deadlines.
func Ready(ctx context.Context, addr string, m dataset.Manifest) error {
	return ready(ctx, addr, m, dns.Client{Net: "udp"})
}

func ready(ctx context.Context, addr string, m dataset.Manifest, client dns.Client) error {
	if len(m.Views) == 0 {
		return errors.New("no views in manifest")
	}
	conn, err := client.DialContext(ctx, addr)
	if err != nil {
		return fmt.Errorf("dial readiness probe: %w", err)
	}
	defer func() { _ = conn.Close() }()
	// Before the server binds, the OS can give the probe its own destination port.
	if conn.LocalAddr().String() == conn.RemoteAddr().String() {
		return errors.New("readiness probe dialed itself")
	}
	q := direct(root, m.Views[len(m.Views)-1].ProbeA)
	req := new(dns.Msg).SetQuestion(q.name, q.qtype)
	resp, _, err := client.ExchangeWithConnContext(ctx, req, conn)
	return q.checkResponse(req, resp, nil, err)
}

// Check samples the fallback view and, when enabled, every synthetic ECS prefix.
func Check(ctx context.Context, addr, transport string, m dataset.Manifest, ecs bool) error {
	if len(m.Views) == 0 {
		return errors.New("no views in manifest")
	}
	fallback := m.Views[len(m.Views)-1]
	fallback.ECS = ""
	if err := checkView(ctx, addr, transport, fallback, nil); err != nil || !ecs {
		return err
	}
	for _, v := range m.Views {
		subnet, err := parseSubnet(v.ECS)
		if err != nil {
			return fmt.Errorf("%s: %w %q", v.Name, err, v.ECS)
		}
		if err := checkView(ctx, addr, transport, v, subnet); err != nil {
			return err
		}
	}
	return nil
}

// CheckReloadMarker expects a view-specific TXT or an authoritative NXDOMAIN.
func CheckReloadMarker(ctx context.Context, addr, zone, owner string, v dataset.View, ecs, changed bool) error {
	var subnet *dns.EDNS0_SUBNET
	if ecs {
		var err error
		subnet, err = parseSubnet(v.ECS)
		if err != nil {
			return err
		}
	}
	q := query{name: owner + "." + zone + ".", qtype: dns.TypeTXT}
	if changed {
		q.answer = []string{fmt.Sprintf("%s 300 IN TXT %q", q.name, v.Name+"-"+zone)}
	} else {
		q.rcode = dns.RcodeNameError
		q.authority = []string{soa(zone+".", 60)}
	}
	return q.check(ctx, addr, "udp", subnet)
}

// QueriesPerView is the expected counter increment for each group in Check.
func QueriesPerView() int { return len(viewQueries("")) }

func viewQueries(ip string) []query {
	// Both modes must give the same logical answers, including the backup TXT override.
	return append(scenarios(root, ip), scenarios(backup, ip)...)
}

func checkView(ctx context.Context, addr, transport string, v dataset.View, subnet *dns.EDNS0_SUBNET) error {
	for _, q := range viewQueries(v.ProbeA) {
		if err := q.check(ctx, addr, transport, subnet); err != nil {
			return fmt.Errorf("%s ECS=%q: %w", v.Name, v.ECS, err)
		}
	}
	return nil
}

type query struct {
	name      string
	qtype     uint16
	rcode     int
	answer    []string
	authority []string
}

func direct(zone, ip string) query {
	name := "probe." + zone
	return query{name, dns.TypeA, dns.RcodeSuccess, []string{name + " 300 IN A " + ip}, nil}
}

func soa(zone string, ttl int) string {
	return fmt.Sprintf("%s %d IN SOA ns.%s hostmaster.%s 1 3600 600 86400 60", zone, ttl, zone, zone)
}

func scenarios(zone, ip string) []query {
	a := direct(zone, ip)
	single := "single." + zone + " 300 IN CNAME " + a.name
	multi := "multi." + zone + " 300 IN CNAME single." + zone
	negative := []string{soa(zone, 60)} // RFC 2308 caps the authority SOA TTL.
	return []query{
		a,
		{"single." + zone, dns.TypeA, 0, []string{single, a.answer[0]}, nil},
		{"multi." + zone, dns.TypeA, 0, []string{multi, single, a.answer[0]}, nil},
		{"missing0." + zone, dns.TypeA, dns.RcodeNameError, nil, negative},
		{"ipv6." + zone, dns.TypeA, 0, nil, negative},
		{"host0.wild." + zone, dns.TypeA, 0, []string{"host0.wild." + zone + " 300 IN A 198.51.100.2"}, nil},
		{"ipv6." + zone, dns.TypeAAAA, 0, []string{"ipv6." + zone + " 300 IN AAAA 2001:db8::1"}, nil},
		{zone, dns.TypeTXT, 0, []string{zone + ` 300 IN TXT "` + strings.TrimSuffix(zone, ".") + `"`}, nil},
		{zone, dns.TypeMX, 0, []string{zone + " 300 IN MX 10 ns." + zone}, nil},
		{zone, dns.TypeNS, 0, []string{zone + " 300 IN NS ns." + zone}, nil},
		{zone, dns.TypeSOA, 0, []string{soa(zone, 300)}, nil},
	}
}

func (q query) check(ctx context.Context, addr, transport string, subnet *dns.EDNS0_SUBNET) error {
	req := new(dns.Msg).SetQuestion(q.name, q.qtype)
	if subnet != nil {
		opt := req.SetEdns0(udpSize, false).IsEdns0()
		opt.Option = []dns.EDNS0{subnet}
	}
	client := dns.Client{Net: transport}
	resp, _, err := client.ExchangeContext(ctx, req, addr)
	return q.checkResponse(req, resp, subnet, err)
}

func (q query) checkResponse(req, resp *dns.Msg, subnet *dns.EDNS0_SUBNET, err error) error {
	if err != nil {
		if errors.Is(err, dns.ErrId) {
			err = fmt.Errorf("%w: %w", ErrInvalidAnswer, err)
		}
		return fmt.Errorf("%s %s: %w", q.name, dns.TypeToString[q.qtype], err)
	}
	if err := q.validate(req, resp, subnet); err != nil {
		return fmt.Errorf("%s %s: %w: %w", q.name, dns.TypeToString[q.qtype], ErrInvalidAnswer, err)
	}
	return nil
}

func (q query) validate(req, resp *dns.Msg, subnet *dns.EDNS0_SUBNET) error {
	if !resp.Response || !resp.Authoritative || resp.RecursionAvailable || resp.Truncated || resp.Opcode != dns.OpcodeQuery || !slices.Equal(resp.Question, req.Question) {
		return fmt.Errorf("invalid authoritative response: %s", resp)
	}
	if resp.Rcode != q.rcode {
		return fmt.Errorf("rcode %d, want %d", resp.Rcode, q.rcode)
	}
	if err := validateEDNS(resp, subnet); err != nil {
		return err
	}
	if err := match(resp.Answer, q.answer); err != nil {
		return fmt.Errorf("answer: %w", err)
	}
	if len(q.authority) != 0 {
		if err := match(resp.Ns, q.authority); err != nil {
			return fmt.Errorf("authority: %w", err)
		}
	}
	return nil
}

func validateEDNS(resp *dns.Msg, subnet *dns.EDNS0_SUBNET) error {
	var opt *dns.OPT
	for _, rr := range resp.Extra {
		if o, ok := rr.(*dns.OPT); ok {
			if subnet == nil || opt != nil {
				return errors.New("unexpected or duplicate OPT")
			}
			opt = o
		}
	}
	if subnet == nil {
		return nil
	}
	if opt == nil || opt.Version() != 0 || opt.UDPSize() != udpSize {
		return errors.New("missing or incorrect OPT")
	}
	return validateECS(opt, subnet)
}

func validateECS(opt *dns.OPT, subnet *dns.EDNS0_SUBNET) error {
	var echo *dns.EDNS0_SUBNET
	for _, option := range opt.Option {
		if e, ok := option.(*dns.EDNS0_SUBNET); ok {
			if echo != nil {
				return errors.New("duplicate ECS echo")
			}
			echo = e
		}
	}
	if echo == nil || echo.Family != subnet.Family || !echo.Address.Equal(subnet.Address) ||
		echo.SourceNetmask != subnet.SourceNetmask || echo.SourceScope != subnet.SourceNetmask {
		return errors.New("missing or incorrect ECS echo")
	}
	return nil
}

func match(got []dns.RR, want []string) error {
	if len(got) != len(want) {
		return fmt.Errorf("got %v, want %v", got, want)
	}
	// Expected records are distinct; CNAME chains need not arrive in order.
	for _, line := range want {
		rr, err := dns.NewRR(line)
		if err != nil {
			return fmt.Errorf("expected RR %q: %w", line, err)
		}
		if !slices.ContainsFunc(got, func(r dns.RR) bool {
			return r.Header().Ttl == rr.Header().Ttl && dns.IsDuplicate(r, rr)
		}) {
			return fmt.Errorf("missing %s in %v", line, got)
		}
	}
	return nil
}
