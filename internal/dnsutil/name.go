package dnsutil

import (
	"errors"
	"strings"
)

// Domain names are held in RFC 1035 presentation form throughout ShadowDNS: a
// byte that would be ambiguous inside a label is escaped, so the single label
// "x.a" is `x\.a` and never collides with the two labels "x" and "a". The DNS
// library joins raw label bytes with dots instead, so names are converted here
// at the wire boundary (see wire.go).

const (
	maxLabelLen    = 63
	maxNameWireLen = 255
	msgHeaderSize  = 12
)

var errBadName = errors.New("dnsutil: invalid domain name")

// isPlainLabelByte reports whether c appears unescaped in presentation form.
func isPlainLabelByte(c byte) bool {
	if c <= ' ' || c > '~' {
		return false
	}
	switch c {
	case '.', '\'', '@', ';', '(', ')', '"', '\\':
		return false
	}
	return true
}

// unescape decodes the escape sequence at s[i] (a backslash) and returns the
// byte it stands for and the length of the sequence, or 0 when it is malformed.
func unescape(s string, i int) (byte, int) {
	if i+1 >= len(s) {
		return 0, 0
	}
	isDigit := func(c byte) bool { return c >= '0' && c <= '9' }
	if i+3 < len(s) && isDigit(s[i+1]) && isDigit(s[i+2]) && isDigit(s[i+3]) {
		return (s[i+1]-'0')*100 + (s[i+2]-'0')*10 + (s[i+3] - '0'), 4
	}
	return s[i+1], 2
}

// Unescape decodes every escape sequence in s, as found in zone file text.
func Unescape(s string) string {
	if !HasEscape(s) {
		return s
	}
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c == '\\' {
			if u, n := unescape(s, i); n > 0 {
				c = u
				i += n - 1
			}
		}
		b.WriteByte(c)
	}
	return b.String()
}

// packName encodes the presentation-form name s as uncompressed wire labels. A
// missing trailing dot is implied.
func packName(s string) ([]byte, error) {
	if s == "." {
		return []byte{0}, nil
	}
	wire := make([]byte, 1, len(s)+2)
	start := 0 // offset of the current label's length byte
	endLabel := func() error {
		n := len(wire) - start - 1
		if n == 0 || n > maxLabelLen {
			return errBadName
		}
		wire[start] = byte(n)
		start = len(wire)
		wire = append(wire, 0)
		return nil
	}
	for i := 0; i < len(s); {
		switch s[i] {
		case '.':
			if err := endLabel(); err != nil {
				return nil, err
			}
			i++
		case '\\':
			c, n := unescape(s, i)
			if n == 0 {
				return nil, errBadName
			}
			wire = append(wire, c)
			i += n
		default:
			wire = append(wire, s[i])
			i++
		}
	}
	if len(wire)-start > 1 || start == 0 {
		if err := endLabel(); err != nil {
			return nil, err
		}
	}
	if len(wire) > maxNameWireLen {
		return nil, errBadName
	}
	return wire, nil
}

// presentName renders the wire name at off in msg in presentation form. name is
// the library's rendering of the same bytes: it is returned as is when no label
// needs escaping, which keeps the common case allocation free. The library
// already validated the name, so its labels and pointers are in bounds.
func presentName(msg []byte, off int, name string) string {
	escape := false
	walkLabels(msg, off, func(label []byte) {
		for _, c := range label {
			if !isPlainLabelByte(c) {
				escape = true
			}
		}
	})
	if !escape {
		return name
	}
	return renderName(msg, off)
}

// renderName builds the presentation form of the validated wire name at off.
func renderName(msg []byte, off int) string {
	if msg[off] == 0 {
		return "."
	}
	var b strings.Builder
	walkLabels(msg, off, func(label []byte) {
		for _, c := range label {
			switch {
			case isPlainLabelByte(c):
				b.WriteByte(c)
			case c < ' ' || c > '~':
				b.Write([]byte{'\\', '0' + c/100, '0' + c/10%10, '0' + c%10})
			default:
				b.Write([]byte{'\\', c})
			}
		}
		b.WriteByte('.')
	})
	return b.String()
}

// walkLabels calls fn for every label of the validated wire name at off.
func walkLabels(msg []byte, off int, fn func(label []byte)) {
	for {
		n := int(msg[off])
		switch {
		case n == 0:
			return
		case n&0xC0 == 0xC0:
			off = (n&0x3F)<<8 | int(msg[off+1])
		default:
			fn(msg[off+1 : off+1+n])
			off += 1 + n
		}
	}
}

// NormalizeName validates name (a missing trailing dot is implied) and returns
// it in the exact presentation form a name read from the wire has, so raw
// control bytes come back escaped.
func NormalizeName(name string) (string, bool) {
	wire, err := packName(name)
	if err != nil {
		return "", false
	}
	return renderName(wire, 0), true
}

// NextLabel returns the offset of the label after the one starting at offset in
// s, and whether the end of the name was reached. An escaped dot does not end a
// label.
func NextLabel(s string, offset int) (next int, end bool) {
	for i := offset; i < len(s)-1; i++ {
		switch s[i] {
		case '\\':
			i++
		case '.':
			return i + 1, false
		}
	}
	return len(s), true
}

// Fqdn returns name with a trailing dot. An escaped trailing dot is part of the
// last label and does not count.
func Fqdn(name string) string {
	if prefix, ok := strings.CutSuffix(name, "."); ok {
		slashes := len(prefix) - len(strings.TrimRight(prefix, `\`))
		if slashes%2 == 0 {
			return name
		}
	}
	return name + "."
}
