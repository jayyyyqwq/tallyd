package ledger_test

import (
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"

	"pgregory.net/rapid"

	"github.com/jayyyyqwq/tallyd/internal/ledger"
)

// tester is the subset of testing.TB that both *testing.T and *rapid.T provide.
type tester interface {
	Helper()
	Fatalf(format string, args ...any)
}

type op struct {
	from, to int
	amount   int64
}

func opGen(accounts int) *rapid.Generator[op] {
	return rapid.Custom(func(t *rapid.T) op {
		from := rapid.IntRange(0, accounts-1).Draw(t, "from")
		to := rapid.IntRange(0, accounts-2).Draw(t, "to")
		if to >= from {
			to++ // never the same account
		}
		return op{from, to, rapid.Int64Range(1, 400).Draw(t, "amount")}
	})
}

// TestRandomConcurrentTransfersKeepTheInvariants throws random transfers at
// a handful of accounts from many goroutines at once, then checks what must
// hold no matter how the requests interleaved.
func TestRandomConcurrentTransfersKeepTheInvariants(t *testing.T) {
	s, pool := setup(t)
	mustAccount(t, s, "world", true)

	const seed = 300
	var round atomic.Int64

	rapid.Check(t, func(rt *rapid.T) {
		r := round.Add(1)
		n := rapid.IntRange(2, 5).Draw(rt, "accounts")
		ops := rapid.SliceOfN(opGen(n), 1, 40).Draw(rt, "ops")

		names := make([]string, n)
		for i := range names {
			names[i] = fmt.Sprintf("r%d-a%d", r, i)
			// Account 0 may go negative; the others must never.
			mustAccount(rt, s, names[i], i == 0)
			if _, err := s.Post(ctx, transfer(names[i]+"-seed", "world", names[i], seed)); err != nil {
				rt.Fatalf("seed %s: %v", names[i], err)
			}
		}

		var wg sync.WaitGroup
		var applied atomic.Int64
		failures := make(chan error, len(ops))
		for i, o := range ops {
			wg.Add(1)
			go func() {
				defer wg.Done()
				_, err := postRetrying(s, transfer(fmt.Sprintf("r%d-op%d", r, i), names[o.from], names[o.to], o.amount))
				switch {
				case err == nil:
					applied.Add(1)
				case errors.Is(err, ledger.ErrInsufficientFunds):
				default:
					failures <- err
				}
			}()
		}
		wg.Wait()
		close(failures)
		for err := range failures {
			rt.Fatalf("unexpected error: %v", err)
		}

		// 1. Transfers only move money around, so this group still holds what it was seeded with.
		var total, entries int64
		for i, name := range names {
			b := balance(rt, s, name)
			if i != 0 && b < 0 {
				rt.Fatalf("%s overdrawn: %d", name, b)
			}
			total += b
		}
		if total != int64(n)*seed {
			rt.Fatalf("money not conserved: group holds %d, was seeded with %d", total, int64(n)*seed)
		}

		// 2. Entries on this group's accounts: one per seed (the other half is on
		// world) and two per applied transfer. Refused transfers wrote nothing.
		err := pool.QueryRow(ctx, `SELECT count(*) FROM entries WHERE account_id LIKE $1`, fmt.Sprintf("r%d-%%", r)).Scan(&entries)
		if err != nil {
			rt.Fatalf("count: %v", err)
		}
		if want := int64(n) + 2*applied.Load(); entries != want {
			rt.Fatalf("want %d entries, got %d", want, entries)
		}

		// 3. The whole ledger still sums to zero and every chain is intact.
		mustVerify(rt, s)
		if g := balance(rt, s, "world"); g > 0 {
			rt.Fatalf("world account should only ever pay out, has %d", g)
		}
	})
}
