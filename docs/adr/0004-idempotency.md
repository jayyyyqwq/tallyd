# 0004: Idempotency by unique key plus payload fingerprint

Status: accepted

## Context

A client that loses a response cannot know whether its transfer happened.
Retrying must be safe, and the server may die at any point, including between
commit and response.

## Decision

- Every transfer requires an `Idempotency-Key`. It is stored in
  `transactions.idempotency_key` under a unique constraint.
- Each transaction also stores a SHA-256 **fingerprint** of its payload
  (currency, description, legs sorted by account). The key itself is not part
  of it.
- Same key and same fingerprint: return the original transaction with `200`
  and `Idempotent-Replayed: true`. Nothing is written.
- Same key and a different fingerprint: `422 idempotency_key_reuse`. A silent
  replay would tell the client its new request succeeded when it did not.
- Two requests with the same key at once: the unique index lets one commit.
  The other gets a unique violation, which is retried internally and then
  finds the first one's record and replays it.

## Consequences

- Exactly-once effect comes from at-least-once delivery plus this check. It is
  exercised by killing the real server about 50 times per run under load
  (`internal/e2e`): every key committed once, none twice.
- Keys are never expired, so the table grows with the ledger. Expiry would let
  a very old retry apply twice, and for money that is worse than extra rows.
- The key space is global. Per-tenant keys would need the tenant in the unique
  constraint.
