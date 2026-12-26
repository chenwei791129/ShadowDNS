package server

import (
	"encoding/hex"
	"fmt"
	"net"
	"net/netip"
	"time"

	"codeberg.org/miekg/dns"
	"codeberg.org/miekg/dns/rdata"

	"github.com/chenwei791129/ShadowDNS/internal/alias"
	"github.com/chenwei791129/ShadowDNS/internal/cookie"
	"github.com/chenwei791129/ShadowDNS/internal/dnsutil"
	"github.com/chenwei791129/ShadowDNS/internal/metrics"
	"github.com/chenwei791129/ShadowDNS/internal/querylog"
	"github.com/chenwei791129/ShadowDNS/internal/ratelimit"
	"github.com/chenwei791129/ShadowDNS/internal/transfer"
	"github.com/chenwei791129/ShadowDNS/internal/zone"
)

// queryOpt is the result of the single per-query EDNS0 OPT parse. It feeds
// response assembly, UDP payload sizing, and query-log extraction so the
// hot path never iterates the options more than once.
type queryOpt struct {
	present bool
	version uint8
	udpSize uint16
	do      bool
	// cookie points at the first COOKIE option in the OPT record (RFC 7873
	// §5.2 first-wins); nil when absent. The Cookie field is hex-encoded by
	// the DNS library, so its raw byte length is len(Cookie)/2.
	cookie *dns.COOKIE
	// respCookie is the hex-encoded full COOKIE option payload (client
	// cookie echo + fresh RFC 9018 server cookie) to emit in the response.
	// Empty when the query carried no valid COOKIE option.
	respCookie string
	// ecs points at the first ECS option in the OPT record (first-wins,
	// mirroring the COOKIE rule); nil when absent. It is always extracted
	// regardless of the --ecs-enable state — whether it is used is the
	// handler's decision, keeping this parse function configuration-free.
	ecs *dns.SUBNET
	// respECS is the ECS option to emit in the response (echo of the query
	// option with the scope set); nil when the response carries none.
	respECS *dns.SUBNET
	// rrl points at this query's rate-limit response writer, or nil when rate
	// limiting is disabled. It is captured when the writer is installed and
	// assigned once qo exists, so replyWithAnswer can set a wildcard account
	// name override on it. Never dereferenced without a nil check.
	rrl *ratelimit.ResponseWriter
	// rrlWildcardOwner is the lookup-key-folded wildcard owner ("*.<origin>")
	// for a wildcard-synthesized positive answer, or empty for any other
	// answer. When non-empty it becomes the RRL account name for the response
	// so distinct labels under one wildcard aggregate into a single account.
	rrlWildcardOwner string
}

// parseQueryOpt extracts the EDNS0 OPT record fields from req in one pass.
// It never touches req.Question, so it is safe to call
// before the question-count check.
func parseQueryOpt(req *dns.Msg) queryOpt {
	// The library folds the OPT record into the message header fields; a
	// decoded OPT always leaves UDPSize at 512 or more, its absence at 0.
	if req.UDPSize == 0 {
		return queryOpt{}
	}
	qo := queryOpt{
		present: true,
		version: req.Version,
		udpSize: req.UDPSize,
		do:      req.Security,
	}
	for _, o := range req.Pseudo {
		switch v := o.(type) {
		case *dns.COOKIE:
			if qo.cookie == nil {
				qo.cookie = v
			}
		case *dns.SUBNET:
			if qo.ecs == nil {
				qo.ecs = v
			}
		}
	}
	return qo
}

// ednsUDPSize is the UDP payload size the server advertises in every OPT
// record it sends. 1232 follows DNS Flag Day 2020 and matches the BIND 9.18
// edns-udp-size default, avoiding IPv6 fragmentation. The OPT Udp field
// carries the sender's own receive capability, so the client's advertised
// size is deliberately not echoed.
const ednsUDPSize = 1232

// attachOPT puts the response OPT record (version 0, UDP payload size 1232) on m
// when the query carried one, per RFC 6891. It is the single assembly point for
// response EDNS content. The library emits the OPT because UDPSize is set, and
// encodes extended rcodes (e.g. BADVERS) in it. m comes from dnsutil.Reply, so
// its other EDNS fields and options are already cleared.
func attachOPT(m *dns.Msg, qo queryOpt) {
	if !qo.present {
		return
	}
	m.UDPSize = ednsUDPSize
	if qo.respCookie != "" {
		m.Pseudo = append(m.Pseudo, &dns.COOKIE{Cookie: qo.respCookie})
	}
	if qo.respECS != nil {
		m.Pseudo = append(m.Pseudo, dnsutil.ECSOption(qo.respECS))
	}
}

// protocolReporter is implemented by transport writers that know their own
// transport label (e.g. the DoH synthetic writer's Protocol() == "doh"). When
// the writer implements it, its label overrides the UDP/TCP socket detection
// for the per-query proto metric — a non-UDP synthetic writer is otherwise
// indistinguishable from a TCP writer.
type protocolReporter interface {
	Protocol() string
}

// protoFromWriter resolves the metrics proto label: the writer's own transport
// label when it reports one, else "udp"/"tcp" from the socket type.
func protoFromWriter(w dnsutil.ResponseWriter) string {
	if pr, ok := w.(protocolReporter); ok {
		return pr.Protocol()
	}
	if dnsutil.IsUDP(w) {
		return "udp"
	}
	return "tcp"
}

// Handle answers one decoded UDP, TCP, or DoH query. The response is built
// on req itself, so the caller must not use req afterwards.
func (s *Server) Handle(w dnsutil.ResponseWriter, req *dns.Msg) {
	var mw *metrics.ResponseWriter
	var clientIP netip.Addr
	viewLabel := "refused"

	// realW is the underlying writer used for transport detection in the
	// metrics defer; it stays the real writer even after the rate-limit and
	// metrics wrappers are installed.
	realW := w

	// Install the rate-limit wrapper just outside the real writer so it sees
	// the final response, but inside the metrics wrapper so a dropped response
	// is still observed by metrics (which count the produced response; RRL
	// actions are tracked by the limiter's own counters). A single atomic load
	// pins this query to one limiter generation even if a reload swaps it.
	// rlWriter is captured here (before qo exists) so it can be stored on qo
	// once parseQueryOpt runs below; replyWithAnswer uses it to set the
	// wildcard account-name override for wildcard-synthesized answers.
	var rlWriter *ratelimit.ResponseWriter
	if limiter := s.RateLimiter.Load(); limiter != nil {
		rlWriter = ratelimit.NewResponseWriter(w, limiter)
		w = rlWriter
	}

	if s.Metrics != nil {
		mw = metrics.NewResponseWriter(w, s.Metrics, "refused", time.Now())
		w = mw

		// Read before the response is built on req.
		qtypeStr := "unknown"
		if len(req.Question) == 1 {
			if name, ok := dns.TypeToString[dns.RRToType(req.Question[0])]; ok {
				qtypeStr = name
			}
		}
		defer func() {
			proto := protoFromWriter(realW)
			s.Metrics.RecordRequest(proto, addrFamily(clientIP), qtypeStr, viewLabel)
		}()
	}

	// Recover from any panic so the server never crashes.
	defer func() {
		if r := recover(); r != nil {
			if s.Metrics != nil {
				s.Metrics.RecordPanic()
			}
			s.Logger.Sugar().Errorw("panic in DNS handler; recovering",
				"panic", fmt.Sprintf("%v", r),
			)
			// Cold path: the queryOpt parse result is not trusted after a
			// panic, so re-detect EDNS in place (the one allowed exception
			// to the single-parse rule).
			present := req.UDPSize > 0
			m := dnsutil.Reply(req, dns.RcodeServerFailure)
			attachOPT(m, queryOpt{present: present})
			_ = w.WriteMsg(m)
		}
	}()

	// Single per-query OPT parse — must run before the opcode and
	// question-count checks so early-exit error responses can echo OPT too.
	qo := parseQueryOpt(req)
	// Store the rate-limit writer captured above now that qo exists, so
	// wildcard-synthesis sites can set qo.rrlWildcardOwner and replyWithAnswer
	// can apply it. nil when rate limiting is disabled.
	qo.rrl = rlWriter

	// Unsupported opcodes → NOTIMP.
	if req.Opcode != dns.OpcodeQuery {
		s.Logger.Sugar().Infow("unsupported opcode; replying NOTIMP",
			"opcode", req.Opcode,
			"remote", w.RemoteAddr().String(),
		)
		replyRcode(w, req, qo, dns.RcodeNotImplemented)
		return
	}

	// Malformed query (wrong question count) → FORMERR.
	if len(req.Question) != 1 {
		s.Logger.Sugar().Infow("malformed query: question count != 1; replying FORMERR",
			"questions", len(req.Question),
			"remote", w.RemoteAddr().String(),
		)
		replyRcode(w, req, qo, dns.RcodeFormatError)
		return
	}

	// Unsupported EDNS version → BADVERS (RFC 6891 §6.1.3). Takes precedence
	// over all COOKIE processing; the extended rcode is carried by the OPT
	// record that replyRcode attaches (Pack would silently fail without it).
	if qo.present && qo.version > 0 {
		replyRcode(w, req, qo, dns.RcodeBadVers)
		return
	}

	// COOKIE option processing (RFC 7873 answer-only mode). The length check
	// uses the raw byte count — the DNS library stores the option as a hex string,
	// so len(Cookie) is twice the raw length. Checking the hex length first
	// avoids decoding malformed payloads, and only the 8-byte client cookie
	// is ever decoded (the rest of a full cookie is a stale server cookie
	// that is never validated). A fresh server cookie is computed for every
	// cookied query; attachOPT emits it at whichever assembly point answers
	// the query.
	if qo.cookie != nil {
		hexCookie := qo.cookie.Cookie
		var cc [cookie.ClientCookieLen]byte
		if len(hexCookie)%2 != 0 || !cookie.ValidQueryLen(len(hexCookie)/2) {
			// Malformed COOKIE → FORMERR with OPT echo but no COOKIE
			// option (RFC 7873 §5.2.2).
			replyRcode(w, req, qo, dns.RcodeFormatError)
			return
		}
		if _, err := hex.Decode(cc[:], []byte(hexCookie[:cookie.ClientCookieLen*2])); err != nil {
			// Non-hex payload cannot come off the wire (the library produced
			// the hex encoding); treat in-process garbage as malformed too.
			replyRcode(w, req, qo, dns.RcodeFormatError)
			return
		}
		ip, ipErr := addrFromRemote(w)
		if ipErr != nil {
			// Same failure as view resolution handles below: without a
			// client IP there is nothing to serve — REFUSED, not a
			// silently cookie-less answer.
			s.Logger.Sugar().Warnw("cannot parse client IP for cookie; replying REFUSED",
				"remote", w.RemoteAddr().String(),
				"err", ipErr,
			)
			replyRcode(w, req, qo, dns.RcodeRefused)
			return
		}
		full := s.cookieGen.Generate(cc, ip, time.Now().Unix())
		qo.respCookie = hex.EncodeToString(full[:])
	}

	// ECS option processing (RFC 7871). Pinned here — after COOKIE, before
	// the CHAOS / zone-transfer dispatch — so a handler-detectable malformed
	// ECS option is FORMERR'd for every query that passed the earlier checks
	// (AXFR/IXFR included), and the echo applies to every response assembled
	// by attachOPT from this point on. When the flag is off the option is
	// ignored entirely (no validation, no echo), matching BIND.
	// ecsGeoIP, when valid, replaces the source IP for geo (country/ASN)
	// rules only; ACL-style rules always evaluate the source IP.
	var ecsGeoIP netip.Addr
	if s.ECSEnabled && qo.ecs != nil {
		class, addr := dnsutil.ClassifyECS(qo.ecs)
		// family is derived from the ECS option's own FAMILY field (not the
		// classifier's address, which is absent for opt-out/malformed). The
		// RecordECS calls below sit outside the s.Metrics != nil guard, so they
		// rely on RecordECS being nil-receiver safe.
		ecsFamily := ecsFamilyLabel(qo.ecs.Family)
		switch class {
		case dnsutil.ECSValid:
			s.Metrics.RecordECS(ecsFamily, "valid")
			ecsGeoIP = addr
			// Echo with SCOPE = SOURCE PREFIX-LENGTH (conservative RFC 7871
			// compliance; narrower-scope cache fragmentation over any risk of
			// caching a geo-specialized answer too widely).
			qo.respECS = dnsutil.EchoECS(qo.ecs, qo.ecs.Netmask)
		case dnsutil.ECSOptOut:
			s.Metrics.RecordECS(ecsFamily, "opt_out")
			// Client opt-out: view selection stays on the source IP; echo
			// preserves the query FAMILY with scope 0.
			qo.respECS = dnsutil.EchoECS(qo.ecs, 0)
		default:
			s.Metrics.RecordECS(ecsFamily, "malformed")
			// Malformed → FORMERR with OPT echo but no ECS option
			// (qo.respECS is never set on this path). Deliberately unlogged,
			// matching the malformed-COOKIE precedent: this path is
			// client-triggerable at line rate and must stay cheap.
			replyRcode(w, req, qo, dns.RcodeFormatError)
			return
		}
	}

	q := req.Question[0]
	// qname is the lookup-fold form (lowercase + trailing dot) used for all
	// zone matching, alias detection, and zone Lookup calls.
	// qnameOrig is the on-wire case from the question name and is the only
	// form fed into response assembly so the Question section, wildcard owner,
	// and alias-rewrite output preserve the client-supplied case (RFC 4343 +
	// DNS-0x20 echo).
	hdr := q.Header()
	qnameOrig := hdr.Name
	qname := dnsutil.LookupKey(qnameOrig)
	qtype := dns.RRToType(q)
	qclass := hdr.Class

	// CHAOS class — refuse all to hide identity.
	if qclass == dns.ClassCHAOS {
		s.Logger.Sugar().Infow("CHAOS class query; replying REFUSED",
			"qname", qname,
			"remote", w.RemoteAddr().String(),
		)
		replyRcode(w, req, qo, dns.RcodeRefused)
		return
	}

	// Load a consistent state snapshot for this request. All subsequent
	// lookups within the same request use this snapshot, so a concurrent
	// reload cannot produce a half-old / half-new response.
	st := s.state.Load()

	// Zone transfer requests (AXFR / IXFR) are handled separately.
	// Note: transfers are counted under view="refused" in metrics because
	// clientIP and viewName are resolved inside handleTransfer, not here.
	if qtype == dns.TypeAXFR || qtype == dns.TypeIXFR {
		s.handleTransfer(w, req, qname, qo, st)
		return
	}

	// Extract client IP for view resolution.
	var err error
	clientIP, err = addrFromRemote(w)
	if err != nil {
		s.Logger.Sugar().Warnw("cannot parse client IP; replying REFUSED",
			"remote", w.RemoteAddr().String(),
			"err", err,
		)
		replyRcode(w, req, qo, dns.RcodeRefused)
		return
	}

	// Determine view: geo rules use the ECS-derived address when present,
	// ACL rules always use the real source IP (anti view-spoofing).
	geoIP := clientIP
	if ecsGeoIP.IsValid() {
		geoIP = ecsGeoIP
	}
	viewName := st.Matcher.Resolve(clientIP, geoIP)
	if viewName == "" {
		s.Logger.Sugar().Infow("no view matched client; replying REFUSED",
			"client", clientIP.String(),
			"qname", qname,
		)
		replyRcode(w, req, qo, dns.RcodeRefused)
		return
	}

	// View resolved — update metrics labels. RecordViewSelected sits outside
	// the s.Metrics != nil guard (mw is set only when metrics are enabled), so
	// it relies on the method being nil-receiver safe. ecs_geo reflects whether
	// an ECS-derived geo address was available to the matcher, not that ECS
	// determined the view.
	viewLabel = viewName
	s.Metrics.RecordViewSelected(viewName, ecsGeoIP.IsValid())
	if mw != nil {
		mw.SetView(viewName)
	}

	// Emission point (Task 3.1): emit query log immediately after view
	// resolution succeeds and before zone matching. Queries that are later
	// REFUSED because qname is outside all zones are still logged here,
	// matching BIND9 semantics. The entire entry-build is guarded by a
	// single nil check so that disabled logging adds no overhead.
	if ql := s.QueryLog.Load(); ql != nil {
		ql.Log(buildQueryEntry(w, req, qnameOrig, viewName, qo))
	}

	// Determine zone using longest-suffix match + alias map.
	origins := st.ZoneOrigins[viewName]
	match := alias.Detect(qname, origins, st.Aliases)
	if match.MatchedZone == "" {
		s.Logger.Sugar().Infow("query outside all loaded zones; replying REFUSED",
			"view", viewName,
			"qname", qname,
		)
		replyRcode(w, req, qo, dns.RcodeRefused)
		return
	}

	if match.IsBackup {
		s.handleBackupQuery(w, req, viewName, qname, qnameOrig, qtype, qo, match, st)
	} else {
		s.handleRootQuery(w, req, viewName, qname, qnameOrig, qtype, qo, match, st)
	}
}

// handleRootQuery answers a query from a root (non-alias) zone.
//
// qname is the lookup-fold form used for zone matching and Lookup calls;
// qnameOrig carries the on-wire case from the question name and is used
// only when assembling response RRs (wildcard owner) and ephemeral TXT
// synthesis.
func (s *Server) handleRootQuery(
	w dnsutil.ResponseWriter,
	req *dns.Msg,
	viewName, qname, qnameOrig string,
	qtype uint16,
	qo queryOpt,
	match alias.Match,
	st *ServerState,
) {
	rootZone := st.RootZones[viewName][match.MatchedZone]
	if rootZone == nil {
		s.Logger.Sugar().Errorw("root zone missing for matched origin; replying SERVFAIL",
			"view", viewName,
			"zone", match.MatchedZone,
		)
		replyRcode(w, req, qo, dns.RcodeServerFailure)
		return
	}

	// SOA at apex short-circuit.
	if qtype == dns.TypeSOA && qname == rootZone.Origin {
		if rootZone.SOA != nil {
			replyWithAnswer(w, req, qo, []dns.RR{rootZone.SOA})
		} else {
			s.negativeReply(w, req, qo, rootZone, nil, match, qname, rootZone.SOA)
		}
		return
	}

	records := rootZone.Lookup(qname, qtype)
	if len(records) > 0 {
		// Collapse hook point 1: direct CNAME-type query hitting a stored
		// CNAME (the exact match for every other qtype is untouched).
		if qtype == dns.TypeCNAME && s.collapseRootCNAME(w, req, qo, rootZone, match, qname, qnameOrig, qtype, records, st) {
			return
		}
		replyWithAnswer(w, req, qo, records)
		return
	}

	// Ephemeral TXT overlay. Runs after the exact (qname, qtype) match (so
	// zone records win) but before CNAME fallback and wildcard synthesis, so
	// a live ephemeral TXT at a CNAME'd qname overrides the CNAME for TXT
	// queries. Intentional RFC 1034 §3.6.2 deviation scoped to TXT qtype;
	// lookupEphemeralTXT is a no-op for other qtypes and an empty store.
	// See docs/adr/0008-ephemeral-txt-over-cname.md.
	if answer := s.lookupEphemeralTXT(qname, qnameOrig, qtype); answer != nil {
		replyWithAnswer(w, req, qo, answer)
		return
	}

	// CNAME fallback per RFC 1034 §3.6.2.
	if qtype != dns.TypeCNAME {
		if cnames := rootZone.Lookup(qname, dns.TypeCNAME); len(cnames) > 0 {
			// Collapse hook point 2.
			if s.collapseRootCNAME(w, req, qo, rootZone, match, qname, qnameOrig, qtype, cnames, st) {
				return
			}
			answer := rootZone.FollowCNAME(nil, cnames, qtype)
			z := answerZone{match: match, root: rootZone, soa: rootZone.SOA}
			s.replyWithChain(w, req, qo, st, viewName, z, qtype, answer)
			return
		}
	}

	// Wildcard fallback per RFC 4592. Synthesized owner is qnameOrig so the
	// response preserves the client-supplied case.
	wRRs, wFound := rootZone.LookupWildcard(qname, qtype)
	if wFound && len(wRRs) > 0 {
		// Aggregate a wildcard flood under one RRL account: key on the wildcard
		// owner ("*.parent", the stored owner before rewriteWildcardOwner
		// rewrites it to qnameOrig). Set on qo before both the collapse call
		// (qo is copied by value, carrying the owner) and the direct reply.
		qo.rrlWildcardOwner = dnsutil.LookupKey(wRRs[0].Header().Name)
		// Collapse hook point 3: direct CNAME-type query hitting a wildcard
		// CNAME. The stored wildcard slice is fed raw — the collapse only
		// consumes RDATA and TTL, so the owner pre-copy would be wasted.
		if qtype == dns.TypeCNAME && s.collapseRootCNAME(w, req, qo, rootZone, match, qname, qnameOrig, qtype, wRRs, st) {
			return
		}
		replyWithAnswer(w, req, qo, rewriteWildcardOwner(wRRs, qnameOrig))
		return
	}
	if qtype != dns.TypeCNAME {
		if wCNAMEs, _ := rootZone.LookupWildcard(qname, dns.TypeCNAME); len(wCNAMEs) > 0 {
			// Same wildcard-owner RRL aggregation for the wildcard-CNAME chain.
			qo.rrlWildcardOwner = dnsutil.LookupKey(wCNAMEs[0].Header().Name)
			// Collapse hook point 4: same raw-slice rationale as point 3.
			if s.collapseRootCNAME(w, req, qo, rootZone, match, qname, qnameOrig, qtype, wCNAMEs, st) {
				return
			}
			answer := rootZone.FollowCNAME(nil, rewriteWildcardOwner(wCNAMEs, qnameOrig), qtype)
			z := answerZone{match: match, root: rootZone, soa: rootZone.SOA}
			s.replyWithChain(w, req, qo, st, viewName, z, qtype, answer)
			return
		}
	}

	s.negativeReply(w, req, qo, rootZone, nil, match, qname, rootZone.SOA)
}

// collapseRootCNAME is the single collapse helper behind the four root-path
// hook points. It reads the per-root flag (only here, never in the query
// prologue, so flag-off deployments and queries that never hit a CNAME pay
// zero extra map reads), runs the zone-layer chase, and assembles the
// three-outcome response. It returns true when it wrote a response; false
// means collapsing is disabled and the caller continues on the legacy path.
func (s *Server) collapseRootCNAME(
	w dnsutil.ResponseWriter,
	req *dns.Msg,
	qo queryOpt,
	rootZone *zone.Zone,
	match alias.Match,
	qname, qnameOrig string,
	qtype uint16,
	initial []dns.RR,
	st *ServerState,
) bool {
	if !st.CollapseFlags[match.RootZone] {
		return false
	}
	res := rootZone.CollapseCNAME(initial, qtype)
	switch res.Outcome {
	case zone.CollapseRecords:
		// Exactly one clone per terminal record: owner (on-wire qname
		// case) and chain-minimum TTL are both written on the copy because
		// res.RRs is the zone's stored slice.
		answer := make([]dns.RR, len(res.RRs))
		for i, rr := range res.RRs {
			cp := rr.Clone()
			cp.Header().Name = qnameOrig
			cp.Header().TTL = res.MinTTL
			answer[i] = cp
		}
		replyWithAnswer(w, req, qo, answer)
	case zone.CollapseTail:
		replyWithAnswer(w, req, qo, []dns.RR{&dns.CNAME{
			Hdr:   dns.Header{Name: qnameOrig, Class: dns.ClassINET, TTL: res.MinTTL},
			CNAME: rdata.CNAME{Target: res.Target},
		}})
	default: // zone.CollapseNoData
		// Short-circuit straight to the negative reply — never fall through
		// to wildcard synthesis for the original qname (the qname
		// demonstrably exists or is wildcard-covered, so RFC 4592 forbids
		// synthesizing from another wildcard).
		s.negativeReply(w, req, qo, rootZone, nil, match, qname, rootZone.SOA)
	}
	return true
}

// handleBackupQuery answers a query from a backup (alias) zone.
//
// qname is the lookup-fold form used for zone matching and the in-bailiwick
// rewrite; qnameOrig carries the on-wire case from the question name and
// is fed into alias.Resolve* and the ephemeral-TXT synthesis path so the
// response owner / RDATA preserves client-supplied case (RFC 4343 + DNS-0x20
// echo). The alias.Resolve* entry points fold qnameOrig internally via
// dnsutil.LookupKey for matching.
func (s *Server) handleBackupQuery(
	w dnsutil.ResponseWriter,
	req *dns.Msg,
	viewName, qname, qnameOrig string,
	qtype uint16,
	qo queryOpt,
	match alias.Match,
	st *ServerState,
) {
	rootZone := st.RootZones[viewName][match.RootZone]
	if rootZone == nil {
		s.Logger.Sugar().Errorw("root zone missing for backup alias; replying SERVFAIL",
			"view", viewName,
			"backup", match.MatchedZone,
			"root", match.RootZone,
		)
		replyRcode(w, req, qo, dns.RcodeServerFailure)
		return
	}

	backupZone := st.BackupZones[viewName][match.MatchedZone] // may be nil

	// Per-alias-group RDATA-rewrite flag (false when not declared).
	rewriteRDATALabels := st.AliasFlags[match.MatchedZone]

	// Operator-authored backup case (FQDN with trailing dot) for on-wire
	// rewriting. Falls back to the lookup-fold form when the map has no
	// entry — this preserves prior behaviour for installations that never
	// populate BackupOriginalCase.
	backupOriginalCase := st.BackupOriginalCase[match.MatchedZone]
	if backupOriginalCase == "" {
		backupOriginalCase = match.MatchedZone
	}

	// Precompute the backup SOA once; used for both the apex short-circuit and
	// the authority section of negative replies.
	backupSOA := alias.BackupSOA(rootZone.SOA, rootZone.Origin, backupOriginalCase)

	// SOA at backup apex.
	if qtype == dns.TypeSOA && qname == match.MatchedZone {
		replyWithAnswer(w, req, qo, []dns.RR{backupSOA})
		return
	}

	// logWithheld emits one warning per record withheld by the fail-closed
	// rule (uncovered name-bearing type under an alias). Owner is logged in
	// lookup-fold form. Deduped per unique (backup, owner, rrtype) via
	// s.withheldLogged so a query flood against a withheld name cannot
	// amplify into unbounded log writes (see the field's doc comment).
	logWithheld := func(withheld []alias.WithheldRecord) {
		for _, wr := range withheld {
			owner := dnsutil.LookupKey(wr.Owner)
			// Keyed per view: the same backup zone name can exist in several
			// views over different root zones, and each view's withholding
			// must be reported.
			key := viewName + "\x00" + match.MatchedZone + "\x00" + owner + "\x00" + dns.TypeToString[wr.Rrtype]
			if _, dup := s.withheldLogged.LoadOrStore(key, struct{}{}); dup {
				continue
			}
			// Sugar() only after a dedup miss — a flood against an
			// already-reported withheld name must not allocate per query.
			s.Logger.Sugar().Warnw("withheld uncovered name-bearing record from backup answer",
				append(wr.LogArgs(match.MatchedZone, owner), "view", viewName)...)
		}
	}

	// answered triages a resolve stage's result: records are the answer, a
	// chain-derived NODATA (nodata=true, collapse entry points only) or a
	// fully-withheld existing name (no records, non-empty withheld)
	// short-circuits to the negative reply — never fall through to later
	// stages or wildcard synthesis (RFC 4592: an existing owner
	// name blocks wildcard matching). (nil, false, nil) means stage miss.
	// Non-collapse stages pass nodata=false.
	answered := func(rrs []dns.RR, nodata bool, withheld []alias.WithheldRecord) bool {
		logWithheld(withheld)
		if nodata || (len(rrs) == 0 && len(withheld) > 0) {
			s.negativeReply(w, req, qo, rootZone, backupZone, match, qname, backupSOA)
			return true
		}
		if len(rrs) > 0 {
			z := answerZone{match: match, root: rootZone, backup: backupZone, soa: backupSOA}
			s.replyWithChain(w, req, qo, st, viewName, z, qtype, rrs)
			return true
		}
		return false
	}

	// Exact match (backup override + root exact), without CNAME fallback —
	// so zone records win over the ephemeral overlay below. The collapse
	// flag (keyed by root origin; backup members inherit it unconditionally)
	// only matters here for direct CNAME-type queries, so other qtypes skip
	// the map read entirely.
	if qtype == dns.TypeCNAME && st.CollapseFlags[match.RootZone] {
		if answered(alias.ResolveExactCollapse(qnameOrig, qtype, match.MatchedZone, backupOriginalCase, backupZone, rootZone, rewriteRDATALabels)) {
			return
		}
	} else if records, withheld := alias.ResolveExactNoCNAME(qnameOrig, qtype, match.MatchedZone, backupOriginalCase, backupZone, rootZone, rewriteRDATALabels); answered(records, false, withheld) {
		return
	}

	// Ephemeral TXT overlay. Same layering and RFC 1034 §3.6.2 deviation as
	// handleRootQuery (scoped to TXT qtype); lookup uses the lookup-fold
	// qname because API callers PUT entries under that name.
	if answer := s.lookupEphemeralTXT(qname, qnameOrig, qtype); answer != nil {
		replyWithAnswer(w, req, qo, answer)
		return
	}

	// CNAME fallback per RFC 1034 §3.6.2, then wildcard synthesis.
	//
	// RRL account-name note (alias wildcard paths below): the wildcard owner
	// returned here is the root-namespace node ("*.<root-origin>"), which is the
	// synthesis source for inherited answers. Wildcard overrides use their own
	// stored owner instead. Non-wildcard backup answers always key on the
	// backup-namespace query name. This asymmetry is intentional: it is the
	// actual wildcard node ("*.<backup-origin>" does not exist as a real node),
	// and because the RRL key also includes the client block, aggregating every
	// flood that resolves via one root wildcard (even across backup aliases) to
	// a single account per block is exactly the anti-reflection behavior wanted
	// — an attacker cannot multiply their per-second allowance by spreading a
	// spoofed-victim flood across alias domains that share the wildcard. RRL is
	// a DoS mitigation, not per-zone QoS, so cross-alias aggregation is correct.
	if st.CollapseFlags[match.RootZone] {
		rrs, nodata, withheld := alias.ResolveCNAMEFallbackCollapse(qnameOrig, qtype, match.MatchedZone, backupOriginalCase, backupZone, rootZone, rewriteRDATALabels)
		if !nodata && len(rrs) == 0 && len(withheld) == 0 {
			// Only the wildcard resolver's answer is wildcard-synthesized (the
			// CNAME-fallback above is a real chain, keyed on the query name).
			// Set the wildcard-owner RRL account before answered (a closure
			// over qo) fires so the flood aggregates per wildcard owner.
			var wcOwner string
			rrs, nodata, wcOwner, withheld = alias.ResolveWildcardCollapse(qnameOrig, qtype, match.MatchedZone, backupOriginalCase, backupZone, rootZone, rewriteRDATALabels)
			if len(rrs) > 0 {
				qo.rrlWildcardOwner = dnsutil.LookupKey(wcOwner)
			}
		}
		if answered(rrs, nodata, withheld) {
			return
		}
	} else {
		if records, withheld := alias.ResolveCNAMEFallback(qnameOrig, qtype, match.MatchedZone, backupOriginalCase, backupZone, rootZone, rewriteRDATALabels); answered(records, false, withheld) {
			return
		}

		records, wcOwner, withheld := alias.ResolveWildcard(qnameOrig, qtype, match.MatchedZone, backupOriginalCase, backupZone, rootZone, rewriteRDATALabels)
		if len(records) > 0 {
			qo.rrlWildcardOwner = dnsutil.LookupKey(wcOwner)
		}
		if answered(records, false, withheld) {
			return
		}
	}

	s.negativeReply(w, req, qo, rootZone, backupZone, match, qname, backupSOA)
}

// EphemeralResponseTTL is the TTL (in seconds) written into every ephemeral
// TXT RR returned to DNS clients. The API-supplied TTL controls only Store
// lifespan; DNS response TTL is a fixed short value so downstream resolver
// caches behave predictably and do not inherit minute-to-minute decrements
// from remaining Store lifetime.
const EphemeralResponseTTL uint32 = 0

// lookupEphemeralTXT returns a synthesized TXT RRSet if the ephemeral store
// holds one or more unexpired TXT entries for qname. Each stored value
// becomes its own dns.TXT record so DNS clients (and ACME validators) can
// iterate the RRSet naturally. Every RR carries TTL EphemeralResponseTTL
// regardless of the entry's remaining Store lifetime. Returns nil when qtype
// is not TXT, the store is disabled, or no live entries match.
//
// qname is the lookup-fold form used to query the Store (which is keyed by
// dnsutil.LookupKey, matching the API's path-parameter normalization).
// qnameOrig is the on-wire case from the question name and is written
// verbatim into the synthesized RR Hdr.Name so the response owner echoes
// the client-supplied case.
func (s *Server) lookupEphemeralTXT(qname, qnameOrig string, qtype uint16) []dns.RR {
	if qtype != dns.TypeTXT || s.EphemeralStore == nil {
		return nil
	}
	recs, ok := s.EphemeralStore.Lookup(qname)
	if !ok {
		return nil
	}
	answers := make([]dns.RR, 0, len(recs))
	for _, rec := range recs {
		answers = append(answers, &dns.TXT{
			Hdr: dns.Header{Name: qnameOrig, Class: dns.ClassINET, TTL: EphemeralResponseTTL},
			TXT: rdata.TXT{Txt: []string{rec.Value}},
		})
	}
	return answers
}

// negativeReply sends an NXDOMAIN or NODATA response with the zone SOA in the
// authority section and the OPT echo when the query carried one.
//
// NXDOMAIN: the name does not exist in the zone at all.
// NODATA:   the name exists but has no records of the requested type → RCODE=NOERROR.
//
// soaRR is the pre-computed authority SOA (root or backup). May be nil.
// The authority SOA TTL is capped to min(SOA.Hdr.TTL, SOA.Minttl) per RFC 2308.
func (s *Server) negativeReply(
	w dnsutil.ResponseWriter,
	req *dns.Msg,
	qo queryOpt,
	rootZone *zone.Zone,
	backupZone *zone.Zone,
	match alias.Match,
	qname string,
	soaRR *dns.SOA,
) {
	z := answerZone{match: match, root: rootZone, backup: backupZone, soa: soaRR}
	rcode := z.negativeRcode(qname)

	// Build TTL-capped SOA copy for authority section per RFC 2308.
	var authSOA *dns.SOA
	if soaRR != nil {
		authSOA = cappedSOA(soaRR)
	}

	m := dnsutil.Reply(req, rcode)
	m.Authoritative = true

	if authSOA != nil {
		m.Ns = []dns.RR{authSOA}
	}

	attachOPT(m, qo)
	_ = w.WriteMsg(m)
}

type answerZone struct {
	match        alias.Match
	root, backup *zone.Zone
	soa          *dns.SOA
}

// negativeRcode tells NODATA (NOERROR) from NXDOMAIN for a name without an answer.
func (z answerZone) negativeRcode(qname string) uint16 {
	var exists bool
	if z.match.IsBackup {
		exists = backupZoneHasName(z.backup, z.root, z.match, qname)
	} else {
		exists = z.root.Exists(qname) || z.root.HasWildcard(qname)
	}
	if exists {
		return dns.RcodeSuccess
	}
	return dns.RcodeNameError
}

// delegates reports whether name is at or below a delegation to a child zone.
func (z answerZone) delegates(name string) bool {
	if z.match.IsBackup {
		name = alias.RewriteQName(name, z.match.MatchedZone, z.match.RootZone)
	}
	for name != z.root.Origin {
		if len(z.root.Lookup(name, dns.TypeNS)) > 0 {
			return true
		}
		off, end := dnsutil.NextLabel(name, 0)
		if end {
			break
		}
		name = name[off:]
	}
	return false
}

// A chain ending at a target known to have no answer is also a negative
// response for that target (RFC 2308 §2).
func (s *Server) replyWithChain(
	w dnsutil.ResponseWriter,
	req *dns.Msg,
	qo queryOpt,
	st *ServerState,
	viewName string,
	z answerZone,
	qtype uint16,
	answer []dns.RR,
) {
	last, ok := answer[len(answer)-1].(*dns.CNAME)
	if !ok || qtype == dns.TypeCNAME || z.soa == nil {
		replyWithAnswer(w, req, qo, answer)
		return
	}
	target := dnsutil.LookupKey(last.Target)
	if !dnsutil.IsInZone(target, z.match.MatchedZone) || s.mayHaveAnswer(st, viewName, z, answer, target, qtype) {
		replyWithAnswer(w, req, qo, answer)
		return
	}
	replyWithAuthority(w, req, qo, z.negativeRcode(target), answer, []dns.RR{cappedSOA(z.soa)})
}

// mayHaveAnswer reports whether a client that follows chain itself, one query per
// name, could get an answer. target is where chain ends. It may have records even so,
// because the chain may have stopped at its length limit.
func (s *Server) mayHaveAnswer(st *ServerState, viewName string, z answerZone, chain []dns.RR, target string, qtype uint16) bool {
	for _, rr := range chain {
		cname, ok := rr.(*dns.CNAME)
		if !ok {
			continue
		}
		name := dnsutil.LookupKey(cname.Target)
		if alias.Detect(name, st.ZoneOrigins[viewName], st.Aliases) != z.match || z.delegates(name) ||
			s.lookupEphemeralTXT(name, name, qtype) != nil {
			return true
		}
	}
	if z.match.IsBackup {
		rrs, _ := alias.Resolve(target, qtype, z.match.MatchedZone, z.match.MatchedZone, z.backup, z.root, false)
		return len(rrs) > 0
	}
	for _, t := range []uint16{qtype, dns.TypeCNAME} {
		if len(z.root.Lookup(target, t)) > 0 {
			return true
		}
		if rrs, _ := z.root.LookupWildcard(target, t); len(rrs) > 0 {
			return true
		}
	}
	return false
}

// backupZoneHasName returns true if any record exists at qname (the backup-namespace
// name) — either in the backup override zone or via the root zone after rewriting.
func backupZoneHasName(backupZone *zone.Zone, rootZone *zone.Zone, match alias.Match, qname string) bool {
	// Check the backup override zone first.
	if backupZone != nil && backupZone.Exists(qname) {
		return true
	}

	// Check the root zone by rewriting qname to the root namespace.
	rootQName := alias.RewriteQName(qname, match.MatchedZone, match.RootZone)
	if rootZone.Exists(rootQName) {
		return true
	}

	// Check wildcard match in either zone.
	_, _, found := rootZone.LookupWildcardOverlay(rootQName, 0, backupZone, qname)
	return found
}

// handleTransfer routes AXFR/IXFR requests through the ACL and then dispatches
// to the transfer subsystem. qname is the already-lowercased query name from
// ServeDNS; qo is the per-query OPT parse result threaded through so
// pre-transfer error responses can echo OPT.
func (s *Server) handleTransfer(w dnsutil.ResponseWriter, req *dns.Msg, qname string, qo queryOpt, st *ServerState) {
	// Extract source IP for ACL check.
	srcIP, err := addrFromRemote(w)
	if err != nil {
		s.Logger.Sugar().Infow("zone transfer: cannot parse source IP; replying REFUSED",
			"remote", w.RemoteAddr().String(),
			"err", err,
		)
		replyRcode(w, req, qo, dns.RcodeRefused)
		return
	}

	// ACL check: nil ACL or non-matching IP → REFUSED.
	if !st.AllowTransferACL.Allows(srcIP) {
		s.Logger.Sugar().Infow("zone transfer: source IP not in allow-transfer ACL; replying REFUSED",
			"src", srcIP.String(),
			"qname", qname,
		)
		replyRcode(w, req, qo, dns.RcodeRefused)
		return
	}

	// Determine which view this client falls into, then look up the zone.
	// Both addresses are the transport source IP: zone transfers are
	// ACL-style and never use an ECS-derived geo address.
	viewName := st.Matcher.Resolve(srcIP, srcIP)
	if viewName == "" {
		s.Logger.Sugar().Infow("zone transfer: no view matched client; replying REFUSED",
			"src", srcIP.String(),
			"qname", qname,
		)
		replyRcode(w, req, qo, dns.RcodeRefused)
		return
	}

	// Emission point (Task 3.2): emit query log after view resolution succeeds.
	// The ACL check runs above and returns before reaching this point, so
	// ACL-refused requests are never logged — consistent with BIND9 semantics
	// (the existing ACL-before-view ordering is preserved; we do not reorder).
	if ql := s.QueryLog.Load(); ql != nil {
		q := req.Question[0]
		ql.Log(buildQueryEntry(w, req, q.Header().Name, viewName, qo))
	}

	origins := st.ZoneOrigins[viewName]
	match := alias.Detect(qname, origins, st.Aliases)
	if match.MatchedZone == "" {
		s.Logger.Sugar().Infow("zone transfer: qname outside all loaded zones; replying REFUSED",
			"view", viewName,
			"qname", qname,
		)
		replyRcode(w, req, qo, dns.RcodeRefused)
		return
	}

	if match.IsBackup {
		rootZone := st.RootZones[viewName][match.RootZone]
		backupZone := st.BackupZones[viewName][match.MatchedZone] // may be nil
		rewriteRDATALabels := st.AliasFlags[match.MatchedZone]
		backupOriginalCase := st.BackupOriginalCase[match.MatchedZone]
		if backupOriginalCase == "" {
			backupOriginalCase = match.MatchedZone
		}
		transfer.HandleAliasAXFR(w, req, match.MatchedZone, backupOriginalCase, rootZone, backupZone, rewriteRDATALabels, s.Logger)
	} else {
		rootZone := st.RootZones[viewName][match.MatchedZone]
		transfer.HandleAXFR(w, req, rootZone, s.Logger)
	}
}

// rewriteWildcardOwner returns copies of the given RRs with the owner name
// set to qnameOrig. Used to synthesize wildcard responses per RFC 4592 §2.2.
// qnameOrig MUST be the on-wire case from the question name: wildcards
// never have a stored owner, so qname case is the only available source.
func rewriteWildcardOwner(rrs []dns.RR, qnameOrig string) []dns.RR {
	result := make([]dns.RR, len(rrs))
	for i, rr := range rrs {
		cp := rr.Clone()
		cp.Header().Name = qnameOrig
		result[i] = cp
	}
	return result
}

// cappedSOA returns a copy of soa with Hdr.TTL set to min(Hdr.TTL, Minttl)
// per RFC 2308 §3.
func cappedSOA(soa *dns.SOA) *dns.SOA {
	cp := *soa // shallow copy is fine; no pointer fields need deep copy for SOA
	if cp.Hdr.TTL > cp.Minttl {
		cp.Hdr.TTL = cp.Minttl
	}
	return &cp
}

// addrFromRemote extracts the client netip.Addr from the ResponseWriter.
//
// Type-switching on the concrete *net.UDPAddr / *net.TCPAddr returned by
// the listeners skips addr.String() + SplitHostPort + ParseAddr (~3 short-lived
// allocs per query). Unmap() canonicalizes 16-byte v4-mapped slices into
// 4-byte v4 form, keeping byte-equivalence with the legacy path so view
// matchers (== / Prefix.Contains) behave identically. The default arm
// preserves the legacy string path for unknown net.Addr implementations
// (test stubs, future PacketConn variants).
func addrFromRemote(w dnsutil.ResponseWriter) (netip.Addr, error) {
	addr := w.RemoteAddr()
	if addr == nil {
		return netip.Addr{}, fmt.Errorf("nil remote addr")
	}
	fromIP := func(ip net.IP, proto string) (netip.Addr, error) {
		a, ok := netip.AddrFromSlice(ip)
		if !ok {
			return netip.Addr{}, fmt.Errorf("invalid %s IP slice length %d", proto, len(ip))
		}
		return a.Unmap(), nil
	}
	switch a := addr.(type) {
	case *net.UDPAddr:
		return fromIP(a.IP, "UDP")
	case *net.TCPAddr:
		return fromIP(a.IP, "TCP")
	default:
		host, _, err := net.SplitHostPort(addr.String())
		if err != nil {
			return netip.Addr{}, fmt.Errorf("parsing remote addr %q: %w", addr.String(), err)
		}
		ip, parseErr := netip.ParseAddr(host)
		if parseErr != nil {
			return netip.Addr{}, fmt.Errorf("parsing IP %q: %w", host, parseErr)
		}
		// Unmap for byte-equivalence with the typed arms above — the cookie
		// hash and view matching both depend on a canonical address form.
		return ip.Unmap(), nil
	}
}

// replyRcode sends a response with the given RCODE and no payload beyond the
// OPT echo. RA is always false; AA is false for error responses.
func replyRcode(w dnsutil.ResponseWriter, req *dns.Msg, qo queryOpt, rcode uint16) {
	m := dnsutil.Reply(req, rcode)
	attachOPT(m, qo)
	_ = w.WriteMsg(m)
}

// replyWithAnswer sends a successful authoritative response with AA=1, RA=0,
// the OPT echo when the query carried one, and a minimal Authority section.
// Name compression (RFC 1035 §4.1.4) is always enabled. On UDP the wire size
// is strictly bounded by udpMaxSize(qo) via truncateForUDP, which drops
// trailing Answer RRs and sets TC=1 when the response would overflow; the
// OPT record is attached before truncation so it counts toward the budget
// and is never dropped (RFC 6891).
func replyWithAnswer(w dnsutil.ResponseWriter, req *dns.Msg, qo queryOpt, answer []dns.RR) {
	replyWithAuthority(w, req, qo, dns.RcodeSuccess, answer, nil)
}

// replyWithAuthority is replyWithAnswer with an rcode and an authority section.
func replyWithAuthority(w dnsutil.ResponseWriter, req *dns.Msg, qo queryOpt, rcode uint16, answer, authority []dns.RR) {
	m := dnsutil.Reply(req, rcode)
	m.Authoritative = true
	m.Answer = answer
	m.Ns = authority
	attachOPT(m, qo)

	if dnsutil.IsUDP(w) {
		truncateForUDP(m, udpMaxSize(qo))
	}

	// For a wildcard-synthesized positive answer, key rate limiting on the
	// wildcard owner instead of the (per-label) query name so a flood under one
	// wildcard aggregates into a single account. Non-wildcard answers leave
	// rrlWildcardOwner empty; SetResponsesAccountName is a no-op on a nil writer.
	if qo.rrlWildcardOwner != "" {
		qo.rrl.SetResponsesAccountName(qo.rrlWildcardOwner)
	}

	_ = w.WriteMsg(m)
}

// packMsg is the wire-size oracle used by truncateForUDP. It is a package
// variable solely so tests can count Pack invocations and lock in the
// logarithmic Pack-call bound; production always uses dnsutil.PackMsg. The
// indirection is a single pointer call, negligible beside the serialization.
var packMsg = dnsutil.PackMsg

// truncateForUDP mutates m so it Packs to no more than budget bytes. It keeps
// the longest leading prefix of m.Answer that still fits and drops the trailing
// RRs, setting TC=1 whenever any Answer RR is dropped (or the header-only
// remainder still overflows). The retained prefix is identical to what a
// one-RR-at-a-time drop-and-repack loop would keep, but it is found by binary
// search over the prefix length instead: packed wire size is monotonic
// non-decreasing in the prefix length (a longer prefix serializes to a superset;
// name compression only adds >= 0 bytes per appended RR), so "size <= budget" is
// monotonic and the largest feasible prefix can be located with O(log N) Pack
// calls rather than O(N). Pack() is the only trusted wire-size oracle (it
// accounts for compression); sizes are never estimated.
//
// On success without truncation m.Data holds the packed message, which the
// transport writes as is; in every other case m.Data is left empty so the
// transport packs m itself. The OPT record, if present, is attached by the
// caller before entry and is never dropped (RFC 6891). A Pack failure leaves m fully unchanged — both
// m.Answer and m.Truncated are restored to their entry values — and returns, so
// the subsequent WriteMsg call surfaces the same error through the normal path.
// See RFC 6891 §6.2.5 for the requestor-advertised UDP payload size contract.
func truncateForUDP(m *dns.Msg, budget int) {
	origAnswer := m.Answer
	origTC := m.Truncated

	// Measure the full answer first. If it already fits, drop nothing and leave
	// TC as it was; if Pack fails, leave m unchanged.
	fits := func() (bool, error) {
		if err := packMsg(m); err != nil {
			if m.Len() >= dns.MaxMsgSize {
				return false, nil // too large for any DNS message
			}
			return false, err
		}
		return wireLen(m) <= budget, nil
	}
	ok, err := fits()
	if err != nil {
		m.Data = m.Data[:0]
		return
	}
	if ok {
		return
	}

	// The full answer overflows. Binary-search the longest prefix that fits.
	// Invariant: lo = largest prefix length known to fit (0 = the header-only
	// lower bound, which may itself overflow); hi = smallest prefix length known
	// to overflow (len(origAnswer), since the full answer just overflowed).
	lo, hi := 0, len(origAnswer)
	for lo+1 < hi {
		mid := (lo + hi) / 2
		m.Answer = origAnswer[:mid]
		ok, err := fits()
		if err != nil {
			m.Data = m.Data[:0]
			m.Answer = origAnswer
			m.Truncated = origTC
			return
		}
		if ok {
			lo = mid
		} else {
			hi = mid
		}
	}

	// lo is the largest prefix verified <= budget during the search (or 0 when
	// even the header-only remainder overflows). Every accepted prefix was
	// Pack-validated, so no post-search shrink is needed. At least one RR was
	// dropped here (lo < len(origAnswer)), so TC is always set.
	m.Answer = origAnswer[:lo]
	m.Truncated = true
	m.Data = m.Data[:0]
}

// wireLen is the size of the packed message without its TCP length prefix.
func wireLen(m *dns.Msg) int { return len(m.Data) - dns.MsgPrefixSize }

// udpMaxSize returns the maximum UDP payload size for the response.
// If the request carried an EDNS0 OPT record, its advertised size is used;
// otherwise the minimum (512 bytes) is returned.
func udpMaxSize(qo queryOpt) int {
	if qo.present && qo.udpSize > dns.MinMsgSize {
		return int(qo.udpSize)
	}
	return dns.MinMsgSize
}

// ecsFamilyLabel maps an ECS option's FAMILY field to the metric label:
// 1 → "ipv4", 2 → "ipv6" (RFC 7871 address-family registry), anything else →
// "unknown". It reads the on-the-wire family rather than the classified
// address so opt-out and malformed options (which carry no usable address)
// still get a meaningful family label.
func ecsFamilyLabel(family uint16) string {
	switch family {
	case 1:
		return "ipv4"
	case 2:
		return "ipv6"
	default:
		return "unknown"
	}
}

// addrFamily returns "ipv4" or "ipv6" for the given address.
// Returns "unknown" for zero-value (early-exit paths before IP is parsed).
func addrFamily(ip netip.Addr) string {
	if !ip.IsValid() {
		return "unknown"
	}
	if ip.Is4() || ip.Is4In6() {
		return "ipv4"
	}
	return "ipv6"
}

// addrPortFromNetAddr extracts a canonical (unmapped) AddrPort from the
// concrete *net.TCPAddr / *net.UDPAddr types without
// any per-query heap allocation, mirroring the rationale of addrFromRemote.
// Unmap() canonicalizes v4-mapped IPv6 slices to plain IPv4, matching BIND9
// output (which prints plain IPv4). isTCP reports the transport implied by
// the concrete type; ok is false for unknown net.Addr implementations.
func addrPortFromNetAddr(addr net.Addr) (ap netip.AddrPort, isTCP, ok bool) {
	switch a := addr.(type) {
	case *net.TCPAddr:
		ip, ok := netip.AddrFromSlice(a.IP)
		return netip.AddrPortFrom(ip.Unmap(), uint16(a.Port)), true, ok
	case *net.UDPAddr:
		ip, ok := netip.AddrFromSlice(a.IP)
		return netip.AddrPortFrom(ip.Unmap(), uint16(a.Port)), false, ok
	}
	return netip.AddrPort{}, false, false
}

// buildQueryEntry constructs a querylog.Entry from the current request, the
// resolved view name, and the per-query OPT parse result. Called only when
// s.QueryLog != nil (guarded by caller).
func buildQueryEntry(w dnsutil.ResponseWriter, req *dns.Msg, qnameOrig, viewName string, qo queryOpt) querylog.Entry {
	// Transport is decided solely by the remote address type.
	clientAddr, isTCP, ok := addrPortFromNetAddr(w.RemoteAddr())
	if !ok {
		// Fallback for unknown net.Addr implementations (test stubs, future
		// PacketConn variants); may allocate, port unavailable.
		if ip, err := addrFromRemote(w); err == nil {
			clientAddr = netip.AddrPortFrom(ip, 0)
		}
	}

	// Local address: only the IP is logged (BIND9 prints no port).
	var localAddr netip.Addr
	if lap, _, ok := addrPortFromNetAddr(w.LocalAddr()); ok {
		localAddr = lap.Addr()
	}

	q := req.Question[0]
	return querylog.Entry{
		ClientAddr:    clientAddr,
		Qname:         qnameOrig,
		Qclass:        q.Header().Class,
		Qtype:         dns.RRToType(q),
		ViewName:      viewName,
		RD:            req.RecursionDesired,
		DO:            qo.do,
		CD:            req.CheckingDisabled,
		TCP:           isTCP,
		EDNSPresent:   qo.present,
		EDNSVersion:   qo.version,
		CookiePresent: qo.cookie != nil,
		LocalAddr:     localAddr,
	}
}
