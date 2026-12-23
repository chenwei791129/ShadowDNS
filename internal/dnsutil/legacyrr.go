package dnsutil

import (
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"net/netip"
	"strconv"
	"strings"

	"codeberg.org/miekg/dns"
	"codeberg.org/miekg/dns/pkg/dnsnet"
)

// RR types the DNS library does not implement but zone files may contain.
const (
	TypeAPL      uint16 = 42  // RFC 3123
	TypeIPSECKEY uint16 = 45  // RFC 4025
	TypeAMTRELAY uint16 = 260 // RFC 8777
)

func init() {
	for t, name := range map[uint16]string{TypeAPL: "APL", TypeIPSECKEY: "IPSECKEY", TypeAMTRELAY: "AMTRELAY"} {
		dns.TypeToRR[t] = func() dns.RR { return &LegacyRR{RRType: t} }
		dns.TypeToString[t] = name
		dns.StringToType[name] = t
	}
	// Names the library dropped, still used in query logs and metric labels.
	for t, name := range map[uint16]string{34: "ATMA", 103: "UNSPEC", 253: "MAILB", 254: "MAILA"} {
		dns.TypeToString[t] = name
		dns.StringToType[name] = t
	}
	dns.TypeToString[0], dns.TypeToString[65535] = "None", "Reserved"
	// The zone parser looks classes up case-sensitively, unlike types.
	for _, name := range []string{"in", "In", "iN", "ch", "Ch", "cH", "hs", "Hs", "hS"} {
		dns.StringToClass[name] = dns.StringToClass[strings.ToUpper(name)]
	}
}

// LegacyRR is a record of one of the types above. ShadowDNS only serves these
// verbatim, so the RDATA is kept as text and wire bytes instead of fields.
type LegacyRR struct {
	Hdr    dns.Header
	RRType uint16
	Rdata  LegacyData
}

// LegacyData is the RDATA of a LegacyRR.
type LegacyData struct {
	Text string
	Wire string
}

func (d LegacyData) Len() int       { return len(d.Wire) }
func (d LegacyData) String() string { return d.Text }

func (rr *LegacyRR) Type() uint16        { return rr.RRType }
func (rr *LegacyRR) Header() *dns.Header { return &rr.Hdr }
func (rr *LegacyRR) Data() dns.RDATA     { return rr.Rdata }
func (rr *LegacyRR) Len() int            { return rr.Hdr.Len() + rr.Rdata.Len() }
func (rr *LegacyRR) Clone() dns.RR       { c := *rr; return &c }

func (rr *LegacyRR) String() string {
	return fmt.Sprintf("%s\t%d\t%s\t%s\t%s", rr.Hdr.Name, rr.Hdr.TTL,
		dns.ClassToString[rr.Hdr.Class], dns.TypeToString[rr.RRType], rr.Rdata.Text)
}

// Compare implements dns.Comparer.
func (rr *LegacyRR) Compare(b dns.RR) int {
	return strings.Compare(rr.Rdata.Wire, b.(*LegacyRR).Rdata.Wire)
}

// Pack implements dns.Packer.
func (rr *LegacyRR) Pack(msg []byte, off int) (int, error) {
	if off+len(rr.Rdata.Wire) > len(msg) {
		return len(msg), errors.New("dnsutil: buffer too small")
	}
	return off + copy(msg[off:], rr.Rdata.Wire), nil
}

// Unpack implements dns.Packer. The text is the RFC 3597 generic form.
func (rr *LegacyRR) Unpack(s *dnsnet.String) error {
	var b []byte
	s.ReadBytes(&b, len(s.String))
	rr.Rdata = LegacyData{Text: fmt.Sprintf(`\# %d %s`, len(b), hex.EncodeToString(b)), Wire: string(b)}
	return nil
}

// Parse implements dns.Parser.
func (rr *LegacyRR) Parse(tokens []string, origin string) error {
	var wire []byte
	var err error
	switch rr.RRType {
	case TypeAPL:
		wire, err = parseAPL(tokens)
	case TypeIPSECKEY:
		wire, err = parseIPSECKEY(tokens, origin)
	case TypeAMTRELAY:
		wire, err = parseAMTRELAY(tokens, origin)
	}
	if err != nil {
		return fmt.Errorf("bad %s RDATA: %w", dns.TypeToString[rr.RRType], err)
	}
	rr.Rdata = LegacyData{Text: strings.Join(tokens, " "), Wire: string(wire)}
	return nil
}

var errFieldCount = errors.New("missing or extra field")

// parseIPSECKEY parses "precedence gateway-type algorithm gateway [key]".
func parseIPSECKEY(tokens []string, origin string) ([]byte, error) {
	if len(tokens) < 4 {
		return nil, errFieldCount
	}
	wire := make([]byte, 3)
	for i := range wire {
		n, err := strconv.ParseUint(tokens[i], 10, 8)
		if err != nil {
			return nil, err
		}
		wire[i] = byte(n)
	}
	gateway, err := parseGateway(&tokens[3], origin, wire[1])
	if err != nil {
		return nil, err
	}
	key, err := base64.StdEncoding.DecodeString(strings.Join(tokens[4:], ""))
	if err != nil {
		return nil, err
	}
	return append(append(wire, gateway...), key...), nil
}

// parseAMTRELAY parses "precedence discovery-optional relay-type relay".
func parseAMTRELAY(tokens []string, origin string) ([]byte, error) {
	if len(tokens) != 4 {
		return nil, errFieldCount
	}
	precedence, err := strconv.ParseUint(tokens[0], 10, 8)
	if err != nil {
		return nil, err
	}
	discovery, err := strconv.ParseUint(tokens[1], 10, 1)
	if err != nil {
		return nil, err
	}
	relayType, err := strconv.ParseUint(tokens[2], 10, 7)
	if err != nil {
		return nil, err
	}
	relay, err := parseGateway(&tokens[3], origin, byte(relayType))
	if err != nil {
		return nil, err
	}
	return append([]byte{byte(precedence), byte(discovery<<7 | relayType)}, relay...), nil
}

// parseGateway parses the gateway field shared by IPSECKEY and AMTRELAY. The
// token is updated in place when a relative host name is completed, so the
// record's text shows the absolute name.
func parseGateway(token *string, origin string, gatewayType byte) ([]byte, error) {
	switch gatewayType {
	case 0:
		if *token != "." {
			return nil, errors.New("gateway must be . for type 0")
		}
		return nil, nil
	case 1, 2:
		addr, err := netip.ParseAddr(*token)
		if err != nil {
			return nil, err
		}
		if addr.Is4() != (gatewayType == 1) {
			return nil, errors.New("gateway address family mismatch")
		}
		return addr.AsSlice(), nil
	case 3:
		switch name := *token; {
		case name == "@":
			*token = Fqdn(origin)
		case Fqdn(name) != name && origin == ".":
			*token = Fqdn(name)
		case Fqdn(name) != name:
			*token = name + "." + Fqdn(origin)
		}
		return packName(*token)
	default:
		return nil, errors.New("unknown gateway type")
	}
}

// parseAPL parses any number of "[!]family:address/prefix" items.
func parseAPL(tokens []string) ([]byte, error) {
	var wire []byte
	for _, token := range tokens {
		item, negate := strings.CutPrefix(token, "!")
		family, cidr, ok := strings.Cut(item, ":")
		prefix, err := netip.ParsePrefix(cidr)
		if !ok || err != nil {
			return nil, fmt.Errorf("bad address prefix %q", token)
		}
		addr := prefix.Addr()
		validFamily := family == "1" && addr.Is4() || family == "2" && addr.Is6()
		if prefix.Masked() != prefix || !validFamily {
			return nil, fmt.Errorf("bad address prefix %q", token)
		}
		// RFC 3123: trailing zero octets are omitted.
		b := addr.AsSlice()
		for len(b) > 0 && b[len(b)-1] == 0 {
			b = b[:len(b)-1]
		}
		n := byte(len(b))
		if negate {
			n |= 0x80
		}
		wire = append(wire, 0, family[0]-'0', byte(prefix.Bits()), n)
		wire = append(wire, b...)
	}
	return wire, nil
}
