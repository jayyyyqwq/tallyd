// Package e2e runs the real tallyd binary and breaks it on purpose.
package e2e

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jayyyyqwq/tallyd/internal/ledger"
	"github.com/jayyyyqwq/tallyd/internal/testdb"
)

const (
	transfers = 1500
	workers   = 8
	minKills  = 10
)

func freeAddr(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	return l.Addr().String()
}

func buildServer(t *testing.T) string {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "tallyd"+exeSuffix())
	if out, err := exec.Command("go", "build", "-o", bin, "../../cmd/tallyd").CombinedOutput(); err != nil {
		t.Fatalf("build: %v\n%s", err, out)
	}
	return bin
}

type server struct {
	bin  string
	addr string
	url  string
	cmd  *exec.Cmd
}

// start launches the binary and waits until it answers. It returns an error
// instead of failing the test because the killer goroutine calls it, and
// t.Fatal is only valid on the test's own goroutine.
func (s *server) start() error {
	cmd := exec.Command(s.bin, "serve")
	cmd.Env = append(os.Environ(), "DATABASE_URL="+s.url, "LISTEN_ADDR="+s.addr)
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("start server: %w", err)
	}
	s.cmd = cmd

	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		resp, err := http.Get("http://" + s.addr + "/healthz")
		if err == nil {
			resp.Body.Close()
			return nil
		}
		time.Sleep(20 * time.Millisecond)
	}
	return errors.New("server did not become healthy")
}

// kill ends the process without any chance to clean up.
func (s *server) kill() {
	_ = s.cmd.Process.Kill()
	_, _ = s.cmd.Process.Wait()
}

type transferBody struct {
	Currency string       `json:"currency"`
	Legs     []ledger.Leg `json:"legs"`
}

// send posts one transfer and retries with the same key until the server
// confirms it, the way a client must when a connection drops.
func send(ctx context.Context, base, key string, to string, amount int64, replays *atomic.Int64) error {
	body, _ := json.Marshal(transferBody{
		Currency: "USD",
		Legs:     []ledger.Leg{{AccountID: "world", Amount: -amount}, {AccountID: to, Amount: amount}},
	})
	client := &http.Client{Timeout: 3 * time.Second}

	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		req, _ := http.NewRequestWithContext(ctx, "POST", base+"/transfers", bytes.NewReader(body))
		req.Header.Set("Idempotency-Key", key)
		resp, err := client.Do(req)
		if err != nil {
			time.Sleep(20 * time.Millisecond) // server is down or dying
			continue
		}
		raw, _ := io.ReadAll(resp.Body)
		resp.Body.Close()

		switch {
		case resp.StatusCode == http.StatusCreated:
			return nil
		case resp.StatusCode == http.StatusOK:
			replays.Add(1)
			return nil
		case resp.StatusCode >= 500:
			time.Sleep(20 * time.Millisecond)
		default:
			return fmt.Errorf("%s: unexpected %d: %s", key, resp.StatusCode, raw)
		}
	}
}

// TestKillingTheServerNeverLosesOrDuplicatesATransfer hard-kills tallyd over
// and over while clients are mid-request. Whatever instant the process dies,
// every idempotency key must end up committed exactly once.
func TestKillingTheServerNeverLosesOrDuplicatesATransfer(t *testing.T) {
	if testing.Short() {
		t.Skip("crash test is slow")
	}
	pool, url := testdb.NewWithURL(t)
	svc := ledger.NewService(pool)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()

	for _, a := range []struct {
		id  string
		neg bool
	}{{"world", true}, {"a0", false}, {"a1", false}, {"a2", false}} {
		if _, err := svc.CreateAccount(ctx, a.id, "USD", a.neg); err != nil {
			t.Fatal(err)
		}
	}

	srv := &server{bin: buildServer(t), addr: freeAddr(t), url: url}
	if err := srv.start(); err != nil {
		t.Fatal(err)
	}

	var kills, replays atomic.Int64
	done := make(chan struct{})
	killerDone := make(chan struct{})
	killerErr := make(chan error, 1)

	go func() {
		defer close(killerDone)
		rng := rand.New(rand.NewPCG(1, 2))
		for {
			select {
			case <-done:
				return
			case <-time.After(time.Duration(60+rng.IntN(100)) * time.Millisecond):
			}
			srv.kill()
			kills.Add(1)
			if err := srv.start(); err != nil {
				killerErr <- err
				return
			}
		}
	}()

	var total atomic.Int64
	jobs := make(chan int)
	errs := make(chan error, transfers)
	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range jobs {
				amount := int64(1 + i%9)
				if err := send(ctx, "http://"+srv.addr, fmt.Sprintf("crash-%d", i), fmt.Sprintf("a%d", i%3), amount, &replays); err != nil {
					errs <- err
					return
				}
				total.Add(amount)
			}
		}()
	}
feed:
	for i := 0; i < transfers; i++ {
		select {
		case jobs <- i:
		case <-ctx.Done(): // every worker gave up, or the test ran out of time
			break feed
		case err := <-killerErr:
			t.Fatalf("could not restart the server: %v", err)
		}
	}
	close(jobs)
	wg.Wait()
	close(done)
	<-killerDone
	srv.kill()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	select {
	case err := <-killerErr:
		t.Fatalf("could not restart the server: %v", err)
	default:
	}

	t.Logf("%d transfers, %d server kills, %d answered from the idempotency record", transfers, kills.Load(), replays.Load())
	if kills.Load() < minKills {
		t.Fatalf("only %d kills: workload finished too fast to prove anything", kills.Load())
	}
	if replays.Load() == 0 {
		// The point of the test is the window between commit and response.
		t.Fatal("no request was answered from the idempotency record, so the commit-then-die path never ran")
	}

	var txCount int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM transactions`).Scan(&txCount); err != nil {
		t.Fatal(err)
	}
	if txCount != transfers {
		t.Fatalf("want exactly %d transactions, got %d", transfers, txCount)
	}

	var paid int64
	for _, id := range []string{"a0", "a1", "a2"} {
		a, err := svc.Account(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		paid += a.Balance
	}
	if paid != total.Load() {
		t.Fatalf("accounts hold %d, clients were confirmed %d", paid, total.Load())
	}

	rep, err := svc.Verify(ctx)
	if err != nil || !rep.OK() {
		t.Fatalf("verify: err=%v violations=%+v", err, rep.Violations)
	}
}

func exeSuffix() string {
	if runtime.GOOS == "windows" {
		return ".exe"
	}
	return ""
}
