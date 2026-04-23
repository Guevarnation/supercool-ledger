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
)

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
// PII — only routing metadata + outcome. Caller owner ID is included when
// auth has already resolved a principal.
func loggingMiddleware(logger *slog.Logger) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			start := time.Now()
			rec := &statusRecorder{ResponseWriter: w}
			next.ServeHTTP(rec, r)
			dur := time.Since(start)

			attrs := []any{
				slog.String("request_id", requestIDFrom(r.Context())),
				slog.String("method", r.Method),
				slog.String("path", r.URL.Path),
				slog.Int("status", rec.status),
				slog.Int64("duration_ms", dur.Milliseconds()),
			}
			if c, ok := callerFrom(r.Context()); ok {
				attrs = append(attrs, slog.String("caller_owner_id", c.OwnerID.String()))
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
