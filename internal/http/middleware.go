package http

import (
	"context"
	"log/slog"
	"net/http"
	"runtime/debug"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/guevarnation/supercool-ledger/internal/ledger"
	"github.com/guevarnation/supercool-ledger/internal/metrics"
)

// Context keys. Unexported to prevent external packages from writing them.
type ctxKey int

const (
	ctxKeyRequestID ctxKey = iota
	ctxKeyCaller
	ctxKeyMeta
)

// requestMeta is a request-scoped mutable container handlers use to tell the
// logging middleware about the outcome of a mutating call. The middleware
// attaches a fresh instance for every request; handlers mutate it in place,
// and the deferred log call reads the final values. Pointer storage is
// load-bearing: context.Context itself is immutable, so handlers cannot
// thread replacement values back up to the middleware — a mutable cell
// reached via a context pointer is the standard Go pattern for this.
//
// Non-mutating endpoints (GETs, probes) leave the fields empty; the logger
// then simply omits the transfer_id / outcome attrs. DESIGN.md §11.
type requestMeta struct {
	// CallerID is set by authMiddleware once a principal is resolved. Kept
	// in the meta cell (rather than read back from r.Context()) because
	// context writes downstream of the logger are invisible to its outer
	// defer — a shared mutable cell is the only reliable way back up.
	CallerID   string
	TransferID string
	Outcome    string
}

// requestIDFrom returns the request ID attached by the requestID middleware,
// or the empty string if none is present.
func requestIDFrom(ctx context.Context) string {
	if v, ok := ctx.Value(ctxKeyRequestID).(string); ok {
		return v
	}
	return ""
}

// callerFrom returns the CallerContext attached by the auth middleware.
// The second return value is false when no caller is bound (e.g. the
// /healthz path).
func callerFrom(ctx context.Context) (ledger.CallerContext, bool) {
	if v, ok := ctx.Value(ctxKeyCaller).(ledger.CallerContext); ok {
		return v, true
	}
	return ledger.CallerContext{}, false
}

// metaFromContext retrieves the mutable request-scoped meta attached by the
// logging middleware. Returns nil when no meta is bound (e.g. a test that
// bypasses the middleware); callers must nil-check before mutating.
func metaFromContext(ctx context.Context) *requestMeta {
	if v, ok := ctx.Value(ctxKeyMeta).(*requestMeta); ok {
		return v
	}
	return nil
}

// setRequestOutcome is a small handler-side helper that populates the
// request-scoped meta for the logging middleware. A nil meta (e.g. under a
// test harness that does not wire the middleware) is a no-op — handlers
// stay correct even when the logging middleware is absent.
func setRequestOutcome(ctx context.Context, transferID, outcome string) {
	meta := metaFromContext(ctx)
	if meta == nil {
		return
	}
	meta.TransferID = transferID
	meta.Outcome = outcome
}

// statusRecorder wraps http.ResponseWriter so middleware can observe the
// status code written by downstream handlers. Defaults to 200 if the
// handler never calls WriteHeader explicitly (matching net/http semantics).
type statusRecorder struct {
	http.ResponseWriter
	status      int
	wroteHeader bool
}

func (r *statusRecorder) WriteHeader(code int) {
	if r.wroteHeader {
		return
	}
	r.wroteHeader = true
	r.status = code
	r.ResponseWriter.WriteHeader(code)
}

func (r *statusRecorder) Write(b []byte) (int, error) {
	if !r.wroteHeader {
		r.status = http.StatusOK
		r.wroteHeader = true
	}
	return r.ResponseWriter.Write(b)
}

// recoveryMiddleware catches panics anywhere below it. Must be outermost so
// it sees panics from every other middleware too.
func recoveryMiddleware(logger *slog.Logger) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			defer func() {
				if rec := recover(); rec != nil {
					if logger != nil {
						logger.Error("panic recovered",
							slog.String("request_id", requestIDFrom(r.Context())),
							slog.String("path", r.URL.Path),
							slog.Any("panic", rec),
							slog.String("stack", string(debug.Stack())),
						)
					}
					// Best-effort: if a handler already wrote a status, we
					// can't change it. Otherwise send a generic 500.
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusInternalServerError)
					_, _ = w.Write([]byte(`{"error":{"code":"internal","message":"internal server error"}}`))
				}
			}()
			next.ServeHTTP(w, r)
		})
	}
}

// requestIDMiddleware attaches a request ID to the context and echoes it in
// the response header. An incoming X-Request-ID is respected only when it
// parses as a UUID — otherwise a fresh one is minted (DESIGN.md §11).
func requestIDMiddleware() func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			incoming := r.Header.Get("X-Request-ID")
			var rid string
			if incoming != "" {
				if _, err := uuid.Parse(incoming); err == nil {
					rid = incoming
				}
			}
			if rid == "" {
				rid = ledger.NewID()
			}
			w.Header().Set("X-Request-ID", rid)
			ctx := context.WithValue(r.Context(), ctxKeyRequestID, rid)
			next.ServeHTTP(w, r.WithContext(ctx))
		})
	}
}

// loggingMiddleware emits one slog record per request. No body contents or
// PII — only routing metadata + outcome. Caller ID is included when auth
// has already resolved a principal; transfer_id and outcome are included
// when a mutating handler populated the request-scoped meta. The middleware
// attaches a fresh *requestMeta to every request, so handlers can always
// set outcome/transfer_id without a nil check. DESIGN.md §11.
func loggingMiddleware(logger *slog.Logger) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			start := time.Now()
			rec := &statusRecorder{ResponseWriter: w}
			meta := &requestMeta{}
			ctx := context.WithValue(r.Context(), ctxKeyMeta, meta)
			next.ServeHTTP(rec, r.WithContext(ctx))
			dur := time.Since(start)

			attrs := []any{
				slog.String("request_id", requestIDFrom(r.Context())),
				slog.String("method", r.Method),
				slog.String("path", r.URL.Path),
				slog.Int("status", rec.status),
				slog.Int64("duration_ms", dur.Milliseconds()),
			}
			if meta.CallerID != "" {
				// caller_id matches DESIGN.md §11 verbatim. The value is
				// the caller's owner UUID — in the stubbed-auth world each
				// caller owns exactly one identity, so owner_id IS caller_id.
				attrs = append(attrs, slog.String("caller_id", meta.CallerID))
			}
			if meta.TransferID != "" {
				attrs = append(attrs, slog.String("transfer_id", meta.TransferID))
			}
			if meta.Outcome != "" {
				attrs = append(attrs, slog.String("outcome", meta.Outcome))
			}
			if logger != nil {
				logger.Info("http.request", attrs...)
			}
		})
	}
}

// authMiddleware resolves a bearer token to a CallerContext via the
// injected map. Missing/invalid → 401. The healthz/readyz paths are
// exempt; the server wires them outside this middleware.
func authMiddleware(tokens AuthTokens, logger *slog.Logger) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			token, ok := bearerToken(r.Header.Get("Authorization"))
			if !ok {
				writeError(w, logger, newAPIError(http.StatusUnauthorized, "unauthenticated", "missing or malformed Authorization header"))
				return
			}
			caller, ok := tokens[token]
			if !ok {
				writeError(w, logger, newAPIError(http.StatusUnauthorized, "unauthenticated", "token not recognized"))
				return
			}
			// Defense in depth against accidentally-seeded system-owner tokens.
			if caller.OwnerID == uuid.Nil {
				writeError(w, logger, newAPIError(http.StatusUnauthorized, "unauthenticated", "nil owner_id"))
				return
			}
			// Record the caller on the request-scoped meta so the logging
			// middleware (which sits OUTSIDE this one and thus cannot see
			// context values we add here) still emits caller_id.
			if meta := metaFromContext(r.Context()); meta != nil {
				meta.CallerID = caller.OwnerID.String()
			}
			ctx := context.WithValue(r.Context(), ctxKeyCaller, caller)
			next.ServeHTTP(w, r.WithContext(ctx))
		})
	}
}

// httpMetrics bundles the two HTTP-level metric instruments exposed in
// DESIGN.md §11: a request counter and a latency histogram. It is built
// once per *Registry and wired per-route (see instrumentRoute) so the
// path label is the route PATTERN, not the raw URL — the latter would
// make the label unbounded and poison the metric cardinality.
type httpMetrics struct {
	requests *metrics.Counter
	duration *metrics.Histogram
}

// newHTTPMetrics registers (or fetches) the HTTP instruments on the given
// registry. Returns nil when registry is nil — callers treat that as
// "instrumentation disabled" and apply the identity wrapping.
func newHTTPMetrics(reg *metrics.Registry) *httpMetrics {
	if reg == nil {
		return nil
	}
	// Buckets per the design spec — standard latency-in-seconds ladder.
	buckets := []float64{0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10}
	return &httpMetrics{
		requests: reg.Counter(
			"http_requests_total",
			"Total HTTP requests processed, labeled by method, route pattern, and response status.",
			[]string{"method", "path", "status"},
		),
		duration: reg.Histogram(
			"http_request_duration_seconds",
			"HTTP request latency in seconds, labeled by method and route pattern.",
			buckets,
			[]string{"method", "path"},
		),
	}
}

// instrumentRoute wraps a handler so that every completion — success,
// error, or panic recovered upstream — records a count + latency sample
// against the given route pattern. The pattern is captured at wire-up
// time because Go 1.22's ServeMux only exposes it to the matched handler,
// and passing it in explicitly is clearer than relying on r.Pattern.
//
// Returns the handler unchanged when m is nil, so the "no metrics
// registry" path pays zero cost.
func instrumentRoute(m *httpMetrics, pattern string, h http.Handler) http.Handler {
	if m == nil {
		return h
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		rec := &statusRecorder{ResponseWriter: w}
		defer func() {
			status := rec.status
			if status == 0 {
				status = http.StatusOK
			}
			// Record even if the handler below panicked — the recovery
			// middleware (wrapped around us) will turn the panic into a
			// 500, but we want the sample either way. Panics rethrow
			// here because this middleware sits below recovery.
			m.requests.Inc(r.Method, pattern, strconv.Itoa(status))
			m.duration.Observe(time.Since(start).Seconds(), r.Method, pattern)
		}()
		h.ServeHTTP(rec, r)
	})
}

// bearerToken extracts the token from an "Authorization: Bearer <token>"
// header, case-insensitive on the scheme. Returns false on any format
// deviation — the auth middleware treats that as 401.
func bearerToken(header string) (string, bool) {
	if header == "" {
		return "", false
	}
	const prefix = "Bearer "
	if len(header) <= len(prefix) {
		return "", false
	}
	if !strings.EqualFold(header[:len(prefix)], prefix) {
		return "", false
	}
	token := strings.TrimSpace(header[len(prefix):])
	if token == "" {
		return "", false
	}
	return token, true
}
