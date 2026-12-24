package trace

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"runtime/debug"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/monolito123/Gooners/payments/platform/internal/metrics"
	"github.com/monolito123/Gooners/payments/platform/internal/pan"
)

// Settings say where traces go and which.
type Settings struct {
	// Endpoint is the collector's address for OTLP over HTTP, such as http://collector:4318. Empty,
	// nothing is traced.
	Endpoint string
	// Header is what the collector asks for, such as an API key.
	Header http.Header
	// Share is how many of the traces without a failure are kept, from 0 to 1.
	Share float64
}

// ReadSettings reads OTEL_EXPORTER_OTLP_ENDPOINT and OTEL_EXPORTER_OTLP_HEADERS, which mean what
// OpenTelemetry says they do, and TRACES_SHARE.
func ReadSettings() (s Settings, err error) {
	s = Settings{Endpoint: strings.TrimRight(os.Getenv("OTEL_EXPORTER_OTLP_ENDPOINT"), "/"), Header: http.Header{}, Share: 0.05}
	if u, err := url.Parse(s.Endpoint); s.Endpoint != "" && (err != nil || u.Host == "" || u.Scheme != "http" && u.Scheme != "https") {
		return s, errors.New("OTEL_EXPORTER_OTLP_ENDPOINT is an http(s) address, such as http://collector:4318")
	}
	for _, kv := range strings.Split(os.Getenv("OTEL_EXPORTER_OTLP_HEADERS"), ",") {
		if strings.TrimSpace(kv) == "" {
			continue
		}
		k, v, ok := strings.Cut(kv, "=")
		if v, err = url.PathUnescape(strings.TrimSpace(v)); !ok || err != nil {
			return s, errors.New("OTEL_EXPORTER_OTLP_HEADERS is name=value,name=value, the values percent-encoded")
		}
		s.Header.Set(strings.TrimSpace(k), v)
	}
	if v := os.Getenv("TRACES_SHARE"); v != "" {
		if s.Share, err = strconv.ParseFloat(v, 64); err != nil || !(s.Share >= 0 && s.Share <= 1) {
			return s, errors.New("TRACES_SHARE is between 0 and 1")
		}
	}
	return s, nil
}

var mSpans = metrics.Default.Counter("goonerspay_trace_spans_total", "Spans of kept traces, by what became of them (sent, dropped).", "result").Known("sent", "dropped")

const (
	maxWaiting = 2048    // traces, and
	maxHeld    = 1 << 14 // spans
	maxBatch   = 64
	sendTries  = 3
)

// Variables only for the tests, which do not wait this long.
var (
	sendEvery  = 2 * time.Second
	sendAgain  = time.Second // before the second try; twice that before the third
	sendWithin = 10 * time.Second
)

type tracer struct {
	Settings
	resource []map[string]any
	client   *http.Client
	log      *slog.Logger
	waiting  chan batch
	held     atomic.Int64 // spans waiting, or being sent
}

// A batch is the spans of a part whose last one has ended.
type batch struct {
	part  *part
	spans []*Span
	left  int64
}

// Run traces this process from now on, as service in environment env, and sends what is kept. The
// function it returns stops that and sends what is left.
func Run(set Settings, service, env string, log *slog.Logger) (stop func()) {
	if set.Endpoint == "" {
		return func() {}
	}
	host, _ := os.Hostname()
	t := &tracer{Settings: set, client: &http.Client{Timeout: sendWithin}, log: log, waiting: make(chan batch, maxWaiting),
		resource: attributes([]attr{{"service.name", service}, {"service.version", version()}, {"service.instance.id", host + "-" + strconv.Itoa(os.Getpid())}, {"deployment.environment.name", env}})}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); t.run(ctx) }()
	current.Store(t)
	return func() {
		current.CompareAndSwap(t, nil)
		cancel()
		<-done
	}
}

// version is the commit the program was built from.
func version() string {
	if b, ok := debug.ReadBuildInfo(); ok {
		for _, s := range b.Settings {
			if s.Key == "vcs.revision" {
				return s.Value
			}
		}
	}
	return "unknown"
}

// enqueue never waits: a collector that is slow or down costs traces, not sales.
func (t *tracer) enqueue(b batch) {
	n := int64(len(b.spans))
	if t.held.Add(n) <= maxHeld {
		select {
		case t.waiting <- b:
			return
		default:
		}
	}
	t.held.Add(-n)
	mSpans.Add(float64(n), "dropped")
}

func (t *tracer) run(ctx context.Context) {
	// What is being sent when the process stops, and what is left then, still get a moment together.
	sending, giveUp := context.WithCancel(context.Background())
	defer giveUp()
	defer context.AfterFunc(ctx, func() { time.AfterFunc(sendWithin/2, giveUp) })()
	tick := time.NewTicker(sendEvery)
	defer tick.Stop()
	var todo []batch
	for {
		full := false
		select {
		case b := <-t.waiting:
			todo = append(todo, b)
			full = len(todo) == maxBatch
		case <-tick.C:
			full = len(todo) > 0
		case <-ctx.Done():
			for {
				select {
				case b := <-t.waiting:
					todo = append(todo, b)
					continue
				default:
				}
				break
			}
			t.send(sending, todo)
			return
		}
		if full {
			t.send(sending, todo)
			todo = nil
		}
	}
}

func (t *tracer) send(ctx context.Context, todo []batch) {
	n := 0
	for _, b := range todo {
		n += len(b.spans)
	}
	if n == 0 {
		return
	}
	defer t.held.Add(-int64(n))
	refused, err := t.post(ctx, t.encode(todo))
	if err != nil {
		t.log.Warn("traces not sent", "spans", n, "err", err)
		refused = n
	}
	if refused = min(refused, n); refused > 0 {
		mSpans.Add(float64(refused), "dropped")
	}
	mSpans.Add(float64(n-refused), "sent")
}

// post sends a request (OTLP over HTTP) and returns how many of its spans the collector refused. It
// tries again only after the answers that ask for it.
func (t *tracer) post(ctx context.Context, body []byte) (refused int, err error) {
	for try := 1; ; try++ {
		again := false
		refused, again, err = t.once(ctx, body)
		if err == nil || !again || try == sendTries {
			return refused, err
		}
		select {
		case <-ctx.Done():
			return 0, err
		case <-time.After(time.Duration(try) * sendAgain):
		}
	}
}

func (t *tracer) once(ctx context.Context, body []byte) (refused int, again bool, err error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, t.Endpoint+"/v1/traces", bytes.NewReader(body))
	if err != nil {
		return 0, false, err
	}
	for k, v := range t.Header {
		req.Header[k] = v
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Content-Encoding", "gzip")
	resp, err := t.client.Do(req)
	if err != nil {
		return 0, true, err
	}
	defer resp.Body.Close()
	answer, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	switch resp.StatusCode {
	case http.StatusOK, http.StatusAccepted, http.StatusNoContent:
		var out struct {
			PartialSuccess struct {
				RejectedSpans json.RawMessage `json:"rejectedSpans"` // "3", or 3
				ErrorMessage  string          `json:"errorMessage"`
			} `json:"partialSuccess"`
		}
		_ = json.Unmarshal(answer, &out)
		if refused, _ = strconv.Atoi(strings.Trim(string(out.PartialSuccess.RejectedSpans), `"`)); refused > 0 {
			t.log.Warn("the collector refused spans", "spans", refused, "why", out.PartialSuccess.ErrorMessage)
		}
		return refused, false, nil
	case http.StatusTooManyRequests, http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
		again = true
	}
	return 0, again, fmt.Errorf("the collector answered HTTP %d", resp.StatusCode)
}

// encode writes an ExportTraceServiceRequest in OTLP's JSON: IDs in hex, 64-bit numbers as strings,
// enumerations as numbers.
func (t *tracer) encode(todo []batch) []byte {
	var spans []map[string]any
	for _, b := range todo {
		b.part.mu.Lock()
		for i, s := range b.spans {
			attrs := s.attrs
			if s.statements > 0 {
				attrs = append(attrs, attr{"goonerspay.db.statements", s.statements}, attr{"goonerspay.db.seconds", s.inSQL.Seconds()})
			}
			if s.forSQL > 0 {
				attrs = append(attrs, attr{"goonerspay.db.wait_seconds", s.forSQL.Seconds()})
			}
			if i == 0 && b.left > 0 {
				attrs = append(attrs, attr{"goonerspay.spans_left_out", b.left})
			}
			out := map[string]any{"traceId": hex.EncodeToString(b.part.trace[:]), "spanId": hex.EncodeToString(s.id[:]), "name": pan.Mask(s.name), "kind": int(s.kind),
				"startTimeUnixNano": strconv.FormatInt(s.start.UnixNano(), 10), "endTimeUnixNano": strconv.FormatInt(s.end.UnixNano(), 10)}
			if s.parent != [8]byte{} {
				out["parentSpanId"] = hex.EncodeToString(s.parent[:])
			}
			if len(attrs) > 0 {
				out["attributes"] = attributes(attrs)
			}
			if s.failed != "" {
				out["status"] = map[string]any{"code": 2, "message": pan.Mask(s.failed)}
			}
			spans = append(spans, out)
		}
		b.part.mu.Unlock()
	}
	var buf bytes.Buffer
	zip := gzip.NewWriter(&buf)
	_ = json.NewEncoder(zip).Encode(map[string]any{"resourceSpans": []any{map[string]any{
		"resource":   map[string]any{"attributes": t.resource},
		"scopeSpans": []any{map[string]any{"scope": map[string]any{"name": "goonerspay"}, "spans": spans}},
	}}})
	_ = zip.Close()
	return buf.Bytes()
}

func attributes(in []attr) []map[string]any {
	out := make([]map[string]any, len(in))
	for i, a := range in {
		var v map[string]any
		switch x := a.value.(type) {
		case string:
			v = map[string]any{"stringValue": pan.Mask(x)}
		case bool:
			v = map[string]any{"boolValue": x}
		case int:
			v = map[string]any{"intValue": strconv.Itoa(x)}
		case int64:
			v = map[string]any{"intValue": strconv.FormatInt(x, 10)}
		case float64:
			v = map[string]any{"doubleValue": x}
		default:
			panic(fmt.Sprintf("trace: %s is a %T", a.key, x))
		}
		out[i] = map[string]any{"key": a.key, "value": v}
	}
	return out
}
