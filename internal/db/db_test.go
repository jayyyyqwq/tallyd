package db_test

import (
	"context"
	"os"
	"sync"
	"testing"

	"github.com/jayyyyqwq/tallyd/internal/db"
	"github.com/jayyyyqwq/tallyd/internal/ledger"
	"github.com/jayyyyqwq/tallyd/internal/testdb"
)

func TestMigrateIsIdempotentAndSafeToRaceOn(t *testing.T) {
	pool := testdb.New(t) // already migrated once
	ctx := context.Background()

	var wg sync.WaitGroup
	errs := make(chan error, 6)
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs <- db.Migrate(ctx, pool)
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("concurrent migrate: %v", err)
		}
	}

	var n int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM schema_migrations`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 2 {
		t.Fatalf("want 2 recorded migrations, got %d", n)
	}
}

func TestUpgradePreservesExistingLedger(t *testing.T) {
	ctx := t.Context()
	pool := testdb.NewUnmigrated(t)
	initial, err := os.ReadFile("migrations/0001_init.sql")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, string(initial)); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `CREATE TABLE schema_migrations (
		name text PRIMARY KEY, applied_at timestamptz NOT NULL DEFAULT now());
		INSERT INTO schema_migrations (name) VALUES ('migrations/0001_init.sql')`); err != nil {
		t.Fatal(err)
	}
	service := ledger.NewService(pool)
	if _, err := service.CreateAccount(ctx, "world", "USD", true); err != nil {
		t.Fatal(err)
	}
	if _, err := service.CreateAccount(ctx, "alice", "USD", false); err != nil {
		t.Fatal(err)
	}
	request := ledger.Request{
		IdempotencyKey: "before", Currency: "USD",
		Legs: []ledger.Leg{{AccountID: "world", Amount: -5}, {AccountID: "alice", Amount: 5}},
	}
	if _, err := service.Post(ctx, request); err != nil {
		t.Fatal(err)
	}
	if err := db.Migrate(ctx, pool); err != nil {
		t.Fatal(err)
	}
	if _, err := service.Post(ctx, request); err != nil {
		t.Fatal(err)
	}
	request.IdempotencyKey = "after"
	if _, err := service.Post(ctx, request); err != nil {
		t.Fatal(err)
	}
	alice, err := service.Account(ctx, "alice")
	if err != nil || alice.Balance != 10 {
		t.Fatalf("upgraded balance = %+v, error = %v", alice, err)
	}
	report, err := service.Verify(ctx)
	if err != nil || !report.OK() || report.Transactions != 2 {
		t.Fatalf("upgraded ledger = %+v, error = %v", report, err)
	}
}
