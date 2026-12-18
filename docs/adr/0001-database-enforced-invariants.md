# 0001: Enforce invariants in the database

Status: accepted

## Context

A ledger has a few rules that must never be false: a transaction sums to zero,
a normal account never goes below zero, history is never edited, and an
account's balance equals the sum of its entries. The Go service could check
all of them. The question is whether it should be the only thing that does.

## Options

1. **Check in Go only.** One place for the logic, easy to unit test. Any second
   writer (a script, a migration, a future service, a bug) can break every rule.
2. **Check in Go and in the database.** Go gives friendly errors and avoids
   wasted round trips. The database is the last line of defence.
3. **Database only.** No duplication, but errors arrive as raw SQLSTATE codes
   and validation cost is paid after a round trip.

## Decision

Option 2. Go validates early (`Request.Validate`). The schema repeats every
rule that Postgres can express:

| Rule | Mechanism |
|---|---|
| Transaction sums to zero, has at least two entries | deferred constraint triggers, checked at commit |
| No overdraft on normal accounts | `CHECK (allow_negative OR balance >= 0)` |
| Entry currency matches account and transaction | composite foreign keys |
| Balance and chain head move with every entry | `AFTER INSERT` trigger on `entries` |
| Entry extends the account's chain | the same trigger fails unless `prev_hash` equals the head |
| History is append-only | `BEFORE UPDATE/DELETE/TRUNCATE` triggers raise `TL003` |

Every rule has a test that skips the Go service and talks SQL directly
(`invariants_integration_test.go`), so the guarantee is checked where it lives.

## Consequences

- A bug in the service cannot corrupt the ledger. The worst it can do is get a
  request rejected.
- Custom SQLSTATEs (`TL001` chain, `TL002` zero-sum, `TL003` append-only) are
  part of the schema's interface and are asserted in tests.
- Triggers cost CPU on every insert. The benchmarks include that cost.
- A database superuser can disable triggers. That is what `tallyd verify` and
  the hash chain are for (ADR 0003).
