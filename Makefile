.PHONY: build test test-serializable vet fmt bench db-up db-down verify docker

DB_URL ?= postgres://tallyd:tallyd@localhost:54329/tallyd?sslmode=disable
export TALLYD_TEST_DATABASE_URL ?= $(DB_URL)

build:
	go build -o bin/tallyd ./cmd/tallyd

test:
	go test -race -cover ./...

# The whole suite again at SERIALIZABLE (see docs/adr/0002).
test-serializable:
	TALLYD_TEST_ISOLATION=serializable go test -race ./internal/ledger/

vet:
	go vet ./...

fmt:
	gofmt -w .

bench:
	go test -run '^$$' -bench . -benchtime 3s -count 5 ./bench

db-up:
	docker compose up -d --wait postgres

db-down:
	docker compose down

verify:
	DATABASE_URL=$(DB_URL) go run ./cmd/tallyd verify

docker:
	docker build -t tallyd .
