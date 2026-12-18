# Contributing

1. `./scripts/setup.sh`
2. Start Postgres: `docker compose up -d --wait postgres`
3. Make the change and add a test next to it.
4. `./scripts/run.sh` runs vet and the tests, then starts the API.
5. Open a pull request. Commit messages use `feat:`, `fix:`, `docs:`,
   `test:`, `refactor:` or `chore:`.

Rules that keep the ledger honest:

- An invariant that Postgres can enforce goes in a migration, with a test that
  bypasses the Go code and proves the database rejects the violation.
- Migrations are append-only. Add `000N_name.sql`, never edit an applied one.
- A change to behaviour that the README claims needs a test or a benchmark in
  the same pull request.
- Architecture decisions go in `docs/adr/`.
