package dnsutil

import (
	"errors"
	"net/netip"
	"strings"

	"codeberg.org/miekg/dns"
	"codeberg.org/miekg/dns/pkg/dnsnet"
)

const (
	// ECSDefaultV4Prefix and ECSDefaultV6Prefix are the SOURCE PREFIX-LENGTH
	// values applied when a client subnet is specified without an explicit
	// prefix, matching the Google Public DNS edns_client_subnet defaults.
	ECSDefaultV4Prefix = 24
	ECSDefaultV6Prefix = 56
)

// ParseECSParam parses an "<ip>[/<prefix>]" client-subnet string (the
// application/dns-json edns_client_subnet parameter) into a query-form
// EDNS Client Subnet option. When the prefix is omitted it defaults to /24
// for an IPv4 address and /56 for an IPv6 address. Host bits beyond the
// source prefix are masked to zero so the option is not rejected as
// malformed by ClassifyECS. It reports ok=false for an unparseable value.
func ParseECSParam(s string) (*dns.SUBNET, bool) {
	var p netip.Prefix
	if strings.Contains(s, "/") {
		pp, err := netip.ParsePrefix(s)
		if err != nil {
			return nil, false
		}
		p = pp
	} else {
		addr, err := netip.ParseAddr(s)
		if err != nil {
			return nil, false
		}
		addr = addr.Unmap()
		bits := ECSDefaultV4Prefix
		if addr.Is6() {
			bits = ECSDefaultV6Prefix
		}
		p = netip.PrefixFrom(addr, bits)
	}
	opt := BuildQueryECS(p)
	if opt == nil {
		return nil, false
	}
	return opt, true
}

// BuildQueryECS constructs a query-form EDNS Client Subnet option (RFC 7871)
// for the client subnet p. The prefix's host bits are masked to zero (the
// classifier rejects an option whose bits are set beyond SOURCE PREFIX-LENGTH)
// and SCOPE PREFIX-LENGTH is 0, as required for a query option. It returns nil
// for an invalid prefix. The FAMILY and address width are derived from the
// prefix's address, the single point where ECS family shape is built.
func BuildQueryECS(p netip.Prefix) *dns.SUBNET {
	if !p.IsValid() {
		return nil
	}
	masked := p.Masked()
	addr := masked.Addr().Unmap()
	family := uint16(2)
	if addr.Is4() {
		family = 1
	}
	// Reject a prefix whose length exceeds the family's address width — e.g. a
	// v4-mapped IPv6 input like ::ffff:198.51.100.0/120 unmaps to IPv4 but
	// keeps Netmask 120, which ClassifyECS would later reject as
	// malformed (and silently discard). Catch it here so the caller returns a
	// 400 instead of injecting an option the server drops.
	if int(masked.Bits()) > familyBits(family) {
		return nil
	}
	return &dns.SUBNET{
		Family:  family,
		Netmask: uint8(masked.Bits()),
		Scope:   0,
		Address: addr,
	}
}

// wireECS decodes an ECS option keeping what ClassifyECS must see. The library's
// decoder silently drops ADDRESS octets beyond SOURCE PREFIX-LENGTH, which RFC
// 7871 requires to be zero, and rejects the message when some are missing.
// UnpackRequest replaces it with the plain SUBNET it embeds.
type wireECS struct {
	dns.SUBNET
}

func init() {
	dns.CodeToRR[dns.CodeSUBNET] = func() dns.EDNS0 { return new(wireECS) }
	// Unused here, and the library rejects its valid 4-octet form (RFC 9664).
	delete(dns.CodeToRR, dns.CodeUPDATELEASE)
}

// Type implements dns.Typer.
func (e *wireECS) Type() uint16 { return dns.CodeSUBNET }

// Pack implements dns.Packer. A decoded option is never packed in this form.
func (e *wireECS) Pack(msg []byte, _ int) (int, error) {
	return len(msg), errors.New("dnsutil: undecoded ECS option")
}

// Unpack implements dns.Packer.
func (e *wireECS) Unpack(s *dnsnet.String) error {
	var addr []byte
	if !s.ReadUint16(&e.Family) || !s.ReadUint8(&e.Netmask) || !s.ReadUint8(&e.Scope) ||
		!s.ReadBytes(&addr, len(s.String)) {
		return errors.New("dnsutil: ECS option too short")
	}
	bits := familyBits(e.Family)
	if e.Family == 0 {
		if e.Netmask != 0 {
			return errors.New("dnsutil: ECS prefix without a family")
		}
		e.Address = netip.IPv4Unspecified()
		return nil
	}
	if bits == 0 || int(e.Netmask) > bits || int(e.Scope) > bits {
		return errors.New("dnsutil: bad ECS family or prefix length")
	}
	full := make([]byte, bits/8)
	copy(full, addr)
	e.Address, _ = netip.AddrFromSlice(full)
	return nil
}

// ECSClass is the handler-layer classification of an EDNS Client Subnet
// option found in a query (RFC 7871). A distinct type (rather than bools)
// keeps call sites explicit and prevents silent misclassification.
type ECSClass int

const (
	// ECSMalformed is the zero value on purpose: anything the classifier
	// does not positively recognize is denied by default.
	ECSMalformed ECSClass = iota
	// ECSValid means the option carries a usable client subnet; the geo
	// lookup address returned alongside is meaningful only for this class.
	ECSValid
	// ECSOptOut means the client sent SOURCE PREFIX-LENGTH 0 to opt out of
	// subnet-based answers (the `dig +subnet=0` form).
	ECSOptOut
)

// familyBits returns the address width in bits for an ECS FAMILY, or 0 for
// families outside the RFC 7871 address registry. Single source of
// family-shape truth for this file.
func familyBits(family uint16) int {
	switch family {
	case 1:
		return 32 // IPv4
	case 2:
		return 128 // IPv6
	}
	return 0
}

// ClassifyECS classifies a query's ECS option per RFC 7871 section 7.1.1 and
// returns the geo-lookup address for ECSValid options (zero netip.Addr
// otherwise). It is a total function: every representable input — including
// directly-constructed values that dns msg unpacking would reject — yields a
// classification without panicking. Malformed checks take precedence over
// the opt-out classification.
func ClassifyECS(e *dns.SUBNET) (ECSClass, netip.Addr) {
	if e == nil {
		return ECSMalformed, netip.Addr{}
	}
	// RFC 7871 mandates SCOPE PREFIX-LENGTH 0 in queries.
	if e.Scope != 0 {
		return ECSMalformed, netip.Addr{}
	}

	// FAMILY 0 is only well-formed as the opt-out shape: prefix 0 and an
	// all-zero (or absent) address. The library's
	// unpack delivers FAMILY 0 addresses as 0.0.0.0.
	if e.Family == 0 {
		if e.Netmask == 0 && (!e.Address.IsValid() || e.Address.Unmap().IsUnspecified()) {
			return ECSOptOut, netip.Addr{}
		}
		return ECSMalformed, netip.Addr{}
	}

	bits := familyBits(e.Family)
	if bits == 0 || int(e.Netmask) > bits {
		return ECSMalformed, netip.Addr{}
	}

	// An absent address carries no non-zero bits: opt-out for prefix 0,
	// malformed for any longer prefix (no bits to cover it).
	if !e.Address.IsValid() {
		if e.Netmask == 0 {
			return ECSOptOut, netip.Addr{}
		}
		return ECSMalformed, netip.Addr{}
	}

	// A directly constructed option may pair any address with any family, so
	// check rather than trusting unpack invariants.
	addr, ok := familyAddr(e.Family, e.Address)
	if !ok {
		return ECSMalformed, netip.Addr{}
	}
	// RFC 7871: address bits beyond SOURCE PREFIX-LENGTH must be zero.
	// Masked zeroes them, so any difference means a stray bit was set. With
	// prefix 0 every bit is beyond the prefix, making a non-zero address
	// malformed rather than opt-out.
	if netip.PrefixFrom(addr, int(e.Netmask)).Masked().Addr() != addr {
		return ECSMalformed, netip.Addr{}
	}
	if e.Netmask == 0 {
		return ECSOptOut, netip.Addr{}
	}
	// Unmap canonicalizes a v4-mapped FAMILY 2 address into plain IPv4,
	// keeping byte-equivalence with the source-IP path (addrFromRemote also
	// unmaps) so geo lookups see one canonical form per subnet.
	return ECSValid, addr.Unmap()
}

// EchoECS builds the response ECS option for a query option q: FAMILY,
// SOURCE PREFIX-LENGTH and ADDRESS are echoed verbatim and SCOPE
// PREFIX-LENGTH is set to scope (RFC 7871 section 7.1.3). The returned
// option is a new value; q is left unchanged.
func EchoECS(q *dns.SUBNET, scope uint8) *dns.SUBNET {
	resp := &dns.SUBNET{
		Family:  q.Family,
		Netmask: q.Netmask,
		Scope:   scope,
		Address: q.Address,
	}
	if !q.Address.IsValid() {
		// A directly-constructed opt-out option may carry no address. The zero
		// address has the same empty wire form and renders sensibly as text.
		switch q.Family {
		case 1:
			resp.Address = netip.IPv4Unspecified()
		case 2:
			resp.Address = netip.IPv6Unspecified()
		}
	}
	return resp
}

// ECSOption returns e as an option that can be packed. The library decodes the
// FAMILY 0 opt-out (dig +subnet=0) but refuses to encode it, so that one is
// spelled out: FAMILY 0, SOURCE and SCOPE PREFIX-LENGTH 0, no address.
func ECSOption(e *dns.SUBNET) dns.RR {
	if e.Family == 0 {
		return &dns.ERFC3597{EDNS0Code: dns.CodeSUBNET, Code: "00000000"}
	}
	return e
}

// familyAddr returns addr in the width the family dictates. A mismatch (an IPv4
// address with FAMILY 2, or an IPv6 address that is not IPv4-mapped with FAMILY
// 1) reports !ok.
func familyAddr(family uint16, addr netip.Addr) (netip.Addr, bool) {
	if family == 1 {
		addr = addr.Unmap()
	}
	return addr, addr.BitLen() == familyBits(family)
}
