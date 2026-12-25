package trace

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/monolito123/Gooners/payments/platform/internal/metrics"
	"github.com/monolito123/Gooners/payments/platform/internal/tracetest"
)

func TestMain(m *testing.M) {
	sendEvery, sendAgain, sendWithin = 100*time.Millisecond, 20*time.Millisecond, time.Second
	os.Exit(m.Run())
}

// tracing traces this process for the test. end stops that, and returns what the collector has then.
func tracing(t *testing.T, share float64) (c *tracetest.Collector, end func() []tracetest.Span) {
	t.Helper()
	c = tracetest.New(t)
	stop := Run(Settings{Endpoint: c.URL, Share: share}, "tested", "sandbox", slog.New(slog.DiscardHandler))
	t.Cleanup(stop)
	return c, func() []tracetest.Span { stop(); return c.Spans() }
}

// named returns the only span of that name.
func named(t *testing.T, spans []tracetest.Span, name string) tracetest.Span {
	t.Helper()
	var found []tracetest.Span
	for _, s := range spans {
		if s.Name == name {
			found = append(found, s)
		}
	}
	if len(found) != 1 {
		t.Fatalf("%d spans are called %q in %+v", len(found), name, spans)
	}
	return found[0]
}

func names(spans []tracetest.Span) string {
	var out []string
	for _, s := range spans {
		out = append(out, s.Name)
	}
	return strings.Join(out, ", ")
}

func TestATraceArrivesWhole(t *testing.T) {
	_, end := tracing(t, 1)
	before := time.Now()
	ctx, root := Begin(context.Background(), "POST /v1/sales", Server, "")
	root.Set("text", "a")
	root.Set("text", "b") // the last one counts
	root.Set("number", 3)
	root.Set("large", int64(1)<<60)
	root.Set("yes", true)
	root.Set("part", 0.5)
	inner, step := Start(ctx, "authorize", Internal)
	_, call := Start(inner, "card host", Client)
	call.Statement("SELECT\n\t 1", time.Now()) // not its own, but counted all the same
	call.Statement("SELECT 2  FROM slow", time.Now().Add(-time.Second))
	call.Waited(250 * time.Millisecond)
	call.Fail("no answer in time")
	call.End()
	call.End() // once is enough
	step.End()
	root.End()
	spans := end()
	if len(spans) != 4 {
		t.Fatalf("arrived: %s", names(spans))
	}
	r, s, c, slow := named(t, spans, "POST /v1/sales"), named(t, spans, "authorize"), named(t, spans, "card host"), named(t, spans, "slow statement")
	if r.Parent != "" || s.Parent != r.ID || c.Parent != s.ID || slow.Parent != c.ID {
		t.Errorf("who is under whom: %+v", spans)
	}
	for _, x := range spans {
		if x.Trace != root.ID() || x.Service != "tested" || x.Start.Before(before.Add(-2*time.Second)) || x.End.After(time.Now()) {
			t.Errorf("%+v", x)
		}
	}
	if r.Kind != 2 || s.Kind != 1 || c.Kind != 3 || slow.Kind != 3 {
		t.Errorf("kinds %d %d %d %d", r.Kind, s.Kind, c.Kind, slow.Kind)
	}
	if r.Attrs["text"] != "b" || r.Attrs["number"] != int64(3) || r.Attrs["large"] != int64(1)<<60 || r.Attrs["yes"] != true || r.Attrs["part"] != 0.5 {
		t.Errorf("attributes %v", r.Attrs)
	}
	if c.Failed != "no answer in time" || s.Failed != "" || r.Failed != "" {
		t.Errorf("failed: %q %q %q", c.Failed, s.Failed, r.Failed)
	}
	if sec, _ := c.Attrs["goonerspay.db.seconds"].(float64); c.Attrs["goonerspay.db.statements"] != int64(2) || sec < 1 || sec > 5 || c.Attrs["goonerspay.db.wait_seconds"] != 0.25 {
		t.Errorf("the database: %v", c.Attrs)
	}
	if slow.Attrs["db.query.text"] != "SELECT 2 FROM slow" || slow.End.Sub(slow.Start) < time.Second {
		t.Errorf("the slow statement: %+v", slow)
	}
}

func TestWhichTracesAreKept(t *testing.T) {
	c, end := tracing(t, 0)
	run := func(name, from string, f func(ctx context.Context, s *Span)) {
		ctx, s := Begin(context.Background(), name, Internal, from)
		_, before := Start(ctx, name+" before", Internal)
		before.End()
		f(ctx, s)
		s.End()
	}
	nothing := func(context.Context, *Span) {}
	run("fine", "", nothing)
	run("not of the share", "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-00", nothing)
	run("failed", "", func(ctx context.Context, _ *Span) {
		_, s := Start(ctx, "failed step", Internal)
		s.Fail("no connection")
		s.End()
	})
	run("asked for", "", func(_ context.Context, s *Span) { s.Keep() })
	run("of the share", "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01", nothing)
	spans := end()
	if got := names(spans); got != "failed, failed before, failed step, asked for, asked for before, of the share, of the share before" {
		t.Fatalf("kept: %s", got)
	}
	if s := named(t, spans, "of the share"); s.Trace != "4bf92f3577b34da6a3ce929d0e0e4736" || s.Parent != "00f067aa0ba902b7" {
		t.Errorf("%+v", s)
	}
	if n := len(c.Requests()); n != 1 {
		t.Errorf("sent in %d requests", n)
	}
	for share, want := range map[float64][2]float64{0: {0, 0}, 0.05: {0.04, 0.06}, 0.5: {0.48, 0.52}, 1: {1, 1}} {
		tr, n := &tracer{Settings: Settings{Share: share}}, 0
		for range 20_000 {
			var id [16]byte
			_, _ = rand.Read(id[:])
			if tr.shares(id) {
				n++
			}
		}
		if got := float64(n) / 20_000; got < want[0] || got > want[1] {
			t.Errorf("a share of %v kept %v", share, got)
		}
	}
	all := [16]byte{15: 1} // the least lucky ID there is
	if (&tracer{}).shares([16]byte(bytes.Repeat([]byte{0xff}, 16))) || !(&tracer{Settings: Settings{Share: 1}}).shares(all) {
		t.Error("nothing at 0, everything at 1")
	}
}

func TestTraceparent(t *testing.T) {
	good := "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-"
	for from, want := range map[string]struct{ sampled, ok bool }{
		good + "01": {true, true}, good + "00": {false, true}, good + "03": {true, true}, good + "02": {false, true},
		"": {}, "00": {}, good + "1": {}, good + "zz": {}, good + "01-more": {}, strings.ToUpper(good) + "01": {},
		"01" + good[2:] + "01": {}, "ff" + good[2:] + "01": {},
		"00-00000000000000000000000000000000-00f067aa0ba902b7-01": {}, "00-4bf92f3577b34da6a3ce929d0e0e4736-0000000000000000-01": {},
		"00-4bf92f3577b34da6a3ce929d0e0e473-00f067aa0ba902b77-01": {}, "00-4bf92f3577b34da6a3ce929d0e0e473x-00f067aa0ba902b7-01": {},
	} {
		var id [16]byte
		parent, sampled, ok := parse(from, &id)
		if sampled != want.sampled || ok != want.ok || ok != (id != [16]byte{}) || ok != (parent != [8]byte{}) {
			t.Errorf("%q: %v %v %x %x", from, sampled, ok, id, parent)
		}
	}
	_, _ = tracing(t, 0)
	ctx, s := Begin(context.Background(), "x", Internal, "")
	defer s.End()
	if got := Traceparent(ctx); !regexp.MustCompile(`^00-[0-9a-f]{32}-[0-9a-f]{16}-00$`).MatchString(got) {
		t.Errorf("%q", got)
	}
	if s.Keep(); !strings.HasSuffix(Traceparent(ctx), "-01") {
		t.Errorf("%q", Traceparent(ctx))
	}
}

// What a request leaves running ends after its answer: the trace goes out with the last step, and
// what begins after that by itself.
func TestTheLastStepSendsTheTrace(t *testing.T) {
	c, end := tracing(t, 1)
	ctx, root := Begin(context.Background(), "request", Server, "")
	_, slow := Start(ctx, "still running", Internal)
	root.End()
	time.Sleep(3 * sendEvery)
	if got := c.Spans(); len(got) != 0 {
		t.Fatalf("sent too early: %s", names(got))
	}
	slow.End()
	_, late := Start(ctx, "afterwards", Internal)
	late.End()
	spans := end()
	if got := names(spans); got != "request, still running, afterwards" {
		t.Fatalf("arrived: %s", got)
	}
	if r, l := named(t, spans, "request"), named(t, spans, "afterwards"); l.Parent != r.ID || l.Trace != r.Trace {
		t.Errorf("%+v is not under %+v", l, r)
	}
}

func TestALongJobIsCutShort(t *testing.T) {
	_, end := tracing(t, 1)
	ctx, root := Begin(context.Background(), "job", Internal, "")
	for range 600 {
		in, s := Start(ctx, "one", Internal)
		_, below := Start(in, "below", Internal)
		below.End()
		s.End()
	}
	root.End()
	spans := end()
	if len(spans) != maxSpans || named(t, spans, "job").Attrs["goonerspay.spans_left_out"] != int64(1201-maxSpans) {
		t.Errorf("%d spans, %v", len(spans), named(t, spans, "job").Attrs)
	}
}

func TestQueuedWork(t *testing.T) {
	_, end := tracing(t, 0)
	ctx, s := Begin(context.Background(), "sale", Server, "")
	s.Keep()
	queued := time.Now().Add(-90 * time.Second)
	from := Traceparent(ctx)
	s.End()
	Queued(from, "webhook payment.captured", Client, queued, queued.Add(80*time.Second), "", "goonerspay.attempt", 2)
	Queued(from, "webhook payment.refunded", Client, queued, queued.Add(80*time.Second), "no connection")
	Queued("", "nobody traced this", Client, queued, queued, "no connection")
	spans := end()
	if got := names(spans); got != "sale, webhook payment.captured, webhook payment.refunded" {
		t.Fatalf("arrived: %s", got)
	}
	w := named(t, spans, "webhook payment.captured")
	if sale := named(t, spans, "sale"); w.Parent != sale.ID || w.Trace != sale.Trace || w.Attrs["goonerspay.queued_seconds"] != 80.0 || w.Attrs["goonerspay.attempt"] != int64(2) ||
		w.End.Sub(w.Start) < 9*time.Second || w.Failed != "" {
		t.Errorf("%+v", w)
	}
	if f := named(t, spans, "webhook payment.refunded"); f.Failed != "no connection" {
		t.Errorf("%+v", f)
	}
}

func TestHandler(t *testing.T) {
	_, end := tracing(t, 1)
	const theirs = "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01"
	call := func(route string, own bool, h http.HandlerFunc) (code int) {
		r := httptest.NewRequest("POST", "/v1/customers/12345678909", nil)
		r.Header.Set("traceparent", theirs)
		w := httptest.NewRecorder()
		w.Header().Set("Request-Id", "req_"+route[len(route)-3:])
		defer func() {
			if recover() != nil {
				code = 599
			}
		}()
		Handler(route, own, h).ServeHTTP(w, r)
		return w.Code
	}
	call("POST /v1/ok", false, func(http.ResponseWriter, *http.Request) {})
	call("POST /v1/own", true, func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(201); w.WriteHeader(500) })
	call("POST /v1/404", false, func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(404) })
	call("POST /v1/503", false, func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(503) })
	call("POST /v1/body", false, func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "hello")
		if http.NewResponseController(w).Flush() != nil {
			t.Error("the writer below is out of reach")
		}
		_, s := Start(r.Context(), "inside", Internal)
		s.End()
	})
	if call("POST /v1/bad", false, func(http.ResponseWriter, *http.Request) { panic("4111111111111111") }) != 599 {
		t.Error("the panic was swallowed")
	}
	spans := end()
	for name, want := range map[string]struct {
		code   int64
		failed string
	}{"ok": {200, ""}, "own": {201, ""}, "404": {404, ""}, "503": {503, "Service Unavailable"}, "body": {200, ""}, "bad": {0, "panic"}} {
		s := named(t, spans, "POST /v1/"+name)
		code, _ := s.Attrs["http.response.status_code"].(int64)
		if s.Kind != 2 || code != want.code || s.Failed != want.failed || s.Attrs["http.route"] != "/v1/"+name || s.Attrs["http.request.method"] != "POST" ||
			s.Attrs["goonerspay.request_id"] != "req_"+("/v1/" + name)[len(name)+1:] {
			t.Errorf("%s: %+v", name, s)
		}
		// Only the platform's own services go on with a trace that came with a request.
		if own := s.Trace == "4bf92f3577b34da6a3ce929d0e0e4736" && s.Parent == "00f067aa0ba902b7"; own != (name == "own") {
			t.Errorf("%s: trace %s under %q", name, s.Trace, s.Parent)
		}
	}
	if in, body := named(t, spans, "inside"), named(t, spans, "POST /v1/body"); in.Parent != body.ID {
		t.Errorf("%+v", in)
	}
}

func TestCallsToOthers(t *testing.T) {
	c, end := tracing(t, 1)
	var got []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = append(got, r.Header.Get("traceparent"))
		if strings.Contains(r.URL.Path, "broken") {
			w.WriteHeader(502)
		}
	}))
	defer srv.Close()
	private := httptest.NewTLSServer(http.NotFoundHandler())
	private.Config.ErrorLog = slog.NewLogLogger(slog.DiscardHandler, 0)
	defer private.Close()
	silent, err := net.Listen("tcp", "127.0.0.1:0") // takes connections, and answers nothing
	if err != nil {
		t.Fatal(err)
	}
	defer silent.Close()
	closed, _ := net.Listen("tcp", "127.0.0.1:0")
	closed.Close()

	call := func(name string, client *http.Client, url string) {
		ctx, s := Begin(context.Background(), name, Internal, "")
		defer s.End()
		req, _ := http.NewRequestWithContext(ctx, "GET", url, nil)
		if resp, err := client.Do(req); err == nil {
			resp.Body.Close()
		}
		if req.Header.Get("traceparent") != "" {
			t.Error("the caller's request was changed")
		}
	}
	call("others", HTTP(time.Second), srv.URL+"/keys/12345678909?name=Maria")
	call("ours", &http.Client{Transport: Within(nil)}, srv.URL+"/sign")
	call("broken", HTTP(time.Second), srv.URL+"/broken")
	call("silent", HTTP(100*time.Millisecond), "http://"+silent.Addr().String())
	call("closed", HTTP(time.Second), "http://"+closed.Addr().String())
	call("stranger", HTTP(time.Second), private.URL)
	spans := end()
	under := func(name string) tracetest.Span {
		root := named(t, spans, name)
		for _, s := range spans {
			if s.Parent == root.ID {
				return s
			}
		}
		t.Fatalf("no call under %s", name)
		return tracetest.Span{}
	}
	for name, failed := range map[string]string{"others": "", "ours": "", "broken": "Bad Gateway", "silent": "no answer in time", "closed": "no connection", "stranger": "its certificate is not good"} {
		if s := under(name); s.Failed != failed || s.Kind != 3 || s.Name != "GET 127.0.0.1" || s.Attrs["server.address"] != "127.0.0.1" {
			t.Errorf("%s: %+v", name, s)
		}
	}
	if s := under("ours"); len(got) != 3 || got[0] != "" || got[1] != "00-"+s.Trace+"-"+s.ID+"-01" || got[2] != "" {
		t.Errorf("traceparents sent: %q", got)
	}
	if strings.Contains(c.Raw(), "Maria") || strings.Contains(c.Raw(), "12345678909") {
		t.Error("the path left with the trace")
	}
	for err, want := range map[error]string{context.Canceled: "canceled", &net.DNSError{Name: "psp.example"}: "the host was not found", errors.New("psp.example is odd"): "failed",
		&net.OpError{Op: "read", Err: io.ErrUnexpectedEOF}: "the connection was lost"} {
		if got := Why(err); got != want {
			t.Errorf("%v: %q", err, got)
		}
	}
}

func TestNoCardNumberLeaves(t *testing.T) {
	c, end := tracing(t, 1)
	_, s := Begin(context.Background(), "sale with 4111111111111111", Internal, "")
	s.Set("note", "card 5555 5555 5555 4444, end")
	s.Fail("refused 4111-1111-1111-1111")
	s.End()
	spans := end()
	if len(spans) != 1 || spans[0].Name != "sale with [card number]" || spans[0].Attrs["note"] != "card [card number], end" || spans[0].Failed != "refused [card number]" {
		t.Errorf("%+v", spans)
	}
	for _, number := range []string{"4111111111111111", "5555 5555 5555 4444", "4111-1111-1111-1111"} { // whole: the times and IDs beside them are digits too
		if strings.Contains(c.Raw(), number) {
			t.Error(c.Raw())
		}
	}
}

func TestACollectorInTrouble(t *testing.T) {
	counted := func() (sent, dropped string) {
		var b strings.Builder
		metrics.Default.Write(t.Context(), &b)
		value := func(result string) string {
			if m := regexp.MustCompile(`goonerspay_trace_spans_total\{result="` + result + `"\} (\S+)`).FindStringSubmatch(b.String()); m != nil {
				return m[1]
			}
			return "0"
		}
		return value("sent"), value("dropped")
	}
	one := func(name string) {
		_, s := Begin(context.Background(), name, Internal, "")
		s.End()
	}
	t.Run("busy", func(t *testing.T) {
		c, end := tracing(t, 1)
		c.Then(tracetest.Answer{Status: 503}, tracetest.Answer{Status: 429})
		sent, _ := counted()
		one("patience")
		if got := names(end()); got != "patience" || len(c.Requests()) != 3 {
			t.Errorf("%q after %d requests", got, len(c.Requests()))
		}
		if now, _ := counted(); now == sent {
			t.Error("not counted as sent")
		}
	})
	t.Run("refuses", func(t *testing.T) {
		c, end := tracing(t, 1)
		c.Then(tracetest.Answer{Status: 400}, tracetest.Answer{Status: 200, Body: `{"partialSuccess":{"rejectedSpans":"1","errorMessage":"too old"}}`})
		_, dropped := counted()
		one("never again")
		time.Sleep(3 * sendEvery)
		if len(c.Requests()) != 1 {
			t.Fatalf("%d requests: a refusal is not asked again", len(c.Requests()))
		}
		_, after := counted()
		one("half taken")
		end()
		if _, last := counted(); after == dropped || last == after {
			t.Errorf("dropped: %s, then %s, then %s", dropped, after, last)
		}
	})
	t.Run("stops while sending", func(t *testing.T) {
		asked := make(chan bool, 9) // whether the sender waited for the answer
		began := make(chan struct{}, 9)
		srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
			_, _ = io.Copy(io.Discard, r.Body)
			began <- struct{}{}
			select {
			case <-r.Context().Done():
				asked <- false
			case <-time.After(sendWithin / 10):
				asked <- true
			}
		}))
		defer srv.Close()
		stop := Run(Settings{Endpoint: srv.URL, Share: 1}, "tested", "sandbox", slog.New(slog.DiscardHandler))
		_, dropped := counted()
		one("under way")
		<-began
		one("left")
		stop()
		if _, now := counted(); now != dropped || len(asked) != 2 || !<-asked || !<-asked {
			t.Errorf("dropped %s, then %s: what is under way when the process stops still arrives", dropped, now)
		}
	})
	t.Run("hangs", func(t *testing.T) {
		stuck := make(chan struct{})
		srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
			_, _ = io.Copy(io.Discard, r.Body)
			<-stuck
		}))
		defer srv.Close()
		defer close(stuck)
		stop := Run(Settings{Endpoint: srv.URL, Share: 1}, "tested", "sandbox", slog.New(slog.DiscardHandler))
		start := time.Now()
		for range maxWaiting + maxBatch + 500 {
			one("quick")
		}
		if d := time.Since(start); d > time.Second {
			t.Errorf("the work waited %s for the collector", d)
		}
		tr := current.Load()
		if n := tr.held.Load(); n > maxWaiting+2*maxBatch {
			t.Errorf("%d spans are held", n)
		}
		start = time.Now()
		if stop(); time.Since(start) > 2*sendWithin { // half of it, and writing the spans down on a busy machine
			t.Errorf("stopping took %s", time.Since(start))
		}
		if n := tr.held.Load(); n != 0 {
			t.Errorf("%d spans are still held", n)
		}
	})
}

func TestTracesOff(t *testing.T) {
	Run(Settings{}, "tested", "sandbox", nil)()
	ctx, s := Begin(context.Background(), "x", Internal, "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01")
	if s != nil || From(ctx) != nil || Traceparent(ctx) != "" {
		t.Fatal("something is traced")
	}
	ctx, s = Start(ctx, "y", Internal)
	s.Set("a", 1)
	s.Fail("b")
	s.Keep()
	s.Statement("SELECT 1", time.Now().Add(-time.Hour))
	s.Waited(time.Second)
	s.End()
	Queued("00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01", "z", Client, time.Now(), time.Now(), "")
	var b bytes.Buffer
	slog.New(slog.NewJSONHandler(&b, nil)).Info("line", Attr(ctx))
	if strings.Contains(b.String(), "trace_id") || !strings.Contains(b.String(), "line") {
		t.Error(b.String())
	}
	w := httptest.NewRecorder()
	Handler("GET /x", true, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if From(r.Context()) != nil {
			t.Error("something is traced")
		}
		w.WriteHeader(204)
	})).ServeHTTP(w, httptest.NewRequest("GET", "/x", nil))
	if w.Code != 204 {
		t.Error(w.Code)
	}
}

func TestSettings(t *testing.T) {
	set := func(endpoint, headers, share string) {
		t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", endpoint)
		t.Setenv("OTEL_EXPORTER_OTLP_HEADERS", headers)
		t.Setenv("TRACES_SHARE", share)
	}
	set("", "", "")
	if s, err := ReadSettings(); err != nil || s.Endpoint != "" || s.Share != 0.05 || len(s.Header) != 0 {
		t.Errorf("%+v %v", s, err)
	}
	set("https://collector.example/otlp/", "x-api-key=a%20b, tenant = goonerspay ,", "0.25")
	if s, err := ReadSettings(); err != nil || s.Endpoint != "https://collector.example/otlp" || s.Share != 0.25 || s.Header.Get("X-Api-Key") != "a b" || s.Header.Get("Tenant") != "goonerspay" || len(s.Header) != 2 {
		t.Errorf("%+v %v", s, err)
	}
	for _, bad := range [][3]string{{"collector:4318", "", ""}, {"grpc://collector:4317", "", ""}, {"http://", "", ""}, {"", "key", ""}, {"", "key=%zz", ""}, {"", "", "-0.1"}, {"", "", "1.1"}, {"", "", "NaN"}, {"", "", "5%"}} {
		set(bad[0], bad[1], bad[2])
		if s, err := ReadSettings(); err == nil {
			t.Errorf("%q was taken: %+v", bad, s)
		} else if strings.Contains(err.Error(), "%zz") {
			t.Errorf("the message shows a key: %v", err)
		}
	}
	// What the collector asks for goes with every request.
	c := tracetest.New(t)
	stop := Run(Settings{Endpoint: c.URL, Header: http.Header{"X-Api-Key": {"secret"}}, Share: 1}, "tested", "sandbox", slog.New(slog.NewTextHandler(os.Stderr, nil)))
	_, s := Begin(context.Background(), "x", Internal, "")
	s.End()
	stop()
	if r := c.Requests(); len(r) != 1 || r[0].Get("X-Api-Key") != "secret" {
		t.Errorf("%v", r)
	}
}
