package metrics

import (
	"bytes"
	"context"
	"strings"
	"testing"
)

func TestExposition(t *testing.T) {
	r := NewRegistry()
	c := r.Counter("goonerspay_test_total", "Test counter.", "route", "code")
	c.Inc("POST /v1/refunds", "201")
	c.Add(2, "POST /v1/refunds", "201")
	c.Inc(`a"b`, "500")
	// What an alert waits for is there before it happens, at zero.
	r.Counter("goonerspay_failures_total", "Failures.")
	r.Counter("goonerspay_copies_total", "Copies.", "result").Known("sent", "error").Inc("sent")
	r.Gauge("goonerspay_backlog", "Backlog.", func(context.Context) ([]Sample, error) {
		return []Sample{{Value: 7}, {Labels: map[string]string{"kind": "x"}, Value: 1.5}}, nil
	})
	var b bytes.Buffer
	r.Write(context.Background(), &b)
	want := `# HELP goonerspay_copies_total Copies.
# TYPE goonerspay_copies_total counter
goonerspay_copies_total{result="error"} 0
goonerspay_copies_total{result="sent"} 1
# HELP goonerspay_failures_total Failures.
# TYPE goonerspay_failures_total counter
goonerspay_failures_total 0
# HELP goonerspay_test_total Test counter.
# TYPE goonerspay_test_total counter
goonerspay_test_total{code="201",route="POST /v1/refunds"} 3
goonerspay_test_total{code="500",route="a\"b"} 1
# HELP goonerspay_backlog Backlog.
# TYPE goonerspay_backlog gauge
goonerspay_backlog 7
goonerspay_backlog{kind="x"} 1.5
`
	if b.String() != want {
		t.Fatalf("got\n%s", b.String())
	}
	if !strings.Contains(b.String(), "# TYPE goonerspay_backlog gauge") {
		t.Fatal("gauge type missing")
	}
}

func TestHistogram(t *testing.T) {
	r := NewRegistry()
	h := r.Histogram("wait_seconds", "Waits.", []float64{0.1, 0.12, 1}, "route")
	for _, v := range []float64{0.05, 0.1, 0.12, 0.121, 3} { // a value at a bucket's end belongs to it
		h.Observe(v, "b")
	}
	h.Observe(0.5, "a")
	if r.Histogram("wait_seconds", "", nil) != h {
		t.Fatal("the same name is the same histogram")
	}
	var out bytes.Buffer
	r.Write(t.Context(), &out)
	want := `# HELP wait_seconds Waits.
# TYPE wait_seconds histogram
wait_seconds_bucket{le="0.1",route="a"} 0
wait_seconds_bucket{le="0.12",route="a"} 0
wait_seconds_bucket{le="1",route="a"} 1
wait_seconds_bucket{le="+Inf",route="a"} 1
wait_seconds_sum{route="a"} 0.5
wait_seconds_count{route="a"} 1
wait_seconds_bucket{le="0.1",route="b"} 2
wait_seconds_bucket{le="0.12",route="b"} 3
wait_seconds_bucket{le="1",route="b"} 4
wait_seconds_bucket{le="+Inf",route="b"} 5
wait_seconds_sum{route="b"} 3.391
wait_seconds_count{route="b"} 5
`
	if out.String() != want {
		t.Fatalf("got\n%s\nwant\n%s", out.String(), want)
	}
}
