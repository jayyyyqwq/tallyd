# Failure modes

What breaks, what tallyd does about it, and which test shows it. "Not tested"
means the behaviour is designed but no automated test covers it.

| What goes wrong | What happens | Evidence |
|---|---|---|
| Server killed before a transfer commits | Postgres rolls the transaction back. The client retries with the same key and the transfer applies once. | `internal/e2e` `TestKillingTheServerNeverLosesOrDuplicatesATransfer` |
| Server killed after commit, before the response | The retry finds the key and gets the original result with `200` and `Idempotent-Replayed: true`. | same test (it logs how many requests were answered this way) |
| Two requests with the same key at once | One commits, the other replays it. | `TestConcurrentRequestsWithOneKeyCommitOnce` |
| Same key, different payload | `422 idempotency_key_reuse`, nothing written. | `TestReusedKeyWithDifferentPayloadIsRejected` |
| Many debits race on one balance | Exactly `balance / amount` succeed. The rest get `422 insufficient_funds`. | `TestNoOverdraftUnderConcurrency` |
| Random concurrent transfers across several accounts | Money is conserved, nothing overdrawn, `verify` clean. | `TestRandomConcurrentTransfersKeepTheInvariants` (rapid, 100 cases) |
| Deadlock between transfers over the same accounts | Designed out: accounts lock in id order. | property test above; no test targets the ordering alone |
| Another writer inserts unbalanced entries | Rejected at commit with `TL002`. | `TestDatabaseRejectsUnbalancedTransaction` |
| Another writer builds an entry on a stale chain head | Rejected with `TL001`. | `TestDatabaseRejectsEntriesThatForkTheChain` |
| Another writer sets a negative balance | Rejected by the `CHECK` constraint. | `TestDatabaseRejectsNegativeBalance` |
| Direct SQL changes a balance or chain head, or creates an account with a starting balance or head | Rejected with `TL004`. Journal entries still apply account changes. | `TestDatabaseRejectsDirectProjectionChanges` |
| A running installation upgrades from migration 0001 | Existing entries, balances and replay keys are preserved. The new projection guard applies to subsequent writes. | `TestUpgradePreservesExistingLedger` |
| Currency mismatch between entry and account | Rejected by a foreign key. | `TestDatabaseRejectsCurrencyMismatch` |
| `UPDATE`, `DELETE` or `TRUNCATE` on history | Rejected with `TL003`. | `TestLedgerIsAppendOnly` |
| An administrator disables the triggers and edits data | `tallyd verify` reports it: `hash_mismatch`, `head_mismatch`, `chain_break`, `balance`, `zero_sum`. | `TestVerifyDetectsTampering` |
| An administrator edits a description, timestamp or idempotency key | **Not detected**: the hash chain covers id, account, currency and amount only. See ADR 0003. | design limit, reproduced in review |
| Someone flips an account's `allow_negative` or currency | Rejected with `TL003`. | `TestAccountIdentityIsFixed` |
| A request carries a NUL byte or invalid UTF-8 | `400 invalid_request` (Postgres cannot store them, and a 500 would be retried forever). | `TestBytesPostgresCannotStoreAreRejectedAsInvalid` |
| The client disconnects or the request times out | `503 cancelled`, not logged as a server error. | `TestCancelledRequestIsNotAnInternalError` |
| An administrator rewrites a whole chain and its head consistently | **Not detected**, unless the heads were published elsewhere first. | design limit, see ADR 0003 |
| Amounts overflow `int64` | `400 invalid_request`. | `TestValidateRejectsOverflowThatWrapsToZero` |
| Balance would overflow `int64` | Rejected by Postgres (`22003`), `400`. | Not tested |
| Contention outlasts 10 internal retries | `503 busy` with `Retry-After`. The client retries with the same key. | HTTP mapping tested (`TestBusyAsksClientToRetry`); the service-level path is not exercised |
| One hot account under heavy load | Throughput is bounded by commit latency (about 620 transfers per second on the benchmark machine). | `bench` with 2 accounts, ADR 0002 |
| Database unreachable | Requests fail with `500 internal`. Retrying with the same key is safe. | Not tested |
| Oversized or malformed request body | `413` / `400`, nothing written. | `internal/api` tests |
| Two instances migrate at once | An advisory lock serialises them. | `TestMigrateIsIdempotentAndSafeToRaceOn` |
