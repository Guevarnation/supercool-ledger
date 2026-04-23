package http

import (
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"

	"github.com/guevarnation/supercool-ledger/internal/idempotency"
	"github.com/guevarnation/supercool-ledger/internal/ledger"
	"github.com/guevarnation/supercool-ledger/internal/money"
)

// errorEnvelope is the wire shape for all non-2xx responses, per DESIGN.md §7.
type errorEnvelope struct {
	Error errorBody `json:"error"`
}

type errorBody struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

// apiError is an internal carrier that pairs a status, a stable error code,
// and a human-readable message. Handlers return errors and writeError maps
// them via classifyError.
type apiError struct {
	status  int
	code    string
	message string
	// inner is retained for log telemetry when classify decides the client
	// should see a generic message (e.g. 5xx).
	inner error
}

func (e *apiError) Error() string {
	if e.inner != nil {
		return e.inner.Error()
	}
	return e.message
}

func (e *apiError) Unwrap() error { return e.inner }

// newAPIError constructs an apiError with explicit status, code, message.
func newAPIError(status int, code, message string) *apiError {
	return &apiError{status: status, code: code, message: message}
}

// classifyError maps an arbitrary error to an apiError suitable for
// serialization. The first matching sentinel wins. Unmapped errors become
// a generic 500 so internal details never leak to clients.
func classifyError(err error) *apiError {
	if err == nil {
		return nil
	}
	var existing *apiError
	if errors.As(err, &existing) {
		return existing
	}

	switch {
	// 401 — unauthenticated. Nil-UUID owner is treated as a caller the
	// auth layer should have rejected; surfacing it as 401 keeps the
	// invariant visible without leaking internals.
	case errors.Is(err, ledger.ErrNilUUIDOwner):
		return &apiError{status: http.StatusUnauthorized, code: "unauthenticated", message: err.Error()}

	// 403 — caller authenticated but not permitted.
	case errors.Is(err, ledger.ErrForbidden):
		return &apiError{status: http.StatusForbidden, code: "forbidden", message: err.Error()}

	// 404.
	case errors.Is(err, ledger.ErrAccountNotFound):
		return &apiError{status: http.StatusNotFound, code: "account_not_found", message: err.Error()}

	// 409.
	case errors.Is(err, ledger.ErrIdempotencyConflict):
		return &apiError{status: http.StatusConflict, code: "idempotency_conflict", message: err.Error()}

	// 422 — domain-rule violations that are well-formed but semantically invalid.
	case errors.Is(err, ledger.ErrInsufficientFunds):
		return &apiError{status: http.StatusUnprocessableEntity, code: "insufficient_funds", message: err.Error()}
	case errors.Is(err, ledger.ErrAccountCurrencyMismatch):
		return &apiError{status: http.StatusUnprocessableEntity, code: "currency_mismatch", message: err.Error()}

	// 503 — system account not seeded for this currency.
	case errors.Is(err, ledger.ErrSystemAccountNotFound):
		return &apiError{status: http.StatusServiceUnavailable, code: "system_account_unavailable", message: err.Error()}

	// 400 — bad input.
	case errors.Is(err, ledger.ErrSelfTransfer):
		return &apiError{status: http.StatusBadRequest, code: "self_transfer", message: err.Error()}
	case errors.Is(err, ledger.ErrInvalidAmount):
		return &apiError{status: http.StatusBadRequest, code: "invalid_amount", message: err.Error()}
	case errors.Is(err, idempotency.ErrEmptyKey), errors.Is(err, idempotency.ErrKeyTooLong):
		return &apiError{status: http.StatusBadRequest, code: "invalid_idempotency_key", message: err.Error()}
	case errors.Is(err, money.ErrInvalidCurrency),
		errors.Is(err, money.ErrMissingField),
		errors.Is(err, money.ErrCurrencyMismatch),
		errors.Is(err, money.ErrOverflow):
		return &apiError{status: http.StatusBadRequest, code: "invalid_input", message: err.Error()}
	case errors.Is(err, ledger.ErrInvalidInput):
		return &apiError{status: http.StatusBadRequest, code: "invalid_input", message: err.Error()}
	}

	// Default — something unexpected. Don't leak details.
	return &apiError{
		status:  http.StatusInternalServerError,
		code:    "internal",
		message: "internal server error",
		inner:   err,
	}
}

// writeError serializes err as the DESIGN.md §7 error envelope. It also
// returns the classified apiError so middleware can log the code/status
// without re-classifying.
func writeError(w http.ResponseWriter, logger *slog.Logger, err error) *apiError {
	ae := classifyError(err)
	if ae == nil {
		return nil
	}
	if ae.status >= 500 && logger != nil && ae.inner != nil {
		// Preserve detail in the server log; the client only ever gets
		// the generic message.
		logger.Error("internal error",
			slog.String("error_code", ae.code),
			slog.String("error", ae.inner.Error()),
		)
	}
	writeJSON(w, ae.status, errorEnvelope{Error: errorBody{Code: ae.code, Message: ae.message}})
	return ae
}

// writeJSON is the single place response bodies get written. It sets
// Content-Type explicitly and swallows marshal errors (they indicate a
// programmer bug in the response shape, not a client error).
func writeJSON(w http.ResponseWriter, status int, body any) {
	buf, err := json.Marshal(body)
	if err != nil {
		// Fall back to a minimal envelope. This path should be unreachable
		// for all handler response shapes in this package.
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"error":{"code":"internal","message":"failed to encode response"}}`))
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(buf)
}
