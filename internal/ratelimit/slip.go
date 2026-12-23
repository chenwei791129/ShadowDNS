package ratelimit

import "codeberg.org/miekg/dns"

// slipAction maps the slip parameter and an account's 1-based over-limit
// counter to the enforcement action:
//
//   - slip == 0 : every over-limit response is dropped.
//   - slip == 1 : every over-limit response is truncated (TC=1).
//   - slip == n : every nth over-limit response is truncated, the rest dropped.
//
// The first over-limit response (count == 1) is truncated, so a slip of 2 over
// four responses yields truncate, drop, truncate, drop.
func slipAction(slip int, count uint32) Action {
	if slip <= 0 {
		return Drop
	}
	if (count-1)%uint32(slip) == 0 {
		return Slip
	}
	return Drop
}

// truncateResponse rewrites m in place into a minimal TC=1 truncation: the
// answer, authority, and additional sections are cleared, but the OPT echo
// is kept in the header fields and pseudo section. The rcode and question are
// preserved so a legitimate resolver retries the same query over TCP.
func truncateResponse(m *dns.Msg) {
	m.Answer, m.Ns, m.Extra = nil, nil, nil
	m.Truncated = true
	m.Data = m.Data[:0] // drop the packed full response
}
