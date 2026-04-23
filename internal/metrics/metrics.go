// Package metrics is a tiny, stdlib-only Prometheus-text-format registry.
//
// DESIGN.md §3 pins the dependency surface to stdlib + pgx + uuid. The
// observability contract in §11 calls for scrapable metrics: request count,
// latency histogram by endpoint, transfer success/failure rates, and
// reconciliation status. Prometheus' text format is line-oriented and
// trivial to emit; the full client_golang library would add a large
// transitive dependency set (procfs, protobuf, ...) that violates the
// minimal-dep posture. So: hand-rolled registry.
//
// Scope is intentionally narrow. The three instrument kinds this service
// actually needs — Counter, Histogram, Gauge — each support labels, are
// concurrency-safe via an RWMutex on the registry, and emit valid
// Prometheus exposition format (v0.0.4). No summaries, no native
// histograms, no exemplars. Enough surface to serve a scrape and not one
// line more.
package metrics

import (
	"fmt"
	"io"
	"math"
	"sort"
	"strconv"
	"strings"
	"sync"
)

// labelSep is the in-memory separator used to flatten a tuple of label
// values into a single map key. The NUL byte is unlikely to appear in real
// label values — HTTP method, route patterns, currency codes, outcome
// enums — and using a byte no caller can legitimately write side-steps any
// ambiguity that a visible separator (like ",") would introduce.
const labelSep = "\x00"

// metricKind tags each registered metric so WriteTo can emit the right
// "# TYPE" line and pick the right render path.
type metricKind int

const (
	kindCounter metricKind = iota + 1
	kindHistogram
	kindGauge
)

// Registry owns the set of metrics for a process. A single Registry is
// wired at main() and shared by everything that instruments. The mutex
// protects registration; each instrument owns its own inner lock for
// sample updates so scrapes don't serialize behind active writers.
type Registry struct {
	mu      sync.RWMutex
	order   []string // registration order — stable, reproducible output
	metrics map[string]*metric
}

// metric is the registry-side record for a named series. It holds the
// metadata (help, type, label schema) plus whichever concrete instrument
// backs it. Only one of counter/histogram/gauge is non-nil.
type metric struct {
	name      string
	help      string
	kind      metricKind
	labels    []string
	counter   *Counter
	histogram *Histogram
	gauge     *Gauge
}

// NewRegistry returns a fresh, empty Registry.
func NewRegistry() *Registry {
	return &Registry{metrics: map[string]*metric{}}
}

// ----------------------------------------------------------------------------
// Counter
// ----------------------------------------------------------------------------

// Counter is a monotonically non-decreasing float64 counter, labeled. Nil
// receivers are safe — Inc/Add on nil become no-ops so the "no registry
// wired" path in tests stays zero-impact.
type Counter struct {
	mu     sync.Mutex
	labels []string
	values map[string]float64
}

// Counter registers (or returns the existing) counter with the given name.
// Re-registration with the same name is a programmer bug and panics —
// catching it once at wire-up time is cheaper than discovering a silent
// type mismatch from a live scrape.
func (r *Registry) Counter(name, help string, labels []string) *Counter {
	r.mu.Lock()
	defer r.mu.Unlock()
	if existing, ok := r.metrics[name]; ok {
		if existing.kind != kindCounter {
			panic(fmt.Sprintf("metrics: %q already registered as a different kind", name))
		}
		return existing.counter
	}
	c := &Counter{
		labels: append([]string{}, labels...),
		values: map[string]float64{},
	}
	r.metrics[name] = &metric{
		name: name, help: help, kind: kindCounter, labels: c.labels, counter: c,
	}
	r.order = append(r.order, name)
	return c
}

// Inc adds 1 to the counter for the given label values. The number of
// labelValues must equal the number of labels declared at registration.
func (c *Counter) Inc(labelValues ...string) {
	c.Add(1, labelValues...)
}

// Add adds n (which must be non-negative — counters don't decrease). A
// nil receiver is a no-op, so callers that haven't wired a registry
// don't need to check.
func (c *Counter) Add(n float64, labelValues ...string) {
	if c == nil {
		return
	}
	if len(labelValues) != len(c.labels) {
		panic(fmt.Sprintf("metrics: counter expected %d label values, got %d", len(c.labels), len(labelValues)))
	}
	key := joinLabelValues(labelValues)
	c.mu.Lock()
	c.values[key] += n
	c.mu.Unlock()
}

// ----------------------------------------------------------------------------
// Histogram
// ----------------------------------------------------------------------------

// histSeries is the per-label-set state of a Histogram: cumulative bucket
// counts, running sum, and total observation count. Buckets are stored
// pre-sorted with an implicit +Inf bucket handled at emit time.
type histSeries struct {
	buckets []uint64
	sum     float64
	count   uint64
}

// Histogram is a Prometheus classic histogram: cumulative bucket counts
// plus sum and count. Buckets are fixed at registration; values above the
// largest explicit bucket fall into the implicit +Inf bucket that WriteTo
// always emits.
type Histogram struct {
	mu      sync.Mutex
	labels  []string
	buckets []float64 // sorted ascending, no +Inf (emitted implicitly)
	series  map[string]*histSeries
}

// Histogram registers (or returns the existing) histogram. Buckets are
// copied + sorted; an empty bucket slice panics — a histogram with only
// +Inf is useless and almost certainly a typo.
func (r *Registry) Histogram(name, help string, buckets []float64, labels []string) *Histogram {
	r.mu.Lock()
	defer r.mu.Unlock()
	if existing, ok := r.metrics[name]; ok {
		if existing.kind != kindHistogram {
			panic(fmt.Sprintf("metrics: %q already registered as a different kind", name))
		}
		return existing.histogram
	}
	if len(buckets) == 0 {
		panic(fmt.Sprintf("metrics: histogram %q needs at least one bucket", name))
	}
	sorted := append([]float64{}, buckets...)
	sort.Float64s(sorted)
	h := &Histogram{
		labels:  append([]string{}, labels...),
		buckets: sorted,
		series:  map[string]*histSeries{},
	}
	r.metrics[name] = &metric{
		name: name, help: help, kind: kindHistogram, labels: h.labels, histogram: h,
	}
	r.order = append(r.order, name)
	return h
}

// Observe records a single value for the given label tuple. Nil receiver
// is a no-op (same rationale as Counter.Add).
func (h *Histogram) Observe(v float64, labelValues ...string) {
	if h == nil {
		return
	}
	if len(labelValues) != len(h.labels) {
		panic(fmt.Sprintf("metrics: histogram expected %d label values, got %d", len(h.labels), len(labelValues)))
	}
	key := joinLabelValues(labelValues)
	h.mu.Lock()
	defer h.mu.Unlock()
	s := h.series[key]
	if s == nil {
		s = &histSeries{buckets: make([]uint64, len(h.buckets))}
		h.series[key] = s
	}
	// Cumulative buckets: increment every bucket whose upper bound is >= v.
	// Prometheus semantics: le="X" is the count of observations ≤ X.
	for i, ub := range h.buckets {
		if v <= ub {
			s.buckets[i]++
		}
	}
	s.sum += v
	s.count++
}

// ----------------------------------------------------------------------------
// Gauge
// ----------------------------------------------------------------------------

// Gauge is a single float64 per label tuple, overwritable at any time.
type Gauge struct {
	mu     sync.Mutex
	labels []string
	values map[string]float64
}

// Gauge registers (or returns the existing) gauge.
func (r *Registry) Gauge(name, help string, labels []string) *Gauge {
	r.mu.Lock()
	defer r.mu.Unlock()
	if existing, ok := r.metrics[name]; ok {
		if existing.kind != kindGauge {
			panic(fmt.Sprintf("metrics: %q already registered as a different kind", name))
		}
		return existing.gauge
	}
	g := &Gauge{
		labels: append([]string{}, labels...),
		values: map[string]float64{},
	}
	r.metrics[name] = &metric{
		name: name, help: help, kind: kindGauge, labels: g.labels, gauge: g,
	}
	r.order = append(r.order, name)
	return g
}

// Set overwrites the gauge value for the given label tuple.
func (g *Gauge) Set(v float64, labelValues ...string) {
	if g == nil {
		return
	}
	if len(labelValues) != len(g.labels) {
		panic(fmt.Sprintf("metrics: gauge expected %d label values, got %d", len(g.labels), len(labelValues)))
	}
	key := joinLabelValues(labelValues)
	g.mu.Lock()
	g.values[key] = v
	g.mu.Unlock()
}

// ----------------------------------------------------------------------------
// Rendering
// ----------------------------------------------------------------------------

// WriteTo emits the Prometheus text exposition format. One metric family
// per registered name, in registration order; within a family, samples are
// emitted in label-key sort order so scrape output is deterministic.
//
// Signature matches io.WriterTo so a *Registry can be passed anywhere an
// io.WriterTo is expected. The returned byte count is advisory — callers
// that only want success/failure may ignore it.
func (r *Registry) WriteTo(w io.Writer) (int64, error) {
	r.mu.RLock()
	names := append([]string{}, r.order...)
	r.mu.RUnlock()

	cw := &countingWriter{w: w}
	for _, name := range names {
		r.mu.RLock()
		m := r.metrics[name]
		r.mu.RUnlock()
		if m == nil {
			continue
		}
		if err := writeMetric(cw, m); err != nil {
			return cw.n, err
		}
	}
	return cw.n, nil
}

// countingWriter wraps an io.Writer and tallies bytes successfully
// written so WriteTo can return a meaningful count.
type countingWriter struct {
	w io.Writer
	n int64
}

func (c *countingWriter) Write(p []byte) (int, error) {
	n, err := c.w.Write(p)
	c.n += int64(n)
	return n, err
}

// writeMetric emits the HELP + TYPE header and the samples for a single
// metric family. The switch on kind selects the right sample-emission
// path; the header is common.
func writeMetric(w io.Writer, m *metric) error {
	if _, err := fmt.Fprintf(w, "# HELP %s %s\n", m.name, escapeHelp(m.help)); err != nil {
		return err
	}
	kindStr := ""
	switch m.kind {
	case kindCounter:
		kindStr = "counter"
	case kindHistogram:
		kindStr = "histogram"
	case kindGauge:
		kindStr = "gauge"
	}
	if _, err := fmt.Fprintf(w, "# TYPE %s %s\n", m.name, kindStr); err != nil {
		return err
	}
	switch m.kind {
	case kindCounter:
		return writeCounter(w, m)
	case kindGauge:
		return writeGauge(w, m)
	case kindHistogram:
		return writeHistogram(w, m)
	}
	return nil
}

func writeCounter(w io.Writer, m *metric) error {
	c := m.counter
	c.mu.Lock()
	keys := sortedKeys(c.values)
	for _, k := range keys {
		v := c.values[k]
		line := m.name + renderLabels(m.labels, splitLabelKey(k, len(m.labels)), nil) + " " + formatFloat(v) + "\n"
		if _, err := io.WriteString(w, line); err != nil {
			c.mu.Unlock()
			return err
		}
	}
	c.mu.Unlock()
	return nil
}

func writeGauge(w io.Writer, m *metric) error {
	g := m.gauge
	g.mu.Lock()
	keys := sortedKeys(g.values)
	for _, k := range keys {
		v := g.values[k]
		line := m.name + renderLabels(m.labels, splitLabelKey(k, len(m.labels)), nil) + " " + formatFloat(v) + "\n"
		if _, err := io.WriteString(w, line); err != nil {
			g.mu.Unlock()
			return err
		}
	}
	g.mu.Unlock()
	return nil
}

func writeHistogram(w io.Writer, m *metric) error {
	h := m.histogram
	h.mu.Lock()
	defer h.mu.Unlock()
	keys := make([]string, 0, len(h.series))
	for k := range h.series {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		s := h.series[k]
		lvs := splitLabelKey(k, len(h.labels))
		for i, ub := range h.buckets {
			extra := [2]string{"le", formatFloat(ub)}
			line := m.name + "_bucket" + renderLabels(h.labels, lvs, extra[:]) + " " + strconv.FormatUint(s.buckets[i], 10) + "\n"
			if _, err := io.WriteString(w, line); err != nil {
				return err
			}
		}
		// +Inf bucket — total count, always emitted per Prometheus spec.
		extraInf := [2]string{"le", "+Inf"}
		if _, err := io.WriteString(w, m.name+"_bucket"+renderLabels(h.labels, lvs, extraInf[:])+" "+strconv.FormatUint(s.count, 10)+"\n"); err != nil {
			return err
		}
		if _, err := io.WriteString(w, m.name+"_sum"+renderLabels(h.labels, lvs, nil)+" "+formatFloat(s.sum)+"\n"); err != nil {
			return err
		}
		if _, err := io.WriteString(w, m.name+"_count"+renderLabels(h.labels, lvs, nil)+" "+strconv.FormatUint(s.count, 10)+"\n"); err != nil {
			return err
		}
	}
	return nil
}

// ----------------------------------------------------------------------------
// Label handling
// ----------------------------------------------------------------------------

// joinLabelValues flattens label values into a single map key using NUL
// as the separator. NUL is not legal in well-formed HTTP method strings,
// route patterns, or currency codes — it can't collide with real data.
func joinLabelValues(vs []string) string {
	if len(vs) == 0 {
		return ""
	}
	return strings.Join(vs, labelSep)
}

// splitLabelKey reverses joinLabelValues. want is the expected count —
// defensive guard: if someone stores a key with a stale schema (shouldn't
// be possible, but costs one comparison), we pad with empty strings rather
// than panic at render time.
func splitLabelKey(k string, want int) []string {
	if want == 0 {
		return nil
	}
	if k == "" {
		out := make([]string, want)
		return out
	}
	parts := strings.Split(k, labelSep)
	if len(parts) == want {
		return parts
	}
	out := make([]string, want)
	copy(out, parts)
	return out
}

// renderLabels emits `{name="value",...}` from a schema (names) + values,
// optionally with one extra (name,value) appended (used for histogram
// le="..." which isn't part of the metric's label schema).
// Empty schema and no extra → empty string (no braces).
func renderLabels(names, values []string, extra []string) string {
	if len(names) == 0 && len(extra) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteByte('{')
	first := true
	for i, n := range names {
		if !first {
			b.WriteByte(',')
		}
		first = false
		b.WriteString(n)
		b.WriteString(`="`)
		v := ""
		if i < len(values) {
			v = values[i]
		}
		b.WriteString(escapeLabelValue(v))
		b.WriteByte('"')
	}
	if len(extra) == 2 {
		if !first {
			b.WriteByte(',')
		}
		b.WriteString(extra[0])
		b.WriteString(`="`)
		b.WriteString(escapeLabelValue(extra[1]))
		b.WriteByte('"')
	}
	b.WriteByte('}')
	return b.String()
}

// escapeLabelValue escapes per the Prometheus exposition format spec:
// backslash, double-quote, and newline get a preceding backslash. No
// other escapes are required; label values are otherwise UTF-8 verbatim.
func escapeLabelValue(v string) string {
	if !strings.ContainsAny(v, `\"`+"\n") {
		return v
	}
	var b strings.Builder
	b.Grow(len(v) + 2)
	for _, r := range v {
		switch r {
		case '\\':
			b.WriteString(`\\`)
		case '"':
			b.WriteString(`\"`)
		case '\n':
			b.WriteString(`\n`)
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}

// escapeHelp escapes per the Prometheus spec for HELP lines: only
// backslash and newline need escaping. Quotes are allowed verbatim.
func escapeHelp(v string) string {
	if !strings.ContainsAny(v, "\\\n") {
		return v
	}
	var b strings.Builder
	b.Grow(len(v) + 2)
	for _, r := range v {
		switch r {
		case '\\':
			b.WriteString(`\\`)
		case '\n':
			b.WriteString(`\n`)
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}

// formatFloat produces the Prometheus-acceptable rendering of a float.
// +Inf / -Inf / NaN get literal token forms; everything else uses the
// shortest-round-trip 'g' encoding.
func formatFloat(v float64) string {
	switch {
	case math.IsInf(v, 1):
		return "+Inf"
	case math.IsInf(v, -1):
		return "-Inf"
	case math.IsNaN(v):
		return "NaN"
	}
	return strconv.FormatFloat(v, 'g', -1, 64)
}

// sortedKeys returns the sorted keys of a map[string]float64. Small
// helper used by counter/gauge rendering to make output deterministic.
func sortedKeys(m map[string]float64) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
