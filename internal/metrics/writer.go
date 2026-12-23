package metrics

import (
	"strconv"
	"time"

	"codeberg.org/miekg/dns"

	"github.com/chenwei791129/ShadowDNS/internal/dnsutil"
)

// RcodeName returns the human-readable Prometheus label for a DNS rcode.
func RcodeName(rcode uint16) string {
	// The label values predate the current DNS library, whose names for these
	// two differ; dashboards and alerts match on them.
	switch rcode {
	case dns.RcodeNotImplemented:
		return "NOTIMP"
	case dns.RcodeBadVers:
		return "BADSIG"
	}
	if name, ok := dns.RcodeToString[rcode]; ok {
		return name
	}
	return strconv.Itoa(int(rcode))
}

// ResponseWriter wraps a dnsutil.ResponseWriter and records response metrics
// (rcode counter and request duration histogram) when WriteMsg is called.
// It delegates all other methods to the underlying writer unchanged.
type ResponseWriter struct {
	dnsutil.ResponseWriter
	metrics *Metrics
	view    string
	start   time.Time
}

// NewResponseWriter wraps inner with metrics instrumentation. The view label
// and start time are captured at query entry and carried through to WriteMsg.
func NewResponseWriter(inner dnsutil.ResponseWriter, m *Metrics, view string, start time.Time) *ResponseWriter {
	return &ResponseWriter{
		ResponseWriter: inner,
		metrics:        m,
		view:           view,
		start:          start,
	}
}

// SetView updates the view label used by subsequent WriteMsg calls.
// This allows the caller to create the wrapper early (with a default view)
// and refine it once the actual view is resolved.
func (w *ResponseWriter) SetView(view string) {
	w.view = view
}

// WriteMsg records response metrics and then delegates to the underlying writer.
func (w *ResponseWriter) WriteMsg(msg *dns.Msg) error {
	w.metrics.RecordResponse(RcodeName(msg.Rcode), w.view)
	w.metrics.ObserveDuration(w.view, time.Since(w.start))
	return w.ResponseWriter.WriteMsg(msg)
}
