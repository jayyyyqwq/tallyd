<h1 align="center">tallyd</h1>

<p align="center">
  A double-entry ledger over HTTP, in Go and Postgres.<br>
  PostgreSQL enforces balanced postings, overdraft rules, and journal-derived balances.
</p>

<p align="center">
  <img alt="go" src="https://img.shields.io/badge/go-1.25%2B-00ADD8">
  <img alt="postgres" src="https://img.shields.io/badge/postgres-14%2B-4169E1">
  <img alt="license" src="https://img.shields.io/badge/license-MIT-blue">
</p>

---

## What it guarantees

| Guarantee | Enforced by | Shown by |
|---|---|---|
| Every transaction sums to zero | deferred constraint trigger, at commit | `TestDatabaseRejectsUnbalancedTransaction` |
| A normal account never goes below zero, under concurrency | `CHECK` constraint plus row locks | `TestNoOverdraftUnderConcurrency` |
| A balance and audit head change through journal entries | Account projection trigger | `TestDatabaseRejectsDirectProjectionChanges` and `TestUpgradePreservesExistingLedger` |
| A retried request applies once, even if the server dies mid-request | unique idempotency key plus payload fingerprint | `TestKillingTheServerNeverLosesOrDuplicatesATransfer` |
| History cannot be edited or deleted; an account's currency and overdraft setting never change | append-only and identity triggers | `TestLedgerIsAppendOnly`, `TestAccountIdentityIsFixed` |
| Tampering is detectable afterwards | per-account SHA-256 hash chain | `TestVerifyDetectsTampering` |

The database tests exercise the schema directly. The service and crash tests
exercise concurrent transfers and replay through the normal API.

## How a transfer works

```mermaid
flowchart TD
    A[POST /transfers<br/>Idempotency-Key header] --> B{Valid?<br/>legs sum to zero,<br/>no overflow}
    B -- no --> X1[400]
    B -- yes --> C[BEGIN]
    C --> D{Key seen before?}
    D -- same payload --> R[200 + original result<br/>Idempotent-Replayed: true]
    D -- different payload --> X2[422 key reuse]
    D -- no --> E[Lock accounts<br/>in id order]
    E --> F[Insert transaction<br/>and entries,<br/>each with the next hash]
    F --> G[COMMIT]
    G --> H{Database checks<br/>zero-sum, no overdraft,<br/>chain extends}
    H -- fails --> X3[422 / rolled back]
    H -- passes --> OK[201]
```

## Run it

For the full container demo, run `docker compose up -d --build --wait` and
use the HTTP commands below. For Go development with only PostgreSQL in
Docker, use the scripts.

```bash
./scripts/setup.sh
docker compose up -d --wait postgres
./scripts/run.sh
```

`run.sh` vets, runs the tests against the database in `.env`, then serves on
`:8080`. Without Docker, point `DATABASE_URL` in `.env` at any Postgres 14 or
newer.

```bash
curl -s -X POST localhost:8080/accounts -d '{"id":"world","currency":"USD","allow_negative":true}'
curl -s -X POST localhost:8080/accounts -d '{"id":"alice","currency":"USD"}'
curl -s -X POST localhost:8080/accounts -d '{"id":"bob","currency":"USD"}'

curl -s -X POST localhost:8080/transfers \
  -H 'Idempotency-Key: topup-1' \
  -d '{"currency":"USD","description":"top up","legs":[{"account_id":"world","amount":-5000},{"account_id":"alice","amount":5000}]}'

curl -s -X POST localhost:8080/transfers \
  -H 'Idempotency-Key: rent-1' \
  -d '{"currency":"USD","description":"rent","legs":[{"account_id":"alice","amount":-1200},{"account_id":"bob","amount":1200}]}'

curl -s localhost:8080/accounts/alice
curl -s 'localhost:8080/accounts/alice/entries?limit=10'
```

Amounts are integer minor units (cents). A positive leg raises a balance, a
negative leg lowers it, and the legs must sum to zero. Money enters through an
account that may go negative (`world` above), so the sum of all balances is
always zero.

Send the same `Idempotency-Key` again and you get the original result back
with `Idempotent-Replayed: true`. Reuse a key with a different body and you
get `422 idempotency_key_reuse`.

| Endpoint | |
|---|---|
| `POST /accounts` | `{id, currency, allow_negative}` |
| `GET /accounts/{id}` | balance and chain head |
| `GET /accounts/{id}/entries?after=&limit=` | entries, oldest first, `next_after` to page |
| `POST /transfers` | needs the `Idempotency-Key` header |
| `GET /healthz` | |

## Check the ledger

```bash
go run ./cmd/tallyd verify
```

Reads one snapshot and re-checks every invariant from stored data alone:
hash chains, balances against entries, zero-sum, overdrafts. Prints a JSON
report, including every account's chain head, and exits 1 on any violation.
It does not block writers, and it reads every entry, so on a large ledger run
it off-peak.

## Evidence

- **Crash test.** `internal/e2e` builds the real binary, sends 1,500 transfers
  from 8 clients and kills the server with no warning every 60 to 160 ms. In a
  run that is about 50 kills, and a dozen retries answered from the idempotency
  record because the process died after commit and before replying. Every key
  must end up committed exactly once and `verify` must come back clean.
- **Property test.** Random transfers across 2 to 5 accounts from many
  goroutines (100 generated cases): money is conserved, no normal account is
  overdrawn, entry counts match, `verify` is clean.
- **Mutation check.** Removing the chain check or the overdraft constraint from
  the schema makes the tests fail; both were tried.
- **Benchmarks.** The Linux release run compares two hot accounts and 1,000 accounts
  at both isolation levels. Windows results from the initial release are kept for
  context. [Method and measured results](bench/README.md).
- **Decisions.** [`docs/adr/`](docs/adr/) has five records. ADR 0002 changes
  the original plan: SERIALIZABLE retried about once per transfer even when
  accounts rarely met, so the default is READ COMMITTED with ordered row locks,
  4x faster at 1000 accounts. The suite runs at both levels.
- **Failure modes.** [`docs/failure-modes.md`](docs/failure-modes.md) lists
  what breaks, what happens, and which test shows it, including what is not
  tested.

## Known limitations

- **No authentication or tenants.** Put it behind something that authenticates.
- **The hash chain proves consistency, not origin.** Someone who can rewrite a
  whole chain and its head together is not detected unless the heads were
  published elsewhere first. `verify` prints them for that.
- **Use the ledger service for posting.** The projection trigger guards ordinary
  SQL writes in the shipped schema. Owners who can change schema triggers can
  bypass it, and cryptographic verification is done by `tallyd verify`.
  Run `verify` after an upgrade to check the ledger already on disk.
- **The hash chain covers id, account, currency and amount only.** Edits to
  descriptions, timestamps or idempotency keys are not detected by `verify`.
- **A hot account is a throughput ceiling.** Transfers touching one account
  queue on its row lock, so that account is limited to roughly one commit
  latency per transfer.
- **Idempotency keys never expire.** The table grows with the ledger.
- **One currency per transaction, no FX, no holds or reversals.** Correct a
  mistake with a new, opposite transaction.
- **Benchmarks share one laptop.** The Linux run uses separate Go and PostgreSQL
  containers on the same host with capped CPU usage.
- **Not tested:** database unreachable, balance overflow, and the service-level
  `503 busy` path.

## When to use something else

For very high throughput or a full financial-accounts model, look at
TigerBeetle or Formance Ledger. This project is a small, readable core with its
guarantees written down and tested, not a replacement for either.

## Layout

```
cmd/tallyd/            serve, migrate, verify
internal/audit/        the hash chain (pure functions)
internal/ledger/       request validation, Post, Verify
internal/db/           pool, embedded migrations
internal/api/          HTTP handlers
internal/e2e/          kills the real binary mid-load
internal/testdb/       a fresh schema per test
bench/                 benchmarks, method and recorded results
docs/                  ADRs and the failure-mode table
```

[MIT licence](LICENSE)
