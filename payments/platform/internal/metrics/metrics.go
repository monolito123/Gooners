// Package metrics exposes counters, histograms and scrape-time gauges in the Prometheus text
// format (version 0.0.4), without a client library: the platform needs a handful of series and
// no dependency for them.
package metrics

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Sample is one gauge value with its labels.
type Sample struct {
	Labels map[string]string
	Value  float64
}

// GaugeFunc computes a gauge's samples at scrape time.
type GaugeFunc func(ctx context.Context) ([]Sample, error)

type gauge struct {
	name, help string
	f          GaugeFunc
}

// Registry holds the series.
type Registry struct {
	mu         sync.Mutex
	counters   map[string]*CounterVec
	histograms map[string]*HistogramVec
	gauges     []gauge
	Logger     *slog.Logger
}

// Default is the process-wide registry.
var Default = NewRegistry()

// NewRegistry returns an empty registry.
func NewRegistry() *Registry {
	return &Registry{counters: map[string]*CounterVec{}, histograms: map[string]*HistogramVec{}}
}

// CounterVec is a counter with labels.
type CounterVec struct {
	name, help string
	labels     []string
	mu         sync.Mutex
	values     map[string]float64
}

// Counter returns the counter named name, creating it on first use.
func (r *Registry) Counter(name, help string, labels ...string) *CounterVec {
	r.mu.Lock()
	defer r.mu.Unlock()
	if c, ok := r.counters[name]; ok {
		return c
	}
	c := &CounterVec{name: name, help: help, labels: labels, values: map[string]float64{}}
	if len(labels) == 0 {
		c.Add(0)
	}
	r.counters[name] = c
	return c
}

// Known declares values that the only label of c will take, and returns c. Like a counter without
// labels they are written from the start, at zero: Prometheus sees no rise when a counter appears
// together with its first event, so an alert that waits for a rise would miss that event.
func (c *CounterVec) Known(values ...string) *CounterVec {
	for _, v := range values {
		c.Add(0, v)
	}
	return c
}

// Add adds v for the label values (in the order the labels were declared).
func (c *CounterVec) Add(v float64, values ...string) {
	if len(values) != len(c.labels) {
		panic(fmt.Sprintf("metrics: %s takes %d label values", c.name, len(c.labels)))
	}
	c.mu.Lock()
	c.values[strings.Join(values, "\xff")] += v
	c.mu.Unlock()
}

// Inc adds one.
func (c *CounterVec) Inc(values ...string) { c.Add(1, values...) }

// HistogramVec counts observations in buckets, so that "99% of them took at most 120 ms" can be
// asked: a sum and a count only give the average.
type HistogramVec struct {
	name, help string
	bounds     []float64
	labels     []string
	mu         sync.Mutex
	series     map[string]*histogram
}

type histogram struct {
	counts []uint64 // per bound, and one for what is above the last
	sum    float64
}

// Histogram returns the histogram named name, creating it on first use. bounds, in ascending order,
// are the upper ends of its buckets: a promise that is watched needs one at its limit.
func (r *Registry) Histogram(name, help string, bounds []float64, labels ...string) *HistogramVec {
	r.mu.Lock()
	defer r.mu.Unlock()
	if h, ok := r.histograms[name]; ok {
		return h
	}
	h := &HistogramVec{name: name, help: help, bounds: bounds, labels: labels, series: map[string]*histogram{}}
	r.histograms[name] = h
	return h
}

// Observe adds one observation for the label values (in the order the labels were declared).
func (h *HistogramVec) Observe(v float64, values ...string) {
	if len(values) != len(h.labels) {
		panic(fmt.Sprintf("metrics: %s takes %d label values", h.name, len(h.labels)))
	}
	k := strings.Join(values, "\xff")
	i, _ := slices.BinarySearch(h.bounds, v)
	h.mu.Lock()
	defer h.mu.Unlock()
	s := h.series[k]
	if s == nil {
		s = &histogram{counts: make([]uint64, len(h.bounds)+1)}
		h.series[k] = s
	}
	s.counts[i]++
	s.sum += v
}

func (h *HistogramVec) write(w io.Writer) {
	fmt.Fprintf(w, "# HELP %s %s\n# TYPE %s histogram\n", h.name, h.help, h.name)
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, k := range slices.Sorted(maps.Keys(h.series)) {
		s, labels := h.series[k], named(h.labels, k)
		n := uint64(0)
		for i, c := range s.counts {
			le := "+Inf"
			if i < len(h.bounds) {
				le = number(h.bounds[i])
			}
			n += c
			labels["le"] = le
			fmt.Fprintf(w, "%s_bucket%s %d\n", h.name, render(labels), n)
		}
		delete(labels, "le")
		fmt.Fprintf(w, "%s_sum%s %s\n%s_count%s %d\n", h.name, render(labels), number(s.sum), h.name, render(labels), n)
	}
}

// named pairs a series' label values with their names.
func named(labels []string, key string) map[string]string {
	out := map[string]string{}
	if len(labels) > 0 {
		for i, v := range strings.Split(key, "\xff") {
			out[labels[i]] = v
		}
	}
	return out
}

func number(v float64) string { return strconv.FormatFloat(v, 'g', -1, 64) }

// Gauge registers a scrape-time gauge.
func (r *Registry) Gauge(name, help string, f GaugeFunc) {
	r.mu.Lock()
	r.gauges = append(r.gauges, gauge{name, help, f})
	r.mu.Unlock()
}

// Write renders every series.
func (r *Registry) Write(ctx context.Context, w io.Writer) {
	r.mu.Lock()
	counters, histograms, gauges := maps.Clone(r.counters), maps.Clone(r.histograms), slices.Clone(r.gauges)
	r.mu.Unlock()
	for _, n := range slices.Sorted(maps.Keys(counters)) {
		c := counters[n]
		fmt.Fprintf(w, "# HELP %s %s\n# TYPE %s counter\n", n, c.help, n)
		c.mu.Lock()
		for _, k := range slices.Sorted(maps.Keys(c.values)) {
			fmt.Fprintf(w, "%s%s %s\n", n, render(named(c.labels, k)), number(c.values[k]))
		}
		c.mu.Unlock()
	}
	for _, n := range slices.Sorted(maps.Keys(histograms)) {
		histograms[n].write(w)
	}
	for _, g := range gauges {
		samples, err := g.f(ctx)
		if err != nil {
			if r.Logger != nil {
				r.Logger.Warn("metrics gauge failed", "gauge", g.name, "err", err)
			}
			continue
		}
		fmt.Fprintf(w, "# HELP %s %s\n# TYPE %s gauge\n", g.name, g.help, g.name)
		for _, s := range samples {
			fmt.Fprintf(w, "%s%s %s\n", g.name, render(s.Labels), number(s.Value))
		}
	}
}

func render(labels map[string]string) string {
	if len(labels) == 0 {
		return ""
	}
	keys := slices.Sorted(maps.Keys(labels))
	parts := make([]string, len(keys))
	for i, k := range keys {
		v := strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\n", `\n`).Replace(labels[k])
		parts[i] = k + `="` + v + `"`
	}
	return "{" + strings.Join(parts, ",") + "}"
}

// Handler serves GET /metrics. Mount it on an internal listener, not the public API.
func (r *Registry) Handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		ctx, cancel := context.WithTimeout(req.Context(), 5*time.Second)
		defer cancel()
		w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
		r.Write(ctx, w)
	})
}
