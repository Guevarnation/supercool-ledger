package http

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"time"

	"github.com/guevarnation/supercool-ledger/internal/idempotency"
	"github.com/guevarnation/supercool-ledger/internal/ledger"
	"github.com/guevarnation/supercool-ledger/internal/money"
)

// -----------------------------------------------------------------------------
// Response shapes
// -----------------------------------------------------------------------------

// accountResponse is the wire shape for an account read/create. Balance is
// embedded so GET /accounts/{id} is a single round-trip. money.Money already
// marshals to {"amount_minor":N,"currency":"USD"}.
type accountResponse struct {
	ID        string      `json:"id"`
	OwnerID   string      `json:"owner_id"`
	Currency  string      `json:"currency"`
	Type      string      `json:"type"`
	CreatedAt time.Time   `json:"created_at"`
	Balance   money.Money `json:"balance"`
}

type entryResponse struct {
	ID         string      `json:"id"`
	TransferID string      `json:"transfer_id"`
	AccountID  string      `json:"account_id"`
	Direction  string      `json:"direction"`
	Amount     money.Money `json:"amount"`
	CreatedAt  time.Time   `json:"created_at"`
}

// NOTE: the JSON shape for a posted transfer (POST /transfers, /deposits,
// /withdrawals) lives in internal/ledger/response.go next to the service.
// The store serializes it at write time so the bytes persisted in
// transfers.response_body match what the client received; under idempotency
// replay the store returns those stored bytes and the handler writes them
// verbatim (DESIGN.md §6). Keeping the shape out of this package is
// deliberate — two definitions cannot drift on field order or tags.

// listTransactionsResponse is the wire shape for GET /accounts/{id}/transactions.
// NextCursor uses omitempty: absent/empty means the list is exhausted and the
// client should stop paging (DESIGN.md §7).
type listTransactionsResponse struct {
	Entries    []entryResponse `json:"entries"`
	NextCursor string          `json:"next_cursor,omitempty"`
}

// -----------------------------------------------------------------------------
// Request shapes
// -----------------------------------------------------------------------------

type createAccountRequest struct {
	Currency string `json:"currency"`
}

type transferRequest struct {
	IdempotencyKey string `json:"idempotency_key"`
	FromAccountID  string `json:"from_account_id"`
	ToAccountID    string `json:"to_account_id"`
	AmountMinor    int64  `json:"amount_minor"`
	Currency       string `json:"currency"`
}

type depositRequest struct {
	IdempotencyKey string `json:"idempotency_key"`
	ToAccountID    string `json:"to_account_id"`
	AmountMinor    int64  `json:"amount_minor"`
	Currency       string `json:"currency"`
}

type withdrawRequest struct {
	IdempotencyKey string `json:"idempotency_key"`
	FromAccountID  string `json:"from_account_id"`
	AmountMinor    int64  `json:"amount_minor"`
	Currency       string `json:"currency"`
}

// -----------------------------------------------------------------------------
// Helpers
// -----------------------------------------------------------------------------

// readBody enforces the body-size cap and returns the raw bytes plus a
// normalized error suitable for handler surfacing.
func readBody(w http.ResponseWriter, r *http.Request) ([]byte, error) {
	r.Body = http.MaxBytesReader(w, r.Body, maxBodyBytes)
	buf, err := io.ReadAll(r.Body)
	if err != nil {
		// MaxBytesError → 413 via classifier's default mapping; all other
		// read errors are client-side. Surface as invalid_input.
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			return nil, newAPIError(http.StatusRequestEntityTooLarge, "invalid_input", "request body too large")
		}
		return nil, newAPIError(http.StatusBadRequest, "invalid_input", "failed to read request body")
	}
	return buf, nil
}

// decodeJSON is a thin wrapper with DisallowUnknownFields enabled so typos
// in client bodies surface as 400s instead of being silently ignored.
func decodeJSON(raw []byte, v any) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return newAPIError(http.StatusBadRequest, "invalid_input", "malformed JSON body")
	}
	return nil
}

// mustCaller retrieves the caller from the context. Reaching the handler
// without a caller means the auth middleware was bypassed; that's a wiring
// bug we surface as 401 rather than 500 to avoid leaking the misconfig.
func mustCaller(r *http.Request) (ledger.CallerContext, *apiError) {
	c, ok := callerFrom(r.Context())
	if !ok {
		return ledger.CallerContext{}, newAPIError(http.StatusUnauthorized, "unauthenticated", "no caller bound to request")
	}
	return c, nil
}

// -----------------------------------------------------------------------------
// Handlers
// -----------------------------------------------------------------------------

// handleHealthz — always 200. No auth, no dependencies. DESIGN.md §7.
func (s *Server) handleHealthz(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

// handleReadyz — pings the backing store via the injected PingFunc. When
// no ping is wired (e.g. memory store), always reports ready.
func (s *Server) handleReadyz(w http.ResponseWriter, r *http.Request) {
	if s.ping != nil {
		if err := s.ping(r.Context()); err != nil {
			s.logger.Warn("readyz ping failed", slog.String("error", err.Error()))
			writeJSON(w, http.StatusServiceUnavailable, map[string]string{"status": "not_ready"})
			return
		}
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

// handleCreateAccount — POST /accounts. OwnerID from caller, currency
// from body, always type=user (admins create system accounts by direct
// DB seed; the API does not expose that path).
func (s *Server) handleCreateAccount(w http.ResponseWriter, r *http.Request) {
	caller, aerr := mustCaller(r)
	if aerr != nil {
		writeError(w, s.logger, aerr)
		return
	}
	raw, err := readBody(w, r)
	if err != nil {
		writeError(w, s.logger, err)
		return
	}
	var req createAccountRequest
	if err := decodeJSON(raw, &req); err != nil {
		writeError(w, s.logger, err)
		return
	}
	if req.Currency == "" {
		writeError(w, s.logger, newAPIError(http.StatusBadRequest, "invalid_input", "currency is required"))
		return
	}

	acct, err := s.svc.CreateAccount(r.Context(), caller, ledger.NewAccountInput{
		OwnerID:  caller.OwnerID.String(),
		Currency: req.Currency,
		Type:     ledger.AccountTypeUser,
	})
	if err != nil {
		writeError(w, s.logger, err)
		return
	}

	// Freshly created account has zero balance — avoid the extra round trip
	// to recompute it.
	zero := money.Zero(acct.Currency)
	writeJSON(w, http.StatusCreated, toAccountResponse(acct, zero))
}

// handleGetAccount — GET /accounts/{id}. Ownership enforced in the service;
// admins bypass. Metadata and balance are returned from a single atomic read
// (Service.GetAccountWithBalance), so a concurrent transfer cannot land
// between the two and produce a transiently-wrong balance (DESIGN.md §7).
func (s *Server) handleGetAccount(w http.ResponseWriter, r *http.Request) {
	caller, aerr := mustCaller(r)
	if aerr != nil {
		writeError(w, s.logger, aerr)
		return
	}
	id := r.PathValue("id")
	if id == "" {
		writeError(w, s.logger, newAPIError(http.StatusBadRequest, "invalid_input", "account id is required"))
		return
	}
	acct, bal, err := s.svc.GetAccountWithBalance(r.Context(), caller, id)
	if err != nil {
		writeError(w, s.logger, err)
		return
	}
	writeJSON(w, http.StatusOK, toAccountResponse(acct, bal))
}

// handleListTransactions — GET /accounts/{id}/transactions?cursor=&limit=.
// Cursor-based pagination per DESIGN.md §7: cursor is opaque, limit defaults
// to 50 and is clamped to 200 by the service layer. Negative/malformed
// limits fall back to the default (clamp, don't error). Malformed cursors
// surface as 400 invalid_input via ErrInvalidInput from the service.
func (s *Server) handleListTransactions(w http.ResponseWriter, r *http.Request) {
	caller, aerr := mustCaller(r)
	if aerr != nil {
		writeError(w, s.logger, aerr)
		return
	}
	id := r.PathValue("id")
	if id == "" {
		writeError(w, s.logger, newAPIError(http.StatusBadRequest, "invalid_input", "account id is required"))
		return
	}

	cursor := r.URL.Query().Get("cursor")
	limit := parseLimit(r)

	res, err := s.svc.ListTransactions(r.Context(), ledger.ListTransactionsInput{
		Caller:    caller,
		AccountID: id,
		Cursor:    cursor,
		Limit:     limit,
	})
	if err != nil {
		writeError(w, s.logger, err)
		return
	}
	out := make([]entryResponse, len(res.Entries))
	for i, e := range res.Entries {
		out[i] = toEntryResponse(e)
	}
	writeJSON(w, http.StatusOK, listTransactionsResponse{Entries: out, NextCursor: res.NextCursor})
}

// parseLimit reads ?limit=N. Non-positive or unparseable values fall back
// to 0 — the service layer converts that to the default (50) and enforces
// the cap (200). Keeping the clamp in one place avoids drift.
func parseLimit(r *http.Request) int {
	s := r.URL.Query().Get("limit")
	if s == "" {
		return 0
	}
	n, err := strconv.Atoi(s)
	if err != nil || n <= 0 {
		return 0
	}
	return n
}

// handleTransfer — POST /transfers. The Idempotency-Key header is
// authoritative; a body-level idempotency_key, if present, MUST match the
// header. This prevents the "header set, body forgot" bug where retries
// look idempotent to the proxy but not to the service.
func (s *Server) handleTransfer(w http.ResponseWriter, r *http.Request) {
	caller, aerr := mustCaller(r)
	if aerr != nil {
		writeError(w, s.logger, aerr)
		return
	}
	raw, aerr2 := readBody(w, r)
	if aerr2 != nil {
		writeError(w, s.logger, aerr2)
		return
	}
	var req transferRequest
	if err := decodeJSON(raw, &req); err != nil {
		writeError(w, s.logger, err)
		return
	}

	key, aerr3 := resolveIdempotencyKey(r, req.IdempotencyKey)
	if aerr3 != nil {
		writeError(w, s.logger, aerr3)
		return
	}
	if err := idempotency.ValidateKey(key); err != nil {
		writeError(w, s.logger, err)
		return
	}

	amount, err := money.New(req.AmountMinor, req.Currency)
	if err != nil {
		writeError(w, s.logger, err)
		return
	}

	canonical, err := idempotency.CanonicalJSON(raw)
	if err != nil {
		writeError(w, s.logger, newAPIError(http.StatusBadRequest, "invalid_input", "malformed JSON body"))
		return
	}

	// `start` anchors the replay-vs-success distinction below. We compute
	// it outside the service call so the heuristic sees the full call
	// duration, matching how service.recordTransferOutcome computes it.
	start := time.Now()
	tr, err := s.svc.Transfer(r.Context(), caller, canonical, ledger.PostTransferInput{
		IdempotencyKey: key,
		FromAccountID:  req.FromAccountID,
		ToAccountID:    req.ToAccountID,
		Amount:         amount,
		RequestBody:    canonical,
	})
	if err != nil {
		// Outcome label mirrors ledger_transfer_outcomes_total: "failure"
		// covers every error path, fine-grained error codes live in the
		// response envelope and the metrics labels elsewhere.
		setRequestOutcome(r.Context(), "", "failure")
		writeError(w, s.logger, err)
		return
	}
	setRequestOutcome(r.Context(), tr.ID, transferOutcome(start, tr))
	writeTransferResponse(w, s.logger, tr)
}

// transferOutcome labels a successful Transfer/Deposit/Withdraw as either
// a fresh "success" or an "idempotency_replay" of a previously-accepted
// post. Mirrors service.recordTransferOutcome so the log attr and the
// metric counter stay in lock-step. DESIGN.md §11.
func transferOutcome(start time.Time, tr ledger.Transfer) string {
	if ledger.IsReplay(start, tr) {
		return "idempotency_replay"
	}
	return "success"
}

// handleDeposit — POST /deposits.
func (s *Server) handleDeposit(w http.ResponseWriter, r *http.Request) {
	caller, aerr := mustCaller(r)
	if aerr != nil {
		writeError(w, s.logger, aerr)
		return
	}
	raw, aerr2 := readBody(w, r)
	if aerr2 != nil {
		writeError(w, s.logger, aerr2)
		return
	}
	var req depositRequest
	if err := decodeJSON(raw, &req); err != nil {
		writeError(w, s.logger, err)
		return
	}
	key, aerr3 := resolveIdempotencyKey(r, req.IdempotencyKey)
	if aerr3 != nil {
		writeError(w, s.logger, aerr3)
		return
	}
	if err := idempotency.ValidateKey(key); err != nil {
		writeError(w, s.logger, err)
		return
	}
	amount, err := money.New(req.AmountMinor, req.Currency)
	if err != nil {
		writeError(w, s.logger, err)
		return
	}
	canonical, err := idempotency.CanonicalJSON(raw)
	if err != nil {
		writeError(w, s.logger, newAPIError(http.StatusBadRequest, "invalid_input", "malformed JSON body"))
		return
	}
	start := time.Now()
	tr, err := s.svc.Deposit(r.Context(), caller, canonical, ledger.DepositInput{
		IdempotencyKey: key,
		ToAccountID:    req.ToAccountID,
		Amount:         amount,
		RequestBody:    canonical,
	})
	if err != nil {
		setRequestOutcome(r.Context(), "", "failure")
		writeError(w, s.logger, err)
		return
	}
	setRequestOutcome(r.Context(), tr.ID, transferOutcome(start, tr))
	writeTransferResponse(w, s.logger, tr)
}

// handleWithdraw — POST /withdrawals.
func (s *Server) handleWithdraw(w http.ResponseWriter, r *http.Request) {
	caller, aerr := mustCaller(r)
	if aerr != nil {
		writeError(w, s.logger, aerr)
		return
	}
	raw, aerr2 := readBody(w, r)
	if aerr2 != nil {
		writeError(w, s.logger, aerr2)
		return
	}
	var req withdrawRequest
	if err := decodeJSON(raw, &req); err != nil {
		writeError(w, s.logger, err)
		return
	}
	key, aerr3 := resolveIdempotencyKey(r, req.IdempotencyKey)
	if aerr3 != nil {
		writeError(w, s.logger, aerr3)
		return
	}
	if err := idempotency.ValidateKey(key); err != nil {
		writeError(w, s.logger, err)
		return
	}
	amount, err := money.New(req.AmountMinor, req.Currency)
	if err != nil {
		writeError(w, s.logger, err)
		return
	}
	canonical, err := idempotency.CanonicalJSON(raw)
	if err != nil {
		writeError(w, s.logger, newAPIError(http.StatusBadRequest, "invalid_input", "malformed JSON body"))
		return
	}
	start := time.Now()
	tr, err := s.svc.Withdraw(r.Context(), caller, canonical, ledger.WithdrawInput{
		IdempotencyKey: key,
		FromAccountID:  req.FromAccountID,
		Amount:         amount,
		RequestBody:    canonical,
	})
	if err != nil {
		setRequestOutcome(r.Context(), "", "failure")
		writeError(w, s.logger, err)
		return
	}
	setRequestOutcome(r.Context(), tr.ID, transferOutcome(start, tr))
	writeTransferResponse(w, s.logger, tr)
}

// handleReconcile — admin-only. The service enforces the admin check; the
// handler just shapes the response. Both balanced and drift are 200.
func (s *Server) handleReconcile(w http.ResponseWriter, r *http.Request) {
	caller, aerr := mustCaller(r)
	if aerr != nil {
		writeError(w, s.logger, aerr)
		return
	}
	report, err := s.svc.Reconcile(r.Context(), caller)
	if err != nil {
		writeError(w, s.logger, err)
		return
	}
	writeJSON(w, http.StatusOK, report)
}

// resolveIdempotencyKey picks the canonical key between the header and
// body. Header is authoritative. When both are present they must agree;
// disagreement is a 400 invalid_idempotency_key. When only one is
// present, it wins.
func resolveIdempotencyKey(r *http.Request, bodyKey string) (string, *apiError) {
	header := r.Header.Get("Idempotency-Key")
	switch {
	case header != "" && bodyKey != "" && header != bodyKey:
		return "", newAPIError(http.StatusBadRequest, "invalid_idempotency_key",
			"Idempotency-Key header and body idempotency_key disagree")
	case header != "":
		return header, nil
	case bodyKey != "":
		return bodyKey, nil
	default:
		return "", newAPIError(http.StatusBadRequest, "invalid_idempotency_key",
			"Idempotency-Key header is required")
	}
}

// -----------------------------------------------------------------------------
// Domain → wire conversions
// -----------------------------------------------------------------------------

func toAccountResponse(a ledger.Account, bal money.Money) accountResponse {
	return accountResponse{
		ID:        a.ID,
		OwnerID:   a.OwnerID,
		Currency:  a.Currency,
		Type:      string(a.Type),
		CreatedAt: a.CreatedAt,
		Balance:   bal,
	}
}

func toEntryResponse(e ledger.Entry) entryResponse {
	return entryResponse{
		ID:         e.ID,
		TransferID: e.TransferID,
		AccountID:  e.AccountID,
		Direction:  string(e.Direction),
		Amount:     e.Amount,
		CreatedAt:  e.CreatedAt,
	}
}

// writeTransferResponse writes a posted/replayed transfer to w as
// `Content-Type: application/json` with status 201 and body = tr.ResponseBody
// verbatim. The service populates ResponseBody on both the fresh post path
// (service marshals the response; store persists it) and the idempotency
// replay path (store returns stored bytes). Writing those bytes here — not
// re-marshaling the Transfer struct — is what makes DESIGN.md §6's
// "byte-for-byte" replay contract true. If ResponseBody is empty (e.g. a
// misconfigured store) we fall back to a marshal via the canonical helper
// so the client still gets a well-formed response; a marshal failure at
// this point is a programmer bug, surfaced as a generic 500.
func writeTransferResponse(w http.ResponseWriter, logger *slog.Logger, tr ledger.Transfer) {
	body := tr.ResponseBody
	if len(body) == 0 {
		var err error
		body, err = ledger.MarshalTransferResponse(tr)
		if err != nil {
			writeError(w, logger, err)
			return
		}
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	_, _ = w.Write(body)
}
