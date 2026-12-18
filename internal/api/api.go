// Package api is the HTTP surface of tallyd.
package api

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strconv"

	"github.com/jayyyyqwq/tallyd/internal/ledger"
)

const maxBody = 1 << 20 // 1 MiB

// Ledger is what the handlers need from the ledger service.
type Ledger interface {
	CreateAccount(ctx context.Context, id, currency string, allowNegative bool) (ledger.Account, error)
	Account(ctx context.Context, id string) (ledger.Account, error)
	Entries(ctx context.Context, accountID string, after int64, limit int) ([]ledger.EntryRecord, error)
	Post(ctx context.Context, req ledger.Request) (ledger.Result, error)
}

type server struct {
	ledger Ledger
	log    *slog.Logger
}

// New returns the HTTP handler for l.
func New(l Ledger, log *slog.Logger) http.Handler {
	s := &server{ledger: l, log: log}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
	})
	mux.HandleFunc("POST /accounts", s.createAccount)
	mux.HandleFunc("GET /accounts/{id}", s.getAccount)
	mux.HandleFunc("GET /accounts/{id}/entries", s.listEntries)
	mux.HandleFunc("POST /transfers", s.transfer)
	return mux
}

type createAccountBody struct {
	ID            string `json:"id"`
	Currency      string `json:"currency"`
	AllowNegative bool   `json:"allow_negative"`
}

func (s *server) createAccount(w http.ResponseWriter, r *http.Request) {
	var body createAccountBody
	if !decode(w, r, &body) {
		return
	}
	a, err := s.ledger.CreateAccount(r.Context(), body.ID, body.Currency, body.AllowNegative)
	if err != nil {
		s.fail(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, a)
}

func (s *server) getAccount(w http.ResponseWriter, r *http.Request) {
	a, err := s.ledger.Account(r.Context(), r.PathValue("id"))
	if err != nil {
		s.fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, a)
}

func (s *server) listEntries(w http.ResponseWriter, r *http.Request) {
	after, err := intParam(r, "after", 0)
	if err != nil {
		s.fail(w, err)
		return
	}
	limit, err := intParam(r, "limit", 100)
	if err != nil {
		s.fail(w, err)
		return
	}
	entries, err := s.ledger.Entries(r.Context(), r.PathValue("id"), after, int(limit))
	if err != nil {
		s.fail(w, err)
		return
	}
	var next *int64
	if n := len(entries); n > 0 {
		next = &entries[n-1].ID
	}
	writeJSON(w, http.StatusOK, map[string]any{"entries": entries, "next_after": next})
}

type transferBody struct {
	Currency    string       `json:"currency"`
	Description string       `json:"description"`
	Legs        []ledger.Leg `json:"legs"`
}

func (s *server) transfer(w http.ResponseWriter, r *http.Request) {
	key := r.Header.Get("Idempotency-Key")
	if key == "" {
		writeError(w, http.StatusBadRequest, "invalid_request", "the Idempotency-Key header is required")
		return
	}
	var body transferBody
	if !decode(w, r, &body) {
		return
	}
	res, err := s.ledger.Post(r.Context(), ledger.Request{
		IdempotencyKey: key,
		Currency:       body.Currency,
		Description:    body.Description,
		Legs:           body.Legs,
	})
	if err != nil {
		s.fail(w, err)
		return
	}
	status := http.StatusCreated
	if res.Replayed {
		status = http.StatusOK
		w.Header().Set("Idempotent-Replayed", "true")
	}
	writeJSON(w, status, res)
}

// fail maps a service error to a response. Anything unexpected is logged in
// full and reported to the client without details.
func (s *server) fail(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, ledger.ErrInvalid):
		writeError(w, http.StatusBadRequest, "invalid_request", err.Error())
	case errors.Is(err, ledger.ErrAccountNotFound):
		writeError(w, http.StatusNotFound, "account_not_found", err.Error())
	case errors.Is(err, ledger.ErrAccountExists):
		writeError(w, http.StatusConflict, "account_exists", err.Error())
	case errors.Is(err, ledger.ErrInsufficientFunds):
		writeError(w, http.StatusUnprocessableEntity, "insufficient_funds", err.Error())
	case errors.Is(err, ledger.ErrKeyReuse):
		writeError(w, http.StatusUnprocessableEntity, "idempotency_key_reuse", err.Error())
	case errors.Is(err, ledger.ErrBusy):
		w.Header().Set("Retry-After", "1")
		writeError(w, http.StatusServiceUnavailable, "busy", err.Error())
	case errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded):
		// The client went away or the request timed out. Not a server fault.
		writeError(w, http.StatusServiceUnavailable, "cancelled", "request cancelled or timed out")
	default:
		s.log.Error("request failed", "err", err)
		writeError(w, http.StatusInternalServerError, "internal", "internal error")
	}
}

// decode reads one JSON object and rejects unknown fields and trailing data.
func decode(w http.ResponseWriter, r *http.Request, dst any) bool {
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBody))
	dec.DisallowUnknownFields()

	err := dec.Decode(dst)
	if err == nil {
		if _, more := dec.Token(); !errors.Is(more, io.EOF) {
			err = errors.New("unexpected data after the JSON object")
		}
	}
	if err == nil {
		return true
	}
	var tooBig *http.MaxBytesError
	if errors.As(err, &tooBig) {
		writeError(w, http.StatusRequestEntityTooLarge, "too_large", "request body is too large")
		return false
	}
	writeError(w, http.StatusBadRequest, "invalid_request", "malformed JSON: "+err.Error())
	return false
}

func intParam(r *http.Request, name string, def int64) (int64, error) {
	raw := r.URL.Query().Get(name)
	if raw == "" {
		return def, nil
	}
	n, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || n < 0 {
		return 0, errors.Join(ledger.ErrInvalid, errors.New(name+" must be a non-negative integer"))
	}
	return n, nil
}

type errorBody struct {
	Error struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

func writeError(w http.ResponseWriter, status int, code, message string) {
	var b errorBody
	b.Error.Code, b.Error.Message = code, message
	writeJSON(w, status, b)
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
