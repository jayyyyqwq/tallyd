// Package bench measures Post throughput under different amounts of contention
// and at both isolation levels.
//
// Run (see bench/README.md for the full method):
//
//	TALLYD_TEST_DATABASE_URL=... go test -run '^$' -bench . -benchtime 3s -count 5 ./bench
package bench

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"sync/atomic"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/jayyyyqwq/tallyd/internal/ledger"
	"github.com/jayyyyqwq/tallyd/internal/testdb"
)

// BenchmarkPost posts transfers between random pairs out of a pool of
// accounts. Fewer accounts means more transactions fight over the same rows.
func BenchmarkPost(b *testing.B) {
	levels := []struct {
		name  string
		level pgx.TxIsoLevel
	}{
		{"read-committed", pgx.ReadCommitted},
		{"serializable", pgx.Serializable},
	}
	for _, lv := range levels {
		for _, accounts := range []int{2, 10, 100, 1000} {
			b.Run(fmt.Sprintf("%s/accounts=%d", lv.name, accounts), func(b *testing.B) {
				post(b, lv.level, accounts)
			})
		}
	}
}

func post(b *testing.B, level pgx.TxIsoLevel, accounts int) {
	ctx := context.Background()
	svc := ledger.NewService(testdb.New(b), ledger.WithIsolation(level))
	for i := 0; i < accounts; i++ {
		// Accounts may go negative so that balances never end the run early.
		if _, err := svc.CreateAccount(ctx, fmt.Sprintf("a%d", i), "USD", true); err != nil {
			b.Fatal(err)
		}
	}

	var seq atomic.Int64
	var busy atomic.Int64
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		rng := rand.New(rand.NewPCG(uint64(seq.Add(1)), 7))
		for pb.Next() {
			from := rng.IntN(accounts)
			to := (from + 1 + rng.IntN(accounts-1)) % accounts
			_, err := svc.Post(ctx, ledger.Request{
				IdempotencyKey: fmt.Sprintf("b-%d", seq.Add(1)),
				Currency:       "USD",
				Legs: []ledger.Leg{
					{AccountID: fmt.Sprintf("a%d", from), Amount: -1},
					{AccountID: fmt.Sprintf("a%d", to), Amount: 1},
				},
			})
			if errors.Is(err, ledger.ErrBusy) {
				busy.Add(1) // a real client would retry; count it, do not fail
			} else if err != nil {
				b.Error(err)
				return
			}
		}
	})
	b.StopTimer()
	b.ReportMetric(float64(svc.Retries())/float64(b.N), "retries/op")
	b.ReportMetric(float64(busy.Load())/float64(b.N), "busy/op")
}
