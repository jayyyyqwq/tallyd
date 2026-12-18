# 0005: Integer minor units, one currency per transaction

Status: accepted

## Decision

- Amounts are `int64` minor units (cents). No floats, no decimals.
- A transaction has one currency. Accounts have one currency. The schema's
  composite foreign keys make a mismatch impossible, not just unlikely.
- A request cannot name the same account twice. Merging legs would be easy,
  but a request that debits and credits one account in the same transaction
  is almost certainly a client bug, so it is rejected.
- Sums are checked with overflow detection. Two large amounts that wrap to
  zero would otherwise pass the zero-sum check
  (`TestValidateRejectsOverflowThatWrapsToZero`).

## Consequences

- Foreign exchange needs a model of its own: two transactions linked through
  a clearing account per currency pair. Out of scope.
- A balance beyond `int64` is rejected by the database (SQLSTATE `22003`),
  mapped to `invalid_request`. There is no automated test for that path.
