package ledger

import (
	"bytes"
	"context"
	crand "crypto/rand"
	"errors"
	"fmt"
	"math/rand/v2"
	"sort"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/jayyyyqwq/tallyd/internal/audit"
)

// Postgres error codes the service reacts to.
const (
	codeSerialization = "40001"
	codeDeadlock      = "40P01"
	codeUnique        = "23505"
	codeCheck         = "23514"
	codeOutOfRange    = "22003"
	codeBadText       = "22021" // invalid byte sequence for the database encoding (also NUL)

	maxPageSize = 1000

	keyConstraint     = "transactions_idempotency_key_key"
	balanceConstraint = "balance_not_negative"
)

// Account is a balance holder in a single currency.
type Account struct {
	ID            string    `json:"id"`
	Currency      string    `json:"currency"`
	AllowNegative bool      `json:"allow_negative"`
	Balance       int64     `json:"balance"`
	ChainHead     string    `json:"chain_head"`
	CreatedAt     time.Time `json:"created_at"`
}

// EntryRecord is one stored leg of a transaction.
type EntryRecord struct {
	ID            int64     `json:"id"`
	TransactionID string    `json:"transaction_id"`
	AccountID     string    `json:"account_id"`
	Currency      string    `json:"currency"`
	Amount        int64     `json:"amount"`
	Hash          string    `json:"hash"`
	CreatedAt     time.Time `json:"created_at"`
}

// Result is what Post returns. Replayed is true when the idempotency key had
// been used before and nothing new was written.
type Result struct {
	TransactionID string        `json:"transaction_id"`
	Replayed      bool          `json:"replayed"`
	Currency      string        `json:"currency"`
	Description   string        `json:"description"`
	CreatedAt     time.Time     `json:"created_at"`
	Entries       []EntryRecord `json:"entries"`
}

// Service is the ledger. It is safe for concurrent use.
type Service struct {
	pool        *pgxpool.Pool
	maxAttempts int
	isolation   pgx.TxIsoLevel
	retries     atomic.Int64
}

// Option configures a Service.
type Option func(*Service)

// WithIsolation sets the isolation level Post runs at. Only pgx.ReadCommitted
// and pgx.Serializable are meaningful here; see docs/adr/0002.
func WithIsolation(level pgx.TxIsoLevel) Option {
	return func(s *Service) { s.isolation = level }
}

// Retries is how many times Post re-ran a transaction because of a
// serialization failure, deadlock or lost idempotency-key race.
func (s *Service) Retries() int64 { return s.retries.Load() }

// NewService returns a ledger backed by pool. The schema must already be migrated.
func NewService(pool *pgxpool.Pool, opts ...Option) *Service {
	s := &Service{pool: pool, maxAttempts: 10, isolation: pgx.ReadCommitted}
	for _, o := range opts {
		o(s)
	}
	return s
}

// CreateAccount adds an account. Creating the same id twice is ErrAccountExists.
func (s *Service) CreateAccount(ctx context.Context, id, currency string, allowNegative bool) (Account, error) {
	if id == "" || len(id) > maxAccountIDLen || !validText(id) {
		return Account{}, invalid("account id must be 1 to %d bytes of valid UTF-8 without NUL", maxAccountIDLen)
	}
	if !currencyRE.MatchString(currency) {
		return Account{}, invalid("currency must be three uppercase letters")
	}
	var a Account
	err := s.pool.QueryRow(ctx,
		`INSERT INTO accounts (id, currency, allow_negative) VALUES ($1, $2, $3)
		 RETURNING id, currency, allow_negative, balance, encode(chain_head, 'hex'), created_at`,
		id, currency, allowNegative,
	).Scan(&a.ID, &a.Currency, &a.AllowNegative, &a.Balance, &a.ChainHead, &a.CreatedAt)
	if code, _ := pgCode(err); code == codeUnique {
		return Account{}, ErrAccountExists
	}
	return a, err
}

// Account returns an account and its current balance.
func (s *Service) Account(ctx context.Context, id string) (Account, error) {
	if !validText(id) {
		return Account{}, ErrAccountNotFound // no such account can exist
	}
	var a Account
	err := s.pool.QueryRow(ctx,
		`SELECT id, currency, allow_negative, balance, encode(chain_head, 'hex'), created_at
		   FROM accounts WHERE id = $1`, id,
	).Scan(&a.ID, &a.Currency, &a.AllowNegative, &a.Balance, &a.ChainHead, &a.CreatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return Account{}, ErrAccountNotFound
	}
	return a, err
}

// Entries lists an account's entries with id greater than after, oldest first.
func (s *Service) Entries(ctx context.Context, accountID string, after int64, limit int) ([]EntryRecord, error) {
	if _, err := s.Account(ctx, accountID); err != nil {
		return nil, err
	}
	switch {
	case limit < 1:
		limit = 100
	case limit > maxPageSize:
		limit = maxPageSize
	}
	rows, err := s.pool.Query(ctx,
		`SELECT id, transaction_id::text, account_id, currency, amount, encode(hash, 'hex'), created_at
		   FROM entries WHERE account_id = $1 AND id > $2 ORDER BY id LIMIT $3`,
		accountID, after, limit)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, scanEntry)
}

func scanEntry(row pgx.CollectableRow) (EntryRecord, error) {
	var e EntryRecord
	err := row.Scan(&e.ID, &e.TransactionID, &e.AccountID, &e.Currency, &e.Amount, &e.Hash, &e.CreatedAt)
	return e, err
}

// Post records a transaction exactly once per idempotency key.
//
// It runs at the configured isolation level (READ COMMITTED unless
// WithIsolation says otherwise) and retries on serialization failures,
// deadlocks and lost idempotency-key races, so callers only see ErrBusy when
// contention outlasts every retry.
func (s *Service) Post(ctx context.Context, req Request) (Result, error) {
	if err := req.Validate(); err != nil {
		return Result{}, err
	}
	fp := req.Fingerprint()

	for attempt := 0; attempt < s.maxAttempts; attempt++ {
		res, err := s.postOnce(ctx, req, fp[:])
		if err == nil || !retryable(err) {
			return res, err
		}
		s.retries.Add(1)
		if err := sleep(ctx, backoff(attempt)); err != nil {
			return Result{}, err
		}
	}
	return Result{}, ErrBusy
}

func (s *Service) postOnce(ctx context.Context, req Request, fp []byte) (Result, error) {
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: s.isolation})
	if err != nil {
		return Result{}, err
	}
	defer tx.Rollback(ctx) //nolint:errcheck // rollback after commit is a no-op

	res, found, err := replay(ctx, tx, req, fp)
	if err != nil {
		return Result{}, err
	}
	if !found {
		if res, err = apply(ctx, tx, req, fp); err != nil {
			return Result{}, mapPgError(err)
		}
	}
	// Deferred constraint triggers (zero-sum) fire here, so errors can surface at commit.
	if err := tx.Commit(ctx); err != nil {
		return Result{}, mapPgError(err)
	}
	return res, nil
}

// replay returns the stored result when the key was used before.
func replay(ctx context.Context, tx pgx.Tx, req Request, fp []byte) (Result, bool, error) {
	var id string
	var stored []byte
	err := tx.QueryRow(ctx,
		`SELECT id::text, fingerprint FROM transactions WHERE idempotency_key = $1`,
		req.IdempotencyKey).Scan(&id, &stored)
	if errors.Is(err, pgx.ErrNoRows) {
		return Result{}, false, nil
	}
	if err != nil {
		return Result{}, false, err
	}
	if !bytes.Equal(stored, fp) {
		return Result{}, false, ErrKeyReuse
	}

	res := Result{TransactionID: id, Replayed: true}
	err = tx.QueryRow(ctx,
		`SELECT currency, description, created_at FROM transactions WHERE id = $1::text::uuid`, id,
	).Scan(&res.Currency, &res.Description, &res.CreatedAt)
	if err != nil {
		return Result{}, false, err
	}
	rows, err := tx.Query(ctx,
		`SELECT id, transaction_id::text, account_id, currency, amount, encode(hash, 'hex'), created_at
		   FROM entries WHERE transaction_id = $1::text::uuid ORDER BY id`, id)
	if err != nil {
		return Result{}, false, err
	}
	res.Entries, err = pgx.CollectRows(rows, scanEntry)
	return res, true, err
}

// apply writes a new transaction and its entries.
func apply(ctx context.Context, tx pgx.Tx, req Request, fp []byte) (Result, error) {
	heads, err := lockAccounts(ctx, tx, req)
	if err != nil {
		return Result{}, err
	}

	id, err := newID()
	if err != nil {
		return Result{}, err
	}
	res := Result{TransactionID: id, Currency: req.Currency, Description: req.Description}
	err = tx.QueryRow(ctx,
		`INSERT INTO transactions (id, idempotency_key, fingerprint, currency, description)
		 VALUES ($1::text::uuid, $2, $3, $4, $5) RETURNING created_at`,
		id, req.IdempotencyKey, fp, req.Currency, req.Description).Scan(&res.CreatedAt)
	if err != nil {
		return Result{}, err
	}

	for _, leg := range req.Legs {
		hash := audit.Next(heads[leg.AccountID], audit.Entry{
			TransactionID: id, AccountID: leg.AccountID, Currency: req.Currency, Amount: leg.Amount,
		})
		e := EntryRecord{
			TransactionID: id, AccountID: leg.AccountID, Currency: req.Currency,
			Amount: leg.Amount, Hash: hash.String(),
		}
		err := tx.QueryRow(ctx,
			`INSERT INTO entries (transaction_id, account_id, currency, amount, prev_hash, hash)
			 VALUES ($1::text::uuid, $2, $3, $4, $5, $6) RETURNING id, created_at`,
			id, leg.AccountID, req.Currency, leg.Amount,
			heads[leg.AccountID].Bytes(), hash.Bytes()).Scan(&e.ID, &e.CreatedAt)
		if err != nil {
			return Result{}, err
		}
		heads[leg.AccountID] = hash
		res.Entries = append(res.Entries, e)
	}
	return res, nil
}

// lockAccounts locks every account in the request, in id order so that two
// transfers over the same accounts can never deadlock, and returns their
// current chain heads.
func lockAccounts(ctx context.Context, tx pgx.Tx, req Request) (map[string]audit.Hash, error) {
	ids := make([]string, len(req.Legs))
	for i, l := range req.Legs {
		ids[i] = l.AccountID
	}
	sort.Strings(ids)

	rows, err := tx.Query(ctx,
		`SELECT id, currency, chain_head FROM accounts WHERE id = ANY($1) ORDER BY id FOR UPDATE`, ids)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	heads := make(map[string]audit.Hash, len(ids))
	for rows.Next() {
		var id, currency string
		var raw []byte
		if err := rows.Scan(&id, &currency, &raw); err != nil {
			return nil, err
		}
		if currency != req.Currency {
			return nil, invalid("account %q holds %s, not %s", id, currency, req.Currency)
		}
		head, err := audit.Parse(raw)
		if err != nil {
			return nil, err
		}
		heads[id] = head
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for _, id := range ids {
		if _, ok := heads[id]; !ok {
			return nil, fmt.Errorf("%w: %q", ErrAccountNotFound, id)
		}
	}
	return heads, nil
}

func pgCode(err error) (code, constraint string) {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		return pgErr.Code, pgErr.ConstraintName
	}
	return "", ""
}

// retryable reports whether running the whole transaction again can succeed.
// A unique violation on the idempotency key means another request with the
// same key won the race; the retry will find it and replay.
func retryable(err error) bool {
	code, constraint := pgCode(err)
	switch code {
	case codeSerialization, codeDeadlock:
		return true
	case codeUnique:
		return constraint == keyConstraint
	}
	return false
}

// mapPgError turns database errors that mean something to the caller into
// the package's sentinel errors and leaves the rest alone.
func mapPgError(err error) error {
	code, constraint := pgCode(err)
	switch {
	case code == codeCheck && constraint == balanceConstraint:
		return ErrInsufficientFunds
	case code == codeOutOfRange:
		return invalid("balance would overflow")
	case code == codeBadText:
		return invalid("text is not valid for the database") // backstop for validText
	}
	return err
}

func backoff(attempt int) time.Duration {
	ceiling := min(time.Duration(2<<attempt)*time.Millisecond, 100*time.Millisecond)
	return time.Duration(rand.Int64N(int64(ceiling))) + time.Millisecond
}

func sleep(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// newID returns a random version 4 UUID in text form.
func newID() (string, error) {
	var b [16]byte
	if _, err := crand.Read(b[:]); err != nil {
		return "", err
	}
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16]), nil
}
