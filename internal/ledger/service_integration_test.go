package ledger_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/jayyyyqwq/tallyd/internal/ledger"
	"github.com/jayyyyqwq/tallyd/internal/testdb"
)

var ctx = context.Background()

func setup(t *testing.T) (*ledger.Service, *pgxpool.Pool) {
	t.Helper()
	pool := testdb.New(t)
	return ledger.NewService(pool, ledger.WithIsolation(isolationUnderTest())), pool
}

// isolationUnderTest lets CI run the whole suite at both isolation levels:
// TALLYD_TEST_ISOLATION=serializable, otherwise read committed.
func isolationUnderTest() pgx.TxIsoLevel {
	if os.Getenv("TALLYD_TEST_ISOLATION") == "serializable" {
		return pgx.Serializable
	}
	return pgx.ReadCommitted
}

func mustAccount(t tester, s *ledger.Service, id string, allowNegative bool) {
	t.Helper()
	if _, err := s.CreateAccount(ctx, id, "USD", allowNegative); err != nil {
		t.Fatalf("create %s: %v", id, err)
	}
}

func transfer(key, from, to string, amount int64) ledger.Request {
	return ledger.Request{
		IdempotencyKey: key,
		Currency:       "USD",
		Legs:           []ledger.Leg{{AccountID: from, Amount: -amount}, {AccountID: to, Amount: amount}},
	}
}

func balance(t tester, s *ledger.Service, id string) int64 {
	t.Helper()
	a, err := s.Account(ctx, id)
	if err != nil {
		t.Fatalf("account %s: %v", id, err)
	}
	return a.Balance
}

func count(t *testing.T, pool *pgxpool.Pool, table string) int {
	t.Helper()
	var n int
	if err := pool.QueryRow(ctx, "SELECT count(*) FROM "+table).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func mustVerify(t tester, s *ledger.Service) {
	t.Helper()
	rep, err := s.Verify(ctx)
	if err != nil {
		t.Fatalf("verify: %v", err)
	}
	if !rep.OK() {
		t.Fatalf("verify found violations: %+v", rep.Violations)
	}
}

// postRetrying behaves like a well-behaved client: on a 503-style ErrBusy it
// retries with the same idempotency key.
func postRetrying(s *ledger.Service, req ledger.Request) (ledger.Result, error) {
	for i := 0; i < 50; i++ {
		res, err := s.Post(ctx, req)
		if !errors.Is(err, ledger.ErrBusy) {
			return res, err
		}
	}
	return ledger.Result{}, ledger.ErrBusy
}

func TestPostMovesMoney(t *testing.T) {
	s, _ := setup(t)
	mustAccount(t, s, "world", true)
	mustAccount(t, s, "alice", false)
	mustAccount(t, s, "bob", false)

	for i, r := range []ledger.Request{
		transfer("k1", "world", "alice", 1000),
		transfer("k2", "alice", "bob", 300),
	} {
		if _, err := s.Post(ctx, r); err != nil {
			t.Fatalf("post %d: %v", i, err)
		}
	}

	want := map[string]int64{"world": -1000, "alice": 700, "bob": 300}
	for id, w := range want {
		if got := balance(t, s, id); got != w {
			t.Errorf("%s: want %d, got %d", id, w, got)
		}
	}
	mustVerify(t, s)
}

func TestReplayWritesNothingNew(t *testing.T) {
	s, pool := setup(t)
	mustAccount(t, s, "world", true)
	mustAccount(t, s, "alice", false)

	first, err := s.Post(ctx, transfer("k1", "world", "alice", 500))
	if err != nil {
		t.Fatal(err)
	}
	second, err := s.Post(ctx, transfer("k1", "world", "alice", 500))
	if err != nil {
		t.Fatal(err)
	}

	if first.Replayed || !second.Replayed {
		t.Fatalf("replayed flags: first=%v second=%v", first.Replayed, second.Replayed)
	}
	if first.TransactionID != second.TransactionID {
		t.Fatal("a replay must return the original transaction")
	}
	if len(second.Entries) != 2 {
		t.Fatalf("replay should include the original entries, got %d", len(second.Entries))
	}
	if got := balance(t, s, "alice"); got != 500 {
		t.Fatalf("balance applied twice: %d", got)
	}
	if n := count(t, pool, "transactions"); n != 1 {
		t.Fatalf("want 1 transaction, got %d", n)
	}
}

func TestReusedKeyWithDifferentPayloadIsRejected(t *testing.T) {
	s, _ := setup(t)
	mustAccount(t, s, "world", true)
	mustAccount(t, s, "alice", false)

	if _, err := s.Post(ctx, transfer("k1", "world", "alice", 500)); err != nil {
		t.Fatal(err)
	}
	_, err := s.Post(ctx, transfer("k1", "world", "alice", 501))
	if !errors.Is(err, ledger.ErrKeyReuse) {
		t.Fatalf("want ErrKeyReuse, got %v", err)
	}
	if got := balance(t, s, "alice"); got != 500 {
		t.Fatalf("balance changed by a rejected request: %d", got)
	}
}

func TestConcurrentRequestsWithOneKeyCommitOnce(t *testing.T) {
	s, pool := setup(t)
	mustAccount(t, s, "world", true)
	mustAccount(t, s, "alice", false)

	const callers = 25
	var fresh atomic.Int32
	var wg sync.WaitGroup
	errs := make(chan error, callers)
	for i := 0; i < callers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			res, err := postRetrying(s, transfer("same-key", "world", "alice", 100))
			if err != nil {
				errs <- err
				return
			}
			if !res.Replayed {
				fresh.Add(1)
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("post: %v", err)
	}

	if fresh.Load() != 1 {
		t.Fatalf("exactly one caller should create the transaction, %d did", fresh.Load())
	}
	if n := count(t, pool, "transactions"); n != 1 {
		t.Fatalf("want 1 transaction, got %d", n)
	}
	if got := balance(t, s, "alice"); got != 100 {
		t.Fatalf("want 100, got %d", got)
	}
}

func TestInsufficientFundsChangesNothing(t *testing.T) {
	s, pool := setup(t)
	mustAccount(t, s, "world", true)
	mustAccount(t, s, "alice", false)
	mustAccount(t, s, "bob", false)
	if _, err := s.Post(ctx, transfer("seed", "world", "alice", 100)); err != nil {
		t.Fatal(err)
	}

	_, err := s.Post(ctx, transfer("too-much", "alice", "bob", 101))
	if !errors.Is(err, ledger.ErrInsufficientFunds) {
		t.Fatalf("want ErrInsufficientFunds, got %v", err)
	}
	if balance(t, s, "alice") != 100 || balance(t, s, "bob") != 0 {
		t.Fatal("a rejected transfer must not move money")
	}
	if n := count(t, pool, "transactions"); n != 1 {
		t.Fatalf("rejected transfer left a transaction behind: %d", n)
	}
}

func TestNoOverdraftUnderConcurrency(t *testing.T) {
	s, _ := setup(t)
	mustAccount(t, s, "world", true)
	mustAccount(t, s, "alice", false)
	mustAccount(t, s, "bob", false)
	if _, err := s.Post(ctx, transfer("seed", "world", "alice", 1000)); err != nil {
		t.Fatal(err)
	}

	const attempts, amount = 200, 10
	var ok, refused atomic.Int32
	var wg sync.WaitGroup
	for i := 0; i < attempts; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_, err := postRetrying(s, transfer(fmt.Sprintf("pay-%d", i), "alice", "bob", amount))
			switch {
			case err == nil:
				ok.Add(1)
			case errors.Is(err, ledger.ErrInsufficientFunds):
				refused.Add(1)
			default:
				t.Errorf("unexpected error: %v", err)
			}
		}(i)
	}
	wg.Wait()

	if ok.Load() != 100 || refused.Load() != 100 {
		t.Fatalf("1000 funds / 10 each: want 100 ok and 100 refused, got %d and %d", ok.Load(), refused.Load())
	}
	if a, b := balance(t, s, "alice"), balance(t, s, "bob"); a != 0 || b != 1000 {
		t.Fatalf("want alice 0 and bob 1000, got %d and %d", a, b)
	}
	mustVerify(t, s)
}

func TestAccountsAndInputErrors(t *testing.T) {
	s, _ := setup(t)
	mustAccount(t, s, "world", true)
	mustAccount(t, s, "alice", false)
	if _, err := s.CreateAccount(ctx, "EURO", "EUR", false); err != nil {
		t.Fatal(err)
	}

	if _, err := s.CreateAccount(ctx, "alice", "USD", false); !errors.Is(err, ledger.ErrAccountExists) {
		t.Errorf("duplicate account: got %v", err)
	}
	if _, err := s.Account(ctx, "ghost"); !errors.Is(err, ledger.ErrAccountNotFound) {
		t.Errorf("missing account: got %v", err)
	}
	if _, err := s.Post(ctx, transfer("k1", "world", "ghost", 5)); !errors.Is(err, ledger.ErrAccountNotFound) {
		t.Errorf("transfer to missing account: got %v", err)
	}
	if _, err := s.Post(ctx, transfer("k2", "world", "EURO", 5)); !errors.Is(err, ledger.ErrInvalid) {
		t.Errorf("currency mismatch: got %v", err)
	}
	if got := balance(t, s, "world"); got != 0 {
		t.Errorf("failed transfers moved money: %d", got)
	}
}

func TestEntriesPagination(t *testing.T) {
	s, _ := setup(t)
	mustAccount(t, s, "world", true)
	mustAccount(t, s, "alice", false)
	for i := 0; i < 5; i++ {
		if _, err := s.Post(ctx, transfer(fmt.Sprintf("k%d", i), "world", "alice", 1)); err != nil {
			t.Fatal(err)
		}
	}

	page1, err := s.Entries(ctx, "alice", 0, 2)
	if err != nil || len(page1) != 2 {
		t.Fatalf("page 1: %v, %d entries", err, len(page1))
	}
	page2, err := s.Entries(ctx, "alice", page1[1].ID, 10)
	if err != nil || len(page2) != 3 {
		t.Fatalf("page 2: %v, %d entries", err, len(page2))
	}
	if page2[0].ID <= page1[1].ID {
		t.Fatal("pages overlap")
	}
	if _, err := s.Entries(ctx, "ghost", 0, 10); !errors.Is(err, ledger.ErrAccountNotFound) {
		t.Fatalf("want ErrAccountNotFound, got %v", err)
	}
}

// Transfers that name the same accounts in opposite order are the classic
// deadlock recipe. Accounts are locked in id order, so they must never
// deadlock or even retry (at READ COMMITTED, the default).
func TestOppositeTransfersNeverDeadlock(t *testing.T) {
	if isolationUnderTest() != pgx.ReadCommitted {
		t.Skip("serializable retries for unrelated reasons, see docs/adr/0002")
	}
	s, _ := setup(t)
	for _, id := range []string{"a", "b", "c"} {
		mustAccount(t, s, id, true)
	}

	const rounds = 150
	var wg sync.WaitGroup
	for i := 0; i < rounds; i++ {
		wg.Add(3)
		go func() { defer wg.Done(); post(t, s, fmt.Sprintf("ab-%d", i), "a", "b") }()
		go func() { defer wg.Done(); post(t, s, fmt.Sprintf("ba-%d", i), "b", "a") }()
		go func() { defer wg.Done(); post(t, s, fmt.Sprintf("bc-%d", i), "c", "b") }()
	}
	wg.Wait()

	if r := s.Retries(); r != 0 {
		t.Fatalf("want no retries, got %d (deadlock or lock-order bug)", r)
	}
	mustVerify(t, s)
}

func post(t *testing.T, s *ledger.Service, key, from, to string) {
	if _, err := s.Post(ctx, transfer(key, from, to, 1)); err != nil {
		t.Errorf("%s: %v", key, err)
	}
}
