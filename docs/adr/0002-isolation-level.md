# 0002: READ COMMITTED with ordered row locks, not SERIALIZABLE

Status: accepted. Changes the original plan, which assumed SERIALIZABLE.

## Context

Concurrent transfers touching the same account must not lose updates, overdraw
it, or fork its hash chain. Postgres offers two ways to get that:

- `SERIALIZABLE` isolation: write the code naively, let Postgres abort
  transactions that could have produced a non-serializable result, retry them.
- `READ COMMITTED` plus explicit locks: lock the accounts a transaction touches
  with `SELECT ... FOR UPDATE`, always in the same order, so each transaction
  sees the latest committed state of what it locks and deadlock is impossible.

## Experiment

The same code path runs at both levels (`ledger.WithIsolation`). 16 goroutines
post `-1` / `+1` transfers between random pairs out of N accounts. The whole
test suite, including the concurrency and property tests, also passes at both
levels (`make test-serializable`).

Median of 5 runs, 3 seconds each (`bench/results/2026-10-29-windows.txt`,
hardware in `bench/README.md`):

| Accounts | READ COMMITTED | SERIALIZABLE | SERIALIZABLE retries per transfer |
|---|---|---|---|
| 2 | 1.61 ms (about 620/s) | 1.24 ms (about 810/s) | 0.69 |
| 10 | 564 us (about 1,770/s) | 1.15 ms (about 870/s) | 1.34 |
| 100 | 231 us (about 4,330/s) | 843 us (about 1,190/s) | 1.05 |
| 1000 | 213 us (about 4,700/s) | 811 us (about 1,230/s) | 1.01 |

READ COMMITTED needed zero retries in every configuration.

## What the numbers say

- SERIALIZABLE retries about once per transfer **even with 1000 accounts**,
  where real conflicts are rare. Postgres tracks reads with predicate locks on
  index pages, and unrelated transfers share pages, so it aborts transactions
  that never conflicted in fact. Every abort repeats the whole transaction.
  (This explanation fits the numbers but I did not verify it by inspecting
  `pg_locks`.)
- Our correctness does not depend on serializability. Row locks already
  protect the three things that matter (balance, chain head, overdraft check),
  the idempotency key is protected by a unique index, and zero-sum is local to
  one transaction.
- At 2 hot accounts READ COMMITTED is about 30% slower. Transfers queue on the
  row locks and each holds them through commit. SERIALIZABLE fails fast and
  lets other work proceed. A workload that really is two accounts wide is
  limited to roughly one commit latency per transfer either way.

## Decision

Default to READ COMMITTED with accounts locked in id order. Keep
`WithIsolation(pgx.Serializable)` and run the suite against it in CI, so the
alternative stays honest and a future change to the locking cannot silently
depend on one level.

## Consequences

- Locking order is now load-bearing. `lockAccounts` takes every lock in one
  `SELECT ... ORDER BY id FOR UPDATE`, so all transfers acquire locks in id
  order whatever order their legs are in. Dropping the `ORDER BY` would allow
  deadlocks. `TestOppositeTransfersNeverDeadlock` runs A-to-B and B-to-A
  transfers against each other and requires zero retries.
- A hot account caps throughput near `1 / commit latency`. Batching or sharding
  a hot account is out of scope (README, known limitations).
- Numbers are from one laptop running Postgres natively on Windows. They show
  the shape, not the rate to expect in production.
