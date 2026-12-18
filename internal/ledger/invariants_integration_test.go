package ledger_test

import (
	"errors"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/jayyyyqwq/tallyd/internal/ledger"
)

// These tests talk to Postgres directly and skip the Go service. They show
// that the invariants hold even if the service has a bug or a second writer
// appears.

func pgCode(err error) string {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		return pgErr.Code
	}
	return ""
}

var (
	zeroHash = make([]byte, 32)
	hashA    = filled(0xaa)
	hashB    = filled(0xbb)
)

func filled(b byte) []byte {
	out := make([]byte, 32)
	for i := range out {
		out[i] = b
	}
	return out
}

type rawEntry struct {
	account string
	amount  int64
	prev    []byte
	hash    []byte
}

// rawPost inserts a transaction and entries with plain SQL and commits.
func rawPost(pool *pgxpool.Pool, txID string, entries ...rawEntry) error {
	tx, err := pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	if _, err := tx.Exec(ctx,
		`INSERT INTO transactions (id, idempotency_key, fingerprint, currency)
		 VALUES ($1::text::uuid, $1, $2, 'USD')`, txID, zeroHash); err != nil {
		return err
	}
	for _, e := range entries {
		if _, err := tx.Exec(ctx,
			`INSERT INTO entries (transaction_id, account_id, currency, amount, prev_hash, hash)
			 VALUES ($1::text::uuid, $2, 'USD', $3, $4, $5)`,
			txID, e.account, e.amount, e.prev, e.hash); err != nil {
			return err
		}
	}
	return tx.Commit(ctx)
}

const rawTxID = "00000000-0000-4000-8000-000000000001"

func TestDatabaseRejectsUnbalancedTransaction(t *testing.T) {
	s, pool := setup(t)
	mustAccount(t, s, "a", true)
	mustAccount(t, s, "b", true)

	err := rawPost(pool, rawTxID,
		rawEntry{"a", 5, zeroHash, hashA},
		rawEntry{"b", -3, zeroHash, hashB},
	)
	if pgCode(err) != "TL002" {
		t.Fatalf("want TL002 (zero-sum), got %v", err)
	}
	if n := count(t, pool, "entries"); n != 0 {
		t.Fatalf("rejected transaction left %d entries", n)
	}
	if balance(t, s, "a") != 0 || balance(t, s, "b") != 0 {
		t.Fatal("rejected transaction moved a balance")
	}
}

func TestDatabaseRejectsSingleEntryTransaction(t *testing.T) {
	s, pool := setup(t)
	mustAccount(t, s, "a", true)

	// One entry cannot sum to zero unless the amount is zero, which is banned.
	err := rawPost(pool, rawTxID, rawEntry{"a", 5, zeroHash, hashA})
	if pgCode(err) != "TL002" {
		t.Fatalf("want TL002, got %v", err)
	}
}

func TestDatabaseRejectsEntriesThatForkTheChain(t *testing.T) {
	s, pool := setup(t)
	mustAccount(t, s, "world", true)
	mustAccount(t, s, "alice", false)
	if _, err := s.Post(ctx, transfer("k1", "world", "alice", 100)); err != nil {
		t.Fatal(err)
	}

	// alice's head has moved on; an entry built on the genesis hash is stale.
	err := rawPost(pool, rawTxID,
		rawEntry{"alice", -10, zeroHash, hashA},
		rawEntry{"world", 10, zeroHash, hashB},
	)
	if pgCode(err) != "TL001" {
		t.Fatalf("want TL001 (chain), got %v", err)
	}
}

func TestDatabaseRejectsNegativeBalance(t *testing.T) {
	s, pool := setup(t)
	mustAccount(t, s, "alice", false)

	_, err := pool.Exec(ctx, `UPDATE accounts SET balance = -1 WHERE id = 'alice'`)
	if pgCode(err) != "23514" {
		t.Fatalf("want check violation 23514, got %v", err)
	}
}

func TestDatabaseRejectsDirectProjectionChanges(t *testing.T) {
	s, pool := setup(t)
	mustAccount(t, s, "world", true)
	mustAccount(t, s, "alice", false)
	if _, err := s.Post(ctx, transfer("initial", "world", "alice", 100)); err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct{ name, query string }{
		{"positive update", `UPDATE accounts SET balance = 999 WHERE id = 'alice'`},
		{"head update", `UPDATE accounts SET chain_head = decode(repeat('ab', 32), 'hex') WHERE id = 'alice'`},
		{"prefunded account", `INSERT INTO accounts (id, currency, balance) VALUES ('claire', 'USD', 10)`},
		{"preseeded head", `INSERT INTO accounts (id, currency, chain_head)
			VALUES ('claire', 'USD', decode(repeat('ab', 32), 'hex'))`},
	} {
		t.Run(test.name, func(t *testing.T) {
			if _, err := pool.Exec(ctx, test.query); pgCode(err) != "TL004" {
				t.Fatalf("want TL004, got %v", err)
			}
		})
	}
	if _, err := s.Post(ctx, transfer("next", "world", "alice", 15)); err != nil {
		t.Fatal(err)
	}
	if got := balance(t, s, "alice"); got != 115 {
		t.Fatalf("want unchanged history plus 15, got %d", got)
	}
	mustVerify(t, s)
}

func TestDatabaseRejectsCurrencyMismatch(t *testing.T) {
	s, pool := setup(t)
	if _, err := s.CreateAccount(ctx, "euro", "EUR", true); err != nil {
		t.Fatal(err)
	}
	mustAccount(t, s, "usd", true)

	err := rawPost(pool, rawTxID,
		rawEntry{"euro", 5, zeroHash, hashA}, // entry says USD, account is EUR
		rawEntry{"usd", -5, zeroHash, hashB},
	)
	if pgCode(err) != "23503" {
		t.Fatalf("want foreign key violation 23503, got %v", err)
	}
}

func TestLedgerIsAppendOnly(t *testing.T) {
	s, pool := setup(t)
	mustAccount(t, s, "world", true)
	mustAccount(t, s, "alice", false)
	if _, err := s.Post(ctx, transfer("k1", "world", "alice", 100)); err != nil {
		t.Fatal(err)
	}

	for name, stmt := range map[string]string{
		"update entries":      `UPDATE entries SET amount = 1`,
		"delete entries":      `DELETE FROM entries`,
		"truncate entries":    `TRUNCATE entries`,
		"update transactions": `UPDATE transactions SET description = 'x'`,
		"delete transactions": `DELETE FROM transactions`,
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := pool.Exec(ctx, stmt); pgCode(err) != "TL003" {
				t.Fatalf("want TL003, got %v", err)
			}
		})
	}
	mustVerify(t, s)
}

// tamper edits history the way a database administrator could, by switching
// the append-only trigger off first.
func tamper(t *testing.T, pool *pgxpool.Pool, stmts ...string) {
	t.Helper()
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	all := append([]string{
		`ALTER TABLE entries DISABLE TRIGGER entries_append_only`,
		`ALTER TABLE accounts DISABLE TRIGGER accounts_projection`,
	}, stmts...)
	all = append(all, `ALTER TABLE accounts ENABLE TRIGGER accounts_projection`,
		`ALTER TABLE entries ENABLE TRIGGER entries_append_only`)
	for _, q := range all {
		if _, err := tx.Exec(ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
}

func TestVerifyDetectsTampering(t *testing.T) {
	tests := []struct {
		name string
		sql  string
		want string
	}{
		{
			"edited amount",
			`UPDATE entries SET amount = 99 WHERE account_id = 'alice' AND amount = 100`,
			ledger.KindHashMismatch,
		},
		{
			"deleted newest entry",
			`DELETE FROM entries WHERE account_id = 'alice' AND amount = -20`,
			ledger.KindHeadMismatch,
		},
		{
			"deleted middle entry",
			`DELETE FROM entries WHERE account_id = 'alice' AND amount = -30`,
			ledger.KindChainBreak,
		},
		{
			"edited balance",
			`UPDATE accounts SET balance = balance + 1 WHERE id = 'bob'`,
			ledger.KindBalance,
		},
		{
			"forged chain head",
			`UPDATE accounts SET chain_head = decode(repeat('ab', 32), 'hex') WHERE id = 'bob'`,
			ledger.KindHeadMismatch,
		},
		{
			"unbalanced edit",
			`UPDATE entries SET amount = -31 WHERE account_id = 'alice' AND amount = -30`,
			ledger.KindZeroSum,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			s, pool := setup(t)
			mustAccount(t, s, "world", true)
			mustAccount(t, s, "alice", false)
			mustAccount(t, s, "bob", false)
			for _, r := range []ledger.Request{
				transfer("k1", "world", "alice", 100),
				transfer("k2", "alice", "bob", 30),
				transfer("k3", "alice", "bob", 20),
			} {
				if _, err := s.Post(ctx, r); err != nil {
					t.Fatal(err)
				}
			}
			mustVerify(t, s) // clean before the tamper

			tamper(t, pool, tc.sql)

			rep, err := s.Verify(ctx)
			if err != nil {
				t.Fatal(err)
			}
			for _, v := range rep.Violations {
				if v.Kind == tc.want {
					return
				}
			}
			t.Fatalf("want a %q violation, got %+v", tc.want, rep.Violations)
		})
	}
}

func TestVerifyReportsHeadsForAnchoring(t *testing.T) {
	s, _ := setup(t)
	mustAccount(t, s, "world", true)
	mustAccount(t, s, "alice", false)
	if _, err := s.Post(ctx, transfer("k1", "world", "alice", 100)); err != nil {
		t.Fatal(err)
	}

	rep, err := s.Verify(ctx)
	if err != nil {
		t.Fatal(err)
	}
	acc, _ := s.Account(ctx, "alice")
	if rep.Heads["alice"] != acc.ChainHead || len(rep.Heads["alice"]) != 64 {
		t.Fatalf("heads should list each account's chain head, got %v", rep.Heads)
	}
	if rep.Accounts != 2 || rep.Transactions != 1 || rep.Entries != 2 {
		t.Fatalf("unexpected counts: %+v", rep)
	}
}

func TestAccountIdentityIsFixed(t *testing.T) {
	s, pool := setup(t)
	mustAccount(t, s, "alice", false)

	for name, stmt := range map[string]string{
		"allow_negative": `UPDATE accounts SET allow_negative = true WHERE id = 'alice'`,
		"currency":       `UPDATE accounts SET currency = 'EUR' WHERE id = 'alice'`,
		"id":             `UPDATE accounts SET id = 'mallory' WHERE id = 'alice'`,
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := pool.Exec(ctx, stmt); pgCode(err) != "TL003" {
				t.Fatalf("want TL003, got %v", err)
			}
		})
	}
}

// Bytes Postgres cannot store used to reach the database and come back as a
// 500, which a retrying client would repeat forever. They are plain bad input.
func TestBytesPostgresCannotStoreAreRejectedAsInvalid(t *testing.T) {
	s, _ := setup(t)
	mustAccount(t, s, "world", true)
	mustAccount(t, s, "alice", false)

	if _, err := s.CreateAccount(ctx, "a\x00b", "USD", false); !errors.Is(err, ledger.ErrInvalid) {
		t.Errorf("create with NUL id: got %v", err)
	}
	if _, err := s.Account(ctx, "a\xffb"); !errors.Is(err, ledger.ErrAccountNotFound) {
		t.Errorf("lookup with bad UTF-8 id: got %v", err)
	}
	if _, err := s.Entries(ctx, "a\x00b", 0, 10); !errors.Is(err, ledger.ErrAccountNotFound) {
		t.Errorf("entries with NUL id: got %v", err)
	}
	req := transfer("k\x00", "world", "alice", 5)
	if _, err := s.Post(ctx, req); !errors.Is(err, ledger.ErrInvalid) {
		t.Errorf("post with NUL key: got %v", err)
	}
	req = transfer("k", "world", "alice", 5)
	req.Description = "x\x00y"
	if _, err := s.Post(ctx, req); !errors.Is(err, ledger.ErrInvalid) {
		t.Errorf("post with NUL description: got %v", err)
	}
}
