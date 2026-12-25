package api

import (
	"bytes"
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/monolito123/Gooners/payments/platform/internal/metrics"
	"github.com/monolito123/Gooners/payments/platform/internal/trace"
	"github.com/monolito123/Gooners/payments/platform/internal/tracetest"
)

// A handler that breaks counts as the 500 its caller gets, and the log names the request and its
// trace. The caller learns nothing but the request's ID.
func TestAHandlerThatBreaks(t *testing.T) {
	c := tracetest.New(t)
	stop := trace.Run(trace.Settings{Endpoint: c.URL}, "tested", "sandbox", slog.New(slog.DiscardHandler))
	defer stop()
	var logs bytes.Buffer
	s := &Server{log: slog.New(slog.NewTextHandler(&logs, nil))}
	mux := http.NewServeMux()
	mux.Handle("GET /v1/breaks", s.instrument("GET /v1/breaks", http.HandlerFunc(func(http.ResponseWriter, *http.Request) { panic("a nil map") })))
	mux.Handle("GET /v1/silent", s.instrument("GET /v1/silent", http.HandlerFunc(func(http.ResponseWriter, *http.Request) {})))
	h := s.requestID(mux)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest("GET", "/v1/breaks", nil))
	id := w.Header().Get("Request-Id")
	if w.Code != 500 || id == "" || !strings.Contains(w.Body.String(), id) || strings.Contains(w.Body.String(), "nil map") {
		t.Errorf("answered %d %s", w.Code, w.Body)
	}
	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/v1/silent", nil))
	stop()
	spans := c.Spans()
	if len(spans) != 1 || spans[0].Failed != "Internal Server Error" {
		t.Fatalf("%+v", spans)
	}
	if line := logs.String(); !strings.Contains(line, `msg=panic path=/v1/breaks request_id=`+id+` err="a nil map" trace_id=`+spans[0].Trace) {
		t.Error(line)
	}
	var b strings.Builder
	metrics.Default.Write(context.Background(), &b)
	for _, want := range []string{`goonerspay_http_requests_total{code="500",route="GET /v1/breaks"} 1`, `goonerspay_http_requests_total{code="200",route="GET /v1/silent"} 1`} {
		if !strings.Contains(b.String(), want+"\n") {
			t.Errorf("not counted: %s", want)
		}
	}
}
