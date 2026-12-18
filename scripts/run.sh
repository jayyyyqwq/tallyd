#!/usr/bin/env bash
# One command to vet, test and run tallyd against the database in .env.
#
#   ./scripts/run.sh                 # vet, test, then serve on LISTEN_ADDR
#   SKIP_CHECKS=1 ./scripts/run.sh   # skip vet and tests
#   ./scripts/run.sh verify          # re-check every invariant and exit
set -euo pipefail
cd "$(dirname "$0")/.."

if [ -f .env ]; then
  set -a
  # shellcheck disable=SC1091
  . ./.env
  set +a
fi

if [ -z "${DATABASE_URL:-}" ]; then
  echo "DATABASE_URL is not set. Run ./scripts/setup.sh to create .env." >&2
  exit 1
fi

# The tests create and drop their own schemas, so they can share this database.
export TALLYD_TEST_DATABASE_URL="${TALLYD_TEST_DATABASE_URL:-$DATABASE_URL}"

cmd="${1:-serve}"

if [ "$cmd" = "serve" ] && [ "${SKIP_CHECKS:-0}" != "1" ]; then
  echo "== vet"
  go vet ./...
  echo "== test"
  go test ./...
fi

echo "== tallyd ${cmd}"
exec go run ./cmd/tallyd "$cmd"
