// Package trace follows one request through the platform: what it waited for, how long, and where
// it failed (docs/04-serverless-backend.md §6). A process keeps its part of a trace in memory until
// the last of its spans ends. Then it sends the traces that failed, and a share of the others, to
// an OpenTelemetry collector (send.go). Without a collector nothing is kept.
//
// Spans carry outcomes, and the IDs the platform made itself: never what a customer or a merchant
// typed, nor the text of an error, which may quote it. That is in the logs, under the same trace_id.
package trace

import (
	"cmp"
	"context"
	"crypto/rand"
	"crypto/tls"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Kind is a span's side of a call, by OpenTelemetry's numbers.
type Kind int

// Kinds of span.
const (
	Internal Kind = iota + 1
	Server
	Client
	Producer
	Consumer
)

const (
	// maxSpans is how many spans a process keeps of one trace: a job may go through thousands of
	// payments. The trace's first span says how many were left out.
	maxSpans = 500
	// slowSQL is how long a statement may take before it gets a span of its own.
	slowSQL = 100 * time.Millisecond
)

// A Span is one step of a trace. A nil Span, when nothing is being traced, takes every method and
// does nothing.
type Span struct {
	part       *part
	id, parent [8]byte
	name       string
	kind       Kind
	start, end time.Time
	attrs      []attr
	failed     string

	statements    int64
	inSQL, forSQL time.Duration // in statements, and waiting for a connection
}

type attr struct {
	key   string
	value any // string, int, int64, bool or float64
}

// part is what this process has of one trace.
type part struct {
	tracer *tracer
	trace  [16]byte
	mu     sync.Mutex // guards what follows, and the spans
	spans  []*Span
	open   int
	left   int64 // spans not kept
	keep   bool
}

// current is the process's tracer; nil while traces go nowhere.
var current atomic.Pointer[tracer]

type spanKey struct{}

// From returns the span ctx is in, or nil.
func From(ctx context.Context) *Span { s, _ := ctx.Value(spanKey{}).(*Span); return s }

// Begin begins this process's part of a trace: a new trace, or the one named by from, the
// traceparent (W3C Trace Context) of another process or of whoever queued this work. Never pass
// one that came from outside the platform: it would decide what is kept here.
func Begin(ctx context.Context, name string, kind Kind, from string) (context.Context, *Span) {
	t := current.Load()
	if t == nil {
		return ctx, nil
	}
	p := &part{tracer: t}
	parent, sampled, ok := parse(from, &p.trace)
	if !ok {
		_, _ = rand.Read(p.trace[:])
	}
	p.keep = sampled || t.shares(p.trace)
	s := p.add(name, kind, parent, time.Now())
	return context.WithValue(ctx, spanKey{}, s), s
}

// Start begins a step under the span ctx is in. Outside a trace it does nothing.
func Start(ctx context.Context, name string, kind Kind) (context.Context, *Span) {
	up := From(ctx)
	if up == nil {
		return ctx, nil
	}
	s := up.part.add(name, kind, up.id, time.Now())
	if s == nil {
		return ctx, nil
	}
	return context.WithValue(ctx, spanKey{}, s), s
}

// add returns nil when the part is full.
func (p *part) add(name string, kind Kind, parent [8]byte, start time.Time) *Span {
	s := &Span{part: p, parent: parent, name: name, kind: kind, start: start}
	_, _ = rand.Read(s.id[:])
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.spans) == maxSpans {
		p.left++
		return nil
	}
	p.spans = append(p.spans, s)
	p.open++
	return s
}

// Set gives the span an attribute: a string, an int, an int64, a bool or a float64.
func (s *Span) Set(key string, value any) {
	if s == nil {
		return
	}
	s.part.mu.Lock()
	defer s.part.mu.Unlock()
	for i := range s.attrs {
		if s.attrs[i].key == key {
			s.attrs[i].value = value
			return
		}
	}
	s.attrs = append(s.attrs, attr{key, value})
}

// Fail marks the span as failed, so that its trace is sent whatever the share. why is a few words
// of the platform's own.
func (s *Span) Fail(why string) {
	if s == nil {
		return
	}
	s.part.mu.Lock()
	defer s.part.mu.Unlock()
	s.failed, s.part.keep = why, true
}

// Keep has the trace sent whatever becomes of it.
func (s *Span) Keep() {
	if s == nil {
		return
	}
	s.part.mu.Lock()
	defer s.part.mu.Unlock()
	s.part.keep = true
}

// End ends the span. With the last one of the process's part, the trace goes out or is forgotten.
func (s *Span) End() { s.endAt(time.Now()) }

func (s *Span) endAt(at time.Time) {
	if s == nil {
		return
	}
	p := s.part
	p.mu.Lock()
	defer p.mu.Unlock()
	if !s.end.IsZero() {
		return
	}
	s.end = at
	if p.open--; p.open > 0 {
		return
	}
	if p.keep {
		p.tracer.enqueue(batch{p, p.spans, p.left})
	}
	p.spans, p.left = nil, 0 // what the request left running may begin more: they go out by themselves
}

// ID is the trace's ID, or empty when nothing is being traced.
func (s *Span) ID() string {
	if s == nil {
		return ""
	}
	return hex.EncodeToString(s.part.trace[:])
}

// Attr is the ID of the trace ctx is in, for a line of the log; nothing when nothing is being traced.
func Attr(ctx context.Context) slog.Attr {
	if id := From(ctx).ID(); id != "" {
		return slog.String("trace_id", id)
	}
	return slog.Attr{}
}

// Traceparent names the span to whoever goes on with its trace: another process of the platform, or
// work queued for later. Its flag says whether the trace is one of the share that is kept anyway;
// one that fails later is not known yet.
func (s *Span) Traceparent() string {
	if s == nil {
		return ""
	}
	s.part.mu.Lock()
	defer s.part.mu.Unlock()
	flags := "00"
	if s.part.keep {
		flags = "01"
	}
	return "00-" + hex.EncodeToString(s.part.trace[:]) + "-" + hex.EncodeToString(s.id[:]) + "-" + flags
}

// Traceparent is that of the span ctx is in, or empty.
func Traceparent(ctx context.Context) string { return From(ctx).Traceparent() }

// parse reads a traceparent: 00-<32 hex digits>-<16 hex digits>-<2 hex digits>, neither ID all zeros.
func parse(from string, trace *[16]byte) (parent [8]byte, sampled, ok bool) {
	f := strings.Split(from, "-")
	if len(f) != 4 || f[0] != "00" || len(f[1]) != 32 || len(f[2]) != 16 || len(f[3]) != 2 || strings.ToLower(from) != from {
		return parent, false, false
	}
	id, err1 := hex.DecodeString(f[1])
	span, err2 := hex.DecodeString(f[2])
	flags, err3 := hex.DecodeString(f[3])
	if err1 != nil || err2 != nil || err3 != nil || [16]byte(id) == [16]byte{} || [8]byte(span) == [8]byte{} {
		return parent, false, false
	}
	*trace = [16]byte(id)
	return [8]byte(span), flags[0]&1 == 1, true
}

// shares reports whether a trace is one of the share that is kept without a failure. It goes by the
// ID alone, so every process that takes part decides the same.
func (t *tracer) shares(trace [16]byte) bool {
	random := binary.BigEndian.Uint64(trace[8:]) & (1<<56 - 1)
	return random >= uint64((1-t.Share)*(1<<56))
}

// Queued records work that was queued by the span named by from and is done now, begun at start:
// one copy in a batch, for instance. Work that nothing traced is not recorded.
func Queued(from, name string, kind Kind, queued, start time.Time, failed string, attrs ...any) {
	if from == "" {
		return
	}
	_, s := Begin(context.Background(), name, kind, from)
	if s == nil {
		return
	}
	s.start = start
	s.Set("goonerspay.queued_seconds", start.Sub(queued).Seconds())
	for i := 0; i+1 < len(attrs); i += 2 {
		s.Set(attrs[i].(string), attrs[i+1])
	}
	if failed != "" {
		s.Fail(failed)
	}
	s.End()
}

// ---------------------------------------------------------------- the database

// Statement adds a statement to the span's count and time. The text of a statement holds no data:
// that goes in its parameters.
func (s *Span) Statement(sql string, start time.Time) {
	if s == nil {
		return
	}
	now := time.Now()
	took := now.Sub(start)
	s.part.mu.Lock()
	s.statements++
	s.inSQL += took
	s.part.mu.Unlock()
	if took < slowSQL {
		return
	}
	if slow := s.part.add("slow statement", Client, s.id, start); slow != nil {
		slow.Set("db.system.name", "postgresql")
		slow.Set("db.query.text", strings.Join(strings.Fields(sql), " "))
		slow.endAt(now)
	}
}

// Waited adds a wait for a database connection.
func (s *Span) Waited(d time.Duration) {
	if s == nil {
		return
	}
	s.part.mu.Lock()
	s.forSQL += d
	s.part.mu.Unlock()
}

// ---------------------------------------------------------------- HTTP

// HTTP returns a client whose calls are steps of the trace they are made in. A span names the host
// and the method, never the path: it may hold a Pix key or a document.
func HTTP(timeout time.Duration) *http.Client {
	return &http.Client{Timeout: timeout, Transport: Transport(nil)}
}

// Transport makes the calls through base (nil: Go's default) steps of the trace they are made in.
func Transport(base http.RoundTripper) http.RoundTripper { return transport{base, false} }

// Within is Transport for calls to the platform's own services, which go on with the trace.
func Within(base http.RoundTripper) http.RoundTripper { return transport{base, true} }

type transport struct {
	base http.RoundTripper
	own  bool
}

func (t transport) RoundTrip(r *http.Request) (*http.Response, error) {
	base := cmp.Or(t.base, http.DefaultTransport)
	ctx, s := Start(r.Context(), r.Method+" "+r.URL.Hostname(), Client)
	if s == nil {
		return base.RoundTrip(r)
	}
	defer s.End()
	s.Set("http.request.method", r.Method)
	s.Set("server.address", r.URL.Hostname())
	if r = r.WithContext(ctx); t.own {
		r.Header = r.Header.Clone()
		r.Header.Set("traceparent", s.Traceparent())
	}
	resp, err := base.RoundTrip(r)
	if err != nil {
		why := Why(err)
		if at, ok := ctx.Deadline(); ok && !time.Now().Before(at) {
			why = tooLate // an http.Client's own timeout may come as a cancellation
		}
		s.Fail(why)
		return resp, err
	}
	s.Set("http.response.status_code", resp.StatusCode)
	if resp.StatusCode >= 500 {
		s.Fail(http.StatusText(resp.StatusCode))
	}
	return resp, nil
}

const tooLate = "no answer in time"

// Why names what kept a call from being answered, without the address and the text of err.
func Why(err error) string {
	var (
		dns   *net.DNSError
		op    *net.OpError
		cert  *tls.CertificateVerificationError
		outer *url.Error
	)
	switch {
	case errors.As(err, &outer):
		return Why(outer.Err)
	case errors.Is(err, context.Canceled):
		return "canceled"
	case errors.Is(err, context.DeadlineExceeded), errors.Is(err, os.ErrDeadlineExceeded):
		return tooLate
	case errors.As(err, &dns):
		return "the host was not found"
	case errors.As(err, &cert):
		return "its certificate is not good"
	case errors.As(err, &op) && op.Op == "dial":
		return "no connection"
	case errors.As(err, &op):
		return "the connection was lost"
	}
	return "failed"
}

// Handler makes each request next serves a span, named after its route. With own, the callers are
// the platform's own services and the span goes on with their trace; anybody else's traceparent is
// not listened to.
func Handler(route string, own bool, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		from := ""
		if own {
			from = r.Header.Get("traceparent")
		}
		ctx, s := Begin(r.Context(), route, Server, from)
		if s == nil {
			next.ServeHTTP(w, r)
			return
		}
		sw, finished := &status{ResponseWriter: w}, false
		defer func() {
			s.Set("http.request.method", r.Method)
			if _, path, ok := strings.Cut(route, " "); ok {
				s.Set("http.route", path)
			}
			if id := w.Header().Get("Request-Id"); id != "" {
				s.Set("goonerspay.request_id", id)
			}
			if sw.code != 0 {
				s.Set("http.response.status_code", sw.code)
			}
			switch {
			case !finished:
				s.Fail("panic")
			case sw.code >= 500:
				s.Fail(http.StatusText(sw.code))
			}
			s.End()
		}()
		next.ServeHTTP(sw, r.WithContext(ctx))
		sw.code, finished = cmp.Or(sw.code, http.StatusOK), true
	})
}

type status struct {
	http.ResponseWriter
	code int
}

// Unwrap is for http.ResponseController.
func (w *status) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (w *status) WriteHeader(code int) {
	if w.code == 0 {
		w.code = code
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *status) Write(b []byte) (int, error) {
	if w.code == 0 {
		w.code = http.StatusOK
	}
	return w.ResponseWriter.Write(b)
}
