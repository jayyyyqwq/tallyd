# Benchmarks

What is measured: `Service.Post`, a two-leg transfer between random accounts,
end to end through Go, pgx and Postgres. Not the HTTP layer.

## Linux release run

The release run uses the same code paths at 2 and 1,000 accounts, with eight
samples per case. The Go runner had two CPUs and `GOMAXPROCS=2`. PostgreSQL 16.16
ran in a separate Alpine container with one CPU. Both were on Docker Desktop
on the AMD Ryzen 7 7730U host described below. Go was 1.27.5 on Linux amd64.

```bash
export TALLYD_TEST_DATABASE_URL="postgres://tallyd:tallyd@127.0.0.1:54329/tallyd?sslmode=disable"
GOMAXPROCS=2 go test -p 2 -run '^$' -bench '^BenchmarkPost$/(read-committed|serializable)/^accounts=(2|1000)$' -benchtime 200ms -count 8 ./bench
```

[Linux raw results](results/2026-12-09-linux.txt) · [Linux benchstat](results/2026-12-09-linux-benchstat.txt)

| Accounts | Read committed | Serializable |
| ---: | ---: | ---: |
| 2 | 2.87 ms/op | 4.17 ms/op |
| 1,000 | 1.99 ms/op | 2.01 ms/op |

The Windows baseline below used 16 goroutines and a native PostgreSQL server.
Cross-environment timings do not isolate the effect of any single code change.

## Command

```bash
export TALLYD_TEST_DATABASE_URL="postgres://tallyd:tallyd@localhost:54329/tallyd?sslmode=disable"
go test -run '^$' -bench . -benchtime 3s -count 5 ./bench | tee bench/results/<date>-<os>.txt
go run golang.org/x/perf/cmd/benchstat@latest bench/results/<date>-<os>.txt
```

`b.RunParallel` runs one goroutine per `GOMAXPROCS` (16 here). Each benchmark
gets its own fresh schema. Account count is the contention knob: with 2
accounts every transfer fights for the same rows, with 1000 they rarely meet.
Accounts may go negative so the run never ends because a balance hit zero.

## Hardware and software of the recorded run

| | |
|---|---|
| CPU | AMD Ryzen 7 7730U, 8 cores / 16 threads |
| RAM | 13.8 GB |
| Disk | Micron MTFDKCD512QFM, NVMe SSD |
| OS | Windows 11 Home |
| Go | 1.27.2 |
| Postgres | 16.13, native Windows build (EnterpriseDB binaries), not in a container |
| Postgres settings | `fsync=on`, `synchronous_commit=on`, `wal_sync_method=open_datasync`, `full_page_writes=on`, `shared_buffers=64MB`, `max_connections=100` |
| Connection | TCP to 127.0.0.1, trust authentication, pool of 30 connections |

Other applications were open on the machine. Docker Desktop was stopped for
the run.

## Results

Median of 5 runs, `bench/results/2026-10-29-windows.txt`. `retries` is how
often `Post` re-ran a whole transaction per transfer.

| Accounts | Isolation | Time per transfer | Transfers per second | Retries per transfer |
|---|---|---|---|---|
| 2 | read committed | 1.61 ms | about 620 | 0 |
| 10 | read committed | 564 us | about 1,770 | 0 |
| 100 | read committed | 231 us | about 4,330 | 0 |
| 1000 | read committed | 213 us | about 4,700 | 0 |
| 2 | serializable | 1.24 ms | about 810 | 0.69 |
| 10 | serializable | 1.15 ms | about 870 | 1.34 |
| 100 | serializable | 843 us | about 1,190 | 1.05 |
| 1000 | serializable | 811 us | about 1,230 | 1.01 |

Transfers per second is `1 / time per transfer`, which is the throughput of all
16 goroutines together. The analysis is in
[`docs/adr/0002-isolation-level.md`](../docs/adr/0002-isolation-level.md).

## Caveats

- benchstat reports "need >= 6 samples" because `-count 5` gives five. The
  spread between runs was visible but not small (for example 1.42 to 1.64 ms
  at 2 accounts); read the numbers as a shape, not as exact figures.
- One machine, one run, Postgres on the same host. A networked database adds
  latency to each of the roughly seven round trips in a transfer.
- CI runs a short smoke pass to prove the benchmark still works.
- Windows `open_datasync` commit cost differs from Linux `fdatasync` on the
  same disk, so the hot-account figure especially should not be carried over.
