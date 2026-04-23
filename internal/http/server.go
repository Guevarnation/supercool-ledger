// Package http is the thin HTTP transport layer for the ledger service.
// Handlers parse requests, call into the ledger Service, and shape
// responses. No business logic lives here.
package http

import (
	"context"
	"log/slog"
	"net/http"

	"github.com/guevarnation/supercool-ledger/internal/ledger"
	"github.com/guevarnation/supercool-ledger/internal/metrics"
)

// maxBodyBytes caps incoming request bodies. 64 KiB is ~5 orders of
// magnitude larger than a realistic transfer request and small enough to
// turn "send 10 GB" into an early 413 instead of an OOM.
const maxBodyBytes = 64 << 10

// AuthTokens is the dev-mode auth registry. In production the auth layer
// would validate a JWT against a JWKS endpoint; here we keep it a simple
// token→CallerContext map so the HTTP plumbing is exercisable without a
// real identity provider. DESIGN.md §8.
type AuthTokens map[string]ledger.CallerContext

// PingFunc is the readiness probe. It should return nil when the backing
// store is reachable. Memory-store deployments pass nil — /readyz then
// always returns 200.
type PingFunc func(context.Context) error

// Server binds a ledger.Service to an http.Handler. It owns the router and
// middleware chain but has no state otherwise; the Service owns state.
type Server struct {
	svc      *ledger.Service
	tokens   AuthTokens
	logger   *slog.Logger
	ping     PingFunc
	registry *metrics.Registry
	handler  http.Handler
}

// Config is the wiring input to NewServer. Logger is optional; a discard
// logger is used when nil.
type Config struct {
	Service *ledger.Service
	Tokens  AuthTokens
	Logger  *slog.Logger
	// Ping is optional. When nil, /readyz responds 200 unconditionally.
	Ping PingFunc
	// Registry enables /metrics. When nil, the endpoint is not mounted
	// and the HTTP middleware records nothing — instrumentation degrades
	// to a no-op rather than faulting. DESIGN.md §11.
	Registry *metrics.Registry
}

// NewServer wires routes and middleware. The returned *Server is a
// ready-to-serve http.Handler (via its ServeHTTP method).
func NewServer(cfg Config) *Server {
	logger := cfg.Logger
	if logger == nil {
		logger = slog.New(slog.NewTextHandler(discardWriter{}, nil))
	}
	s := &Server{
		svc:      cfg.Service,
		tokens:   cfg.Tokens,
		logger:   logger,
		ping:     cfg.Ping,
		registry: cfg.Registry,
	}
	s.handler = s.buildHandler()
	return s
}

// ServeHTTP makes Server usable as an http.Handler.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.handler.ServeHTTP(w, r)
}

// buildHandler assembles the mux + middleware chain.
//
// Chain order (outermost first):
//
//  1. recovery  — catches panics from everything below.
//  2. requestID — so the ID is attached before logging reads it.
//  3. logging   — structured record per request.
//  4. auth      — applied per-route (skipped on /healthz, /readyz, /metrics).
//  5. metrics   — per-route, so the path label is the route pattern and
//                 not the raw URL. Skipped for probes + /metrics itself:
//                 scrape traffic is noise in its own metrics.
func (s *Server) buildHandler() http.Handler {
	hm := newHTTPMetrics(s.registry)

	// Unauthenticated probes — wired with no auth middleware and no
	// metrics instrumentation (DESIGN.md §11: scrapers are noise).
	probeMux := http.NewServeMux()
	probeMux.HandleFunc("GET /healthz", s.handleHealthz)
	probeMux.HandleFunc("GET /readyz", s.handleReadyz)

	// Authenticated routes, each individually wrapped with the metrics
	// middleware so the `path` label carries the route pattern instead
	// of the (unbounded-cardinality) raw URL. Declared as (pattern,
	// handler) pairs so both the mux registration and the instrument
	// wrap see the same string.
	authed := http.NewServeMux()
	routes := []struct {
		pattern string
		handler http.HandlerFunc
	}{
		{"POST /accounts", s.handleCreateAccount},
		{"GET /accounts/{id}", s.handleGetAccount},
		{"GET /accounts/{id}/transactions", s.handleListTransactions},
		{"POST /transfers", s.handleTransfer},
		{"POST /deposits", s.handleDeposit},
		{"POST /withdrawals", s.handleWithdraw},
		{"GET /reconcile", s.handleReconcile},
	}
	for _, r := range routes {
		// Extract the bare path portion ("POST /accounts" → "/accounts")
		// for the metric label; the mux still registers the method-qualified
		// pattern so routing is unaffected.
		authed.Handle(r.pattern, instrumentRoute(hm, labelPath(r.pattern), r.handler))
	}

	authChain := authMiddleware(s.tokens, s.logger)(authed)

	// Top-level mux dispatches on path prefix to the right inner handler.
	root := http.NewServeMux()
	root.Handle("GET /healthz", probeMux)
	root.Handle("GET /readyz", probeMux)
	if s.registry != nil {
		// /metrics is mounted only when a registry is wired. Unauthenticated
		// by design: scrapers don't carry bearer tokens, and the endpoint
		// is expected to be firewalled at the network layer (VPC-internal
		// in the DESIGN.md §9 deployment). Not instrumented — scrape
		// traffic would otherwise dominate its own histogram.
		root.HandleFunc("GET /metrics", s.handleMetrics)
	}
	root.Handle("/", authChain)

	// Outer chain: recovery → requestID → logging → inner.
	var h http.Handler = root
	h = loggingMiddleware(s.logger)(h)
	h = requestIDMiddleware()(h)
	h = recoveryMiddleware(s.logger)(h)
	return h
}

// labelPath strips the leading method token from a ServeMux pattern so
// the `path` metric label is `/accounts/{id}` instead of
// `GET /accounts/{id}`. The method is already a separate label.
func labelPath(pattern string) string {
	if i := indexByte(pattern, ' '); i >= 0 {
		return pattern[i+1:]
	}
	return pattern
}

// indexByte is a thin shim so we don't pull strings into this file just
// to call strings.IndexByte once; keeps the file's import surface small.
func indexByte(s string, c byte) int {
	for i := 0; i < len(s); i++ {
		if s[i] == c {
			return i
		}
	}
	return -1
}

// handleMetrics serves the Prometheus text-format scrape. Content-Type
// is the canonical "text/plain; version=0.0.4; charset=utf-8" — any
// other value trips scrapers that auto-negotiate format.
func (s *Server) handleMetrics(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = s.registry.WriteTo(w)
}

// discardWriter is an io.Writer that discards. Used as a default slog sink
// when the caller provides no logger.
type discardWriter struct{}

func (discardWriter) Write(p []byte) (int, error) { return len(p), nil }
