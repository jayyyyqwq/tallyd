// Command tallyd is a double-entry ledger service.
//
//	tallyd serve     run the HTTP API (migrates the schema first)
//	tallyd migrate   apply schema migrations and exit
//	tallyd verify    re-check every invariant, print a JSON report, exit 1 on a violation
//
// Configuration comes from the environment: DATABASE_URL (required) and
// LISTEN_ADDR (default :8080).
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/jayyyyqwq/tallyd/internal/api"
	"github.com/jayyyyqwq/tallyd/internal/db"
	"github.com/jayyyyqwq/tallyd/internal/ledger"
)

func main() {
	cmd := "serve"
	if len(os.Args) > 1 {
		cmd = os.Args[1]
	}
	if err := run(cmd); err != nil {
		fmt.Fprintln(os.Stderr, "tallyd:", err)
		os.Exit(1)
	}
}

func run(cmd string) error {
	if cmd != "serve" && cmd != "migrate" && cmd != "verify" {
		return fmt.Errorf("unknown command %q, want serve, migrate or verify", cmd)
	}
	url := os.Getenv("DATABASE_URL")
	if url == "" {
		return errors.New("DATABASE_URL is not set")
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	pool, err := db.Connect(ctx, url)
	if err != nil {
		return err
	}
	defer pool.Close()

	if cmd != "verify" {
		if err := db.Migrate(ctx, pool); err != nil {
			return err
		}
	}

	svc := ledger.NewService(pool)
	switch cmd {
	case "migrate":
		return nil
	case "verify":
		return verify(ctx, svc)
	}
	return serve(ctx, svc)
}

func verify(ctx context.Context, svc *ledger.Service) error {
	rep, err := svc.Verify(ctx)
	if err != nil {
		return err
	}
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	if err := enc.Encode(rep); err != nil {
		return err
	}
	if !rep.OK() {
		return fmt.Errorf("%d violation(s) found", len(rep.Violations))
	}
	return nil
}

func serve(ctx context.Context, svc *ledger.Service) error {
	addr := os.Getenv("LISTEN_ADDR")
	if addr == "" {
		addr = ":8080"
	}
	log := slog.New(slog.NewJSONHandler(os.Stderr, nil))

	srv := &http.Server{
		Addr:              addr,
		Handler:           api.New(svc, log),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       15 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       60 * time.Second,
	}

	errc := make(chan error, 1)
	go func() { errc <- srv.ListenAndServe() }()
	log.Info("listening", "addr", addr)

	select {
	case err := <-errc:
		return err
	case <-ctx.Done():
	}

	log.Info("shutting down")
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	return srv.Shutdown(shutdownCtx)
}
