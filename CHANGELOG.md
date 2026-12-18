# Changelog

## Unreleased

- Reject direct SQL edits of account balances and audit heads, plus account inserts
  with preseeded values.
- Verify upgrades from the initial schema with existing transfers and replay keys.
- Refresh the container build and add a Compose health check.
- Update the indirect `golang.org/x/text` dependency to v0.41.0. This addresses
  [GO-2026-6629](https://pkg.go.dev/vuln/GO-2026-6629) and
  [GO-2026-5970](https://pkg.go.dev/vuln/GO-2026-5970).

## 0.1.0

- Double-entry ledger over HTTP: accounts, transfers, balances, entry history.
- Invariants enforced in Postgres: zero-sum transactions, no overdraft,
  append-only history, per-account hash chain.
- Idempotency keys with payload fingerprinting.
- `tallyd verify` re-checks every invariant from stored data.
