package metrics

import (
	"bytes"
	"math"
	"strings"
	"sync"
	"testing"
)

// TestCounter_InstantiateIncAndWrite — assert exact Prometheus rendering
// for a labeled counter with one active series. The format is load-bearing
// (a stray whitespace would break every scraper) so we byte-compare.
func TestCounter_InstantiateIncAndWrite(t *testing.T) {
	t.Parallel()
	reg := NewRegistry()
	c := reg.Counter("http_requests_total", "Total HTTP requests.", []string{"method", "status"})
	c.Inc("GET", "200")
	c.Inc("GET", "200")
	c.Inc("POST", "201")

	var buf bytes.Buffer
	if _, err := reg.WriteTo(&buf); err != nil {
		t.Fatalf("WriteTo: %v", err)
	}

	want := "# HELP http_requests_total Total HTTP requests.\n" +
		"# TYPE http_requests_total counter\n" +
		`http_requests_total{method="GET",status="200"} 2` + "\n" +
		`http_requests_total{method="POST",status="201"} 1` + "\n"

	if buf.String() != want {
		t.Fatalf("output mismatch:\n--got--\n%s\n--want--\n%s", buf.String(), want)
	}
}

// TestHistogram_ObserveProducesCumulativeBuckets — verifies the bucket
// semantics (cumulative, including +Inf) and that _sum/_count round-trip.
func TestHistogram_ObserveProducesCumulativeBuckets(t *testing.T) {
	t.Parallel()
	reg := NewRegistry()
	h := reg.Histogram("op_duration_seconds", "Operation duration.", []float64{0.1, 0.5, 1}, []string{"op"})
	// Observations: 0.05, 0.3, 0.7, 2.0
	// Buckets (cumulative counts):
	//   le=0.1 -> 1 (0.05)
	//   le=0.5 -> 2 (0.05, 0.3)
	//   le=1   -> 3 (0.05, 0.3, 0.7)
	//   le=+Inf -> 4 (all)
	h.Observe(0.05, "x")
	h.Observe(0.3, "x")
	h.Observe(0.7, "x")
	h.Observe(2.0, "x")

	var buf bytes.Buffer
	if _, err := reg.WriteTo(&buf); err != nil {
		t.Fatalf("WriteTo: %v", err)
	}
	out := buf.String()

	mustContain := []string{
		`op_duration_seconds_bucket{op="x",le="0.1"} 1`,
		`op_duration_seconds_bucket{op="x",le="0.5"} 2`,
		`op_duration_seconds_bucket{op="x",le="1"} 3`,
		`op_duration_seconds_bucket{op="x",le="+Inf"} 4`,
		`op_duration_seconds_sum{op="x"} 3.05`,
		`op_duration_seconds_count{op="x"} 4`,
		"# TYPE op_duration_seconds histogram",
	}
	for _, s := range mustContain {
		if !strings.Contains(out, s) {
			t.Fatalf("output missing %q:\n%s", s, out)
		}
	}
}

// TestGauge_SetOverwrites — gauges are last-write-wins; an Inc-then-Set
// sequence should produce only the final value.
func TestGauge_SetOverwrites(t *testing.T) {
	t.Parallel()
	reg := NewRegistry()
	g := reg.Gauge("reconciliation_last_status", "1 if last reconcile healthy.", nil)
	g.Set(1)
	g.Set(0)
	g.Set(1)

	var buf bytes.Buffer
	if _, err := reg.WriteTo(&buf); err != nil {
		t.Fatalf("WriteTo: %v", err)
	}
	want := "# HELP reconciliation_last_status 1 if last reconcile healthy.\n" +
		"# TYPE reconciliation_last_status gauge\n" +
		"reconciliation_last_status 1\n"
	if buf.String() != want {
		t.Fatalf("output mismatch:\n--got--\n%s\n--want--\n%s", buf.String(), want)
	}
}

// TestLabelCardinality_SameNameDistinctSamples — different label-value
// tuples on the same metric name produce independent samples.
func TestLabelCardinality_SameNameDistinctSamples(t *testing.T) {
	t.Parallel()
	reg := NewRegistry()
	c := reg.Counter("outcomes_total", "Outcomes.", []string{"outcome"})
	c.Inc("success")
	c.Inc("success")
	c.Inc("failure")

	var buf bytes.Buffer
	if _, err := reg.WriteTo(&buf); err != nil {
		t.Fatalf("WriteTo: %v", err)
	}
	out := buf.String()
	if !strings.Contains(out, `outcomes_total{outcome="success"} 2`) {
		t.Fatalf("missing success sample:\n%s", out)
	}
	if !strings.Contains(out, `outcomes_total{outcome="failure"} 1`) {
		t.Fatalf("missing failure sample:\n%s", out)
	}
}

// TestCounter_ConcurrentInc_RaceFree — 100 goroutines × 100 Inc calls.
// Final value must be exactly 10_000; -race must be clean.
func TestCounter_ConcurrentInc_RaceFree(t *testing.T) {
	t.Parallel()
	reg := NewRegistry()
	c := reg.Counter("hits_total", "Hits.", nil)

	const workers = 100
	const perWorker = 100
	var wg sync.WaitGroup
	wg.Add(workers)
	for i := 0; i < workers; i++ {
		go func() {
			defer wg.Done()
			for j := 0; j < perWorker; j++ {
				c.Inc()
			}
		}()
	}
	wg.Wait()

	var buf bytes.Buffer
	if _, err := reg.WriteTo(&buf); err != nil {
		t.Fatalf("WriteTo: %v", err)
	}
	// No labels, so the sample line is bare.
	if !strings.Contains(buf.String(), "hits_total 10000\n") {
		t.Fatalf("expected hits_total 10000, got:\n%s", buf.String())
	}
}

// TestEscape_MalformedLabelValues — backslash, quote, newline must be
// escaped to backslash-prefixed forms per Prometheus spec.
func TestEscape_MalformedLabelValues(t *testing.T) {
	t.Parallel()
	reg := NewRegistry()
	c := reg.Counter("m", "h", []string{"path"})
	c.Inc(`weird"\value` + "\n" + `end`)

	var buf bytes.Buffer
	if _, err := reg.WriteTo(&buf); err != nil {
		t.Fatalf("WriteTo: %v", err)
	}
	// Expect: \" for quote, \\ for backslash, \n for newline — all inside a
	// label value. Easiest assertion: a raw-string literal with the
	// escape sequences written out.
	want := `m{path="weird\"\\value\nend"} 1`
	if !strings.Contains(buf.String(), want) {
		t.Fatalf("escape mismatch, got:\n%s\n\nwanted substring: %s", buf.String(), want)
	}
}

// TestWriteTo_NilRegistryIsNoop — callers that wire no registry still get
// a nil-safe Inc/Observe/Set. Verified by calling methods on a declared
// but nil pointer: must not panic.
func TestNilInstruments_AreNoop(t *testing.T) {
	t.Parallel()
	var c *Counter
	var h *Histogram
	var g *Gauge
	// Any of these panicking would be a regression — service code relies
	// on the nil-safety to avoid `if reg != nil` checks everywhere.
	c.Inc("a", "b")
	c.Add(3, "a", "b")
	h.Observe(1.0, "x")
	g.Set(1.0)
}

// TestFormatFloat_SpecialValues — +Inf, -Inf, NaN map to their token forms.
func TestFormatFloat_SpecialValues(t *testing.T) {
	t.Parallel()
	if got := formatFloat(math.Inf(1)); got != "+Inf" {
		t.Fatalf("+Inf = %q", got)
	}
	if got := formatFloat(math.Inf(-1)); got != "-Inf" {
		t.Fatalf("-Inf = %q", got)
	}
	if got := formatFloat(math.NaN()); got != "NaN" {
		t.Fatalf("NaN = %q", got)
	}
	if got := formatFloat(1.5); got != "1.5" {
		t.Fatalf("1.5 = %q", got)
	}
}
