# 0003: Hash chain per account, not one global chain

Status: accepted

## Context

The ledger should make after-the-fact tampering detectable: editing an old
amount, deleting an entry, or adding one out of band.

## Options

1. **No chain.** Rely on append-only triggers. A superuser can disable them.
2. **One global chain.** Every entry hashes the previous entry in the whole
   ledger. Simple to verify. Every transfer must read and write the same head,
   so the whole ledger serialises on one row.
3. **One chain per account.** Each entry carries the hash of the previous entry
   on the same account. A transfer already locks its accounts, so the chain
   head lives on the account row that is locked anyway.

## Decision

Option 3. `accounts.chain_head` holds the newest hash. An entry stores its
`prev_hash` and `hash = SHA-256(domain || prev_hash || len-prefixed
transaction, account, currency || amount)`. The insert trigger moves the head
only if `prev_hash` equals it, so the chain cannot fork. `tallyd verify`
recomputes every hash from the stored fields.

Hash computation is a pure function (`internal/audit`), tested separately,
including that field boundaries are part of the encoding.

## What it detects (tested in `TestVerifyDetectsTampering`)

| Tamper | Reported as |
|---|---|
| Edit an amount | `hash_mismatch` |
| Delete the newest entry | `head_mismatch` |
| Delete an entry in the middle | `chain_break` |
| Edit a balance | `balance` |
| Overwrite a chain head | `head_mismatch` |
| Break a transaction's zero-sum | `zero_sum` |

## What it does not cover

The hash commits to the transaction id, account, currency and amount. It does
**not** cover a transaction's description, timestamps, idempotency key or
payload fingerprint, or an entry's `created_at`. Someone who edits those
directly is not caught by `verify`. Rewriting an idempotency key is the one
that matters: a retry of the original key could then apply a second time.
Covering them means a new hash version (the `v1` domain tag allows one) and is
left for later; for now this is a documented gap, found in review.

## What it does not detect

Someone with write access to the database who rewrites an account's whole
chain and its head consistently. The chain proves internal consistency, not
origin. The defence is to publish the heads somewhere the database owner
cannot edit: `tallyd verify` prints every account's head for that purpose.
Doing the publishing is left to the operator.

## Consequences

- No new contention point: chain updates ride on locks the transfer holds.
- Per-account chains say nothing about the order of entries across accounts.
  Transaction ordering across the ledger is only as good as `created_at`.
- Adding a field to the hash would break every existing chain. The `v1`
  domain tag exists so a later version can coexist.
