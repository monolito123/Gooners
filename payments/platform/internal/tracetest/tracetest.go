// Package tracetest is an OpenTelemetry collector for tests: it keeps the spans it is sent, and
// refuses whatever OTLP's JSON does not allow.
package tracetest

import (
	"bytes"
	"compress/gzip"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Collector takes OTLP over HTTP at URL.
type Collector struct {
	URL string

	t        T
	mu       sync.Mutex
	answers  []Answer
	spans    []Span
	raw      bytes.Buffer
	requests []http.Header
}

// Answer is what the collector answers one request with. It keeps the spans of a 2xx.
type Answer struct {
	Status int
	Body   string
}

// A Span as it arrived.
type Span struct {
	Service           string
	Trace, ID, Parent string
	Name              string
	Kind              int
	Start, End        time.Time
	Attrs             map[string]any // string, bool, int64 or float64
	Failed            string         // the status message of a failed span
}

// T is the test that asks: a *testing.T, or the smoke test.
type T interface {
	Errorf(format string, args ...any)
	Cleanup(func())
}

// New starts a collector that ends with the test.
func New(t T) *Collector {
	c := &Collector{t: t}
	srv := httptest.NewServer(http.HandlerFunc(c.serve))
	t.Cleanup(srv.Close)
	c.URL = srv.URL
	return c
}

// Then has the next requests answered like this, one each; the ones after them are taken.
func (c *Collector) Then(answers ...Answer) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.answers = append(c.answers, answers...)
}

// Spans are those taken so far.
func (c *Collector) Spans() []Span {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]Span{}, c.spans...)
}

// Requests are the headers of every request so far.
func (c *Collector) Requests() []http.Header {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]http.Header{}, c.requests...)
}

// Raw is everything that arrived, as it was written.
func (c *Collector) Raw() string { c.mu.Lock(); defer c.mu.Unlock(); return c.raw.String() }

func (c *Collector) serve(w http.ResponseWriter, r *http.Request) {
	spans, raw, err := read(r)
	c.mu.Lock()
	defer c.mu.Unlock()
	c.requests = append(c.requests, r.Header.Clone())
	c.raw.Write(raw)
	if err != nil {
		c.t.Errorf("not what OTLP allows: %v in %s", err, raw)
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	a := Answer{http.StatusOK, "{}"}
	if len(c.answers) > 0 {
		a, c.answers = c.answers[0], c.answers[1:]
	}
	if a.Status/100 == 2 {
		c.spans = append(c.spans, spans...)
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(a.Status)
	_, _ = io.WriteString(w, a.Body)
}

type value struct {
	StringValue *string  `json:"stringValue"`
	BoolValue   *bool    `json:"boolValue"`
	IntValue    *string  `json:"intValue"` // 64 bits: decimal digits in a string
	DoubleValue *float64 `json:"doubleValue"`
}

type attribute struct {
	Key   string `json:"key"`
	Value value  `json:"value"`
}

type export struct {
	ResourceSpans []struct {
		Resource struct {
			Attributes []attribute `json:"attributes"`
		} `json:"resource"`
		ScopeSpans []struct {
			Scope struct {
				Name string `json:"name"`
			} `json:"scope"`
			Spans []struct {
				TraceID    string      `json:"traceId"`
				SpanID     string      `json:"spanId"`
				ParentID   string      `json:"parentSpanId"`
				Name       string      `json:"name"`
				Kind       int         `json:"kind"`
				Start      string      `json:"startTimeUnixNano"`
				End        string      `json:"endTimeUnixNano"`
				Attributes []attribute `json:"attributes"`
				Status     *struct {
					Code    int    `json:"code"`
					Message string `json:"message"`
				} `json:"status"`
			} `json:"spans"`
		} `json:"scopeSpans"`
	} `json:"resourceSpans"`
}

func read(r *http.Request) (out []Span, raw []byte, err error) {
	if r.Method != http.MethodPost || r.URL.Path != "/v1/traces" || r.Header.Get("Content-Type") != "application/json" {
		return nil, nil, fmt.Errorf("%s %s of %q", r.Method, r.URL.Path, r.Header.Get("Content-Type"))
	}
	body := io.Reader(r.Body)
	if r.Header.Get("Content-Encoding") == "gzip" {
		if body, err = gzip.NewReader(r.Body); err != nil {
			return nil, nil, err
		}
	}
	if raw, err = io.ReadAll(body); err != nil {
		return nil, raw, err
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	var in export
	if err := dec.Decode(&in); err != nil {
		return nil, raw, err
	}
	for _, rs := range in.ResourceSpans {
		about, err := attributes(rs.Resource.Attributes)
		if err != nil {
			return nil, raw, err
		}
		service, _ := about["service.name"].(string)
		if service == "" {
			return nil, raw, errors.New("no service.name")
		}
		for _, ss := range rs.ScopeSpans {
			for _, s := range ss.Spans {
				if !id(s.TraceID, 32) || !id(s.SpanID, 16) || s.ParentID != "" && !id(s.ParentID, 16) || s.Name == "" || s.Kind < 1 || s.Kind > 5 {
					return nil, raw, fmt.Errorf("a span that is none: %+v", s)
				}
				span := Span{Service: service, Trace: s.TraceID, ID: s.SpanID, Parent: s.ParentID, Name: s.Name, Kind: s.Kind}
				start, err1 := strconv.ParseInt(s.Start, 10, 64)
				end, err2 := strconv.ParseInt(s.End, 10, 64)
				if err1 != nil || err2 != nil || end < start {
					return nil, raw, fmt.Errorf("from %q to %q", s.Start, s.End)
				}
				span.Start, span.End = time.Unix(0, start), time.Unix(0, end)
				if span.Attrs, err = attributes(s.Attributes); err != nil {
					return nil, raw, err
				}
				if s.Status != nil {
					if s.Status.Code != 2 || s.Status.Message == "" {
						return nil, raw, fmt.Errorf("status %+v", *s.Status)
					}
					span.Failed = s.Status.Message
				}
				out = append(out, span)
			}
		}
	}
	return out, raw, nil
}

func id(s string, n int) bool {
	_, err := hex.DecodeString(s)
	return err == nil && len(s) == n && strings.ToLower(s) == s && strings.Trim(s, "0") != ""
}

func attributes(in []attribute) (map[string]any, error) {
	out := map[string]any{}
	for _, a := range in {
		if _, twice := out[a.Key]; twice || a.Key == "" {
			return nil, fmt.Errorf("attribute %q twice, or without a name", a.Key)
		}
		switch v := a.Value; {
		case v.StringValue != nil:
			out[a.Key] = *v.StringValue
		case v.BoolValue != nil:
			out[a.Key] = *v.BoolValue
		case v.DoubleValue != nil:
			out[a.Key] = *v.DoubleValue
		case v.IntValue != nil:
			n, err := strconv.ParseInt(*v.IntValue, 10, 64)
			if err != nil {
				return nil, err
			}
			out[a.Key] = n
		default:
			return nil, fmt.Errorf("attribute %s has no value", a.Key)
		}
	}
	return out, nil
}
