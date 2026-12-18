package api

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/jayyyyqwq/tallyd/internal/ledger"
)

// fake implements Ledger with canned answers.
type fake struct {
	post    func(ledger.Request) (ledger.Result, error)
	account func(string) (ledger.Account, error)
	create  func(id, cur string, neg bool) (ledger.Account, error)
	entries func(id string, after int64, limit int) ([]ledger.EntryRecord, error)
}

func (f fake) Post(_ context.Context, r ledger.Request) (ledger.Result, error) { return f.post(r) }
func (f fake) Account(_ context.Context, id string) (ledger.Account, error)    { return f.account(id) }
func (f fake) CreateAccount(_ context.Context, id, c string, n bool) (ledger.Account, error) {
	return f.create(id, c, n)
}
func (f fake) Entries(_ context.Context, id string, a int64, l int) ([]ledger.EntryRecord, error) {
	return f.entries(id, a, l)
}

func serve(l Ledger, method, path, body string, headers ...string) *httptest.ResponseRecorder {
	h := New(l, slog.New(slog.NewTextHandler(io.Discard, nil)))
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	for i := 0; i+1 < len(headers); i += 2 {
		req.Header.Set(headers[i], headers[i+1])
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

const validTransfer = `{"currency":"USD","description":"rent","legs":[{"account_id":"a","amount":-5},{"account_id":"b","amount":5}]}`

func TestTransferNeedsIdempotencyKey(t *testing.T) {
	rec := serve(fake{}, "POST", "/transfers", validTransfer)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("want 400, got %d", rec.Code)
	}
}

func TestTransferPassesRequestThrough(t *testing.T) {
	var got ledger.Request
	f := fake{post: func(r ledger.Request) (ledger.Result, error) {
		got = r
		return ledger.Result{TransactionID: "t1"}, nil
	}}
	rec := serve(f, "POST", "/transfers", validTransfer, "Idempotency-Key", "key-1")

	if rec.Code != http.StatusCreated {
		t.Fatalf("want 201, got %d: %s", rec.Code, rec.Body)
	}
	if got.IdempotencyKey != "key-1" || got.Currency != "USD" || len(got.Legs) != 2 || got.Legs[0].Amount != -5 {
		t.Fatalf("request not passed through: %+v", got)
	}
}

func TestReplayedTransferIs200WithHeader(t *testing.T) {
	f := fake{post: func(ledger.Request) (ledger.Result, error) {
		return ledger.Result{TransactionID: "t1", Replayed: true}, nil
	}}
	rec := serve(f, "POST", "/transfers", validTransfer, "Idempotency-Key", "key-1")

	if rec.Code != http.StatusOK {
		t.Fatalf("want 200, got %d", rec.Code)
	}
	if rec.Header().Get("Idempotent-Replayed") != "true" {
		t.Fatal("missing Idempotent-Replayed header")
	}
}

func TestErrorMapping(t *testing.T) {
	tests := []struct {
		err    error
		status int
		code   string
	}{
		{ledger.ErrInvalid, 400, "invalid_request"},
		{ledger.ErrAccountNotFound, 404, "account_not_found"},
		{ledger.ErrAccountExists, 409, "account_exists"},
		{ledger.ErrInsufficientFunds, 422, "insufficient_funds"},
		{ledger.ErrKeyReuse, 422, "idempotency_key_reuse"},
		{ledger.ErrBusy, 503, "busy"},
		{errors.New("connection refused to 10.0.0.5"), 500, "internal"},
	}
	for _, tc := range tests {
		t.Run(tc.code, func(t *testing.T) {
			f := fake{post: func(ledger.Request) (ledger.Result, error) { return ledger.Result{}, tc.err }}
			rec := serve(f, "POST", "/transfers", validTransfer, "Idempotency-Key", "k")

			if rec.Code != tc.status {
				t.Fatalf("want %d, got %d", tc.status, rec.Code)
			}
			var body struct {
				Error struct{ Code, Message string }
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
				t.Fatal(err)
			}
			if body.Error.Code != tc.code {
				t.Fatalf("want code %q, got %q", tc.code, body.Error.Code)
			}
			if tc.status == 500 && strings.Contains(rec.Body.String(), "10.0.0.5") {
				t.Fatal("internal error details leaked to the client")
			}
		})
	}
}

func TestCancelledRequestIsNotAnInternalError(t *testing.T) {
	for _, cause := range []error{context.Canceled, context.DeadlineExceeded} {
		f := fake{post: func(ledger.Request) (ledger.Result, error) { return ledger.Result{}, cause }}
		rec := serve(f, "POST", "/transfers", validTransfer, "Idempotency-Key", "k")
		if rec.Code != http.StatusServiceUnavailable || !strings.Contains(rec.Body.String(), "cancelled") {
			t.Errorf("%v: want 503 cancelled, got %d %s", cause, rec.Code, rec.Body)
		}
	}
}

func TestBusyAsksClientToRetry(t *testing.T) {
	f := fake{post: func(ledger.Request) (ledger.Result, error) { return ledger.Result{}, ledger.ErrBusy }}
	rec := serve(f, "POST", "/transfers", validTransfer, "Idempotency-Key", "k")
	if rec.Header().Get("Retry-After") == "" {
		t.Fatal("503 should carry Retry-After")
	}
}

func TestBadJSONIs400(t *testing.T) {
	bodies := map[string]string{
		"not json":      `{`,
		"unknown field": `{"currency":"USD","legs":[],"surprise":1}`,
		"trailing data": validTransfer + `{}`,
	}
	for name, body := range bodies {
		t.Run(name, func(t *testing.T) {
			rec := serve(fake{}, "POST", "/transfers", body, "Idempotency-Key", "k")
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("want 400, got %d", rec.Code)
			}
		})
	}
}

func TestOversizedBodyIs413(t *testing.T) {
	big := `{"currency":"USD","description":"` + strings.Repeat("x", maxBody) + `"}`
	rec := serve(fake{}, "POST", "/transfers", big, "Idempotency-Key", "k")
	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("want 413, got %d", rec.Code)
	}
}

func TestCreateAccount(t *testing.T) {
	var gotID, gotCur string
	var gotNeg bool
	f := fake{create: func(id, cur string, neg bool) (ledger.Account, error) {
		gotID, gotCur, gotNeg = id, cur, neg
		return ledger.Account{ID: id, Currency: cur, AllowNegative: neg}, nil
	}}
	rec := serve(f, "POST", "/accounts", `{"id":"alice","currency":"USD","allow_negative":true}`)

	if rec.Code != http.StatusCreated {
		t.Fatalf("want 201, got %d: %s", rec.Code, rec.Body)
	}
	if gotID != "alice" || gotCur != "USD" || !gotNeg {
		t.Fatalf("got %q %q %v", gotID, gotCur, gotNeg)
	}
}

func TestGetAccountNotFound(t *testing.T) {
	f := fake{account: func(string) (ledger.Account, error) { return ledger.Account{}, ledger.ErrAccountNotFound }}
	if rec := serve(f, "GET", "/accounts/nobody", ""); rec.Code != http.StatusNotFound {
		t.Fatalf("want 404, got %d", rec.Code)
	}
}

func TestEntriesPaginationParams(t *testing.T) {
	var gotAfter int64
	var gotLimit int
	f := fake{entries: func(_ string, after int64, limit int) ([]ledger.EntryRecord, error) {
		gotAfter, gotLimit = after, limit
		return []ledger.EntryRecord{{ID: 8}, {ID: 9}}, nil
	}}
	rec := serve(f, "GET", "/accounts/a/entries?after=7&limit=2", "")

	if rec.Code != http.StatusOK {
		t.Fatalf("want 200, got %d", rec.Code)
	}
	if gotAfter != 7 || gotLimit != 2 {
		t.Fatalf("after=%d limit=%d", gotAfter, gotLimit)
	}
	var body struct {
		NextAfter *int64 `json:"next_after"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &body)
	if body.NextAfter == nil || *body.NextAfter != 9 {
		t.Fatalf("next_after should be the last id, got %v", body.NextAfter)
	}
}

func TestEntriesRejectsBadQuery(t *testing.T) {
	for _, q := range []string{"after=abc", "limit=-1", "limit=x"} {
		if rec := serve(fake{}, "GET", "/accounts/a/entries?"+q, ""); rec.Code != http.StatusBadRequest {
			t.Errorf("%s: want 400, got %d", q, rec.Code)
		}
	}
}

func TestHealthz(t *testing.T) {
	if rec := serve(fake{}, "GET", "/healthz", ""); rec.Code != http.StatusOK {
		t.Fatalf("want 200, got %d", rec.Code)
	}
}
