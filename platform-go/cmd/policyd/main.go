// policyd is the policy service both gateways ask before a query or tool call runs.
package main

import (
	"cmp"
	"context"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"dcraft/platform/internal/access"
	"dcraft/platform/internal/cost"
	"dcraft/platform/internal/cp"
	"dcraft/platform/internal/policy"
	"dcraft/platform/internal/reader"
	"dcraft/platform/internal/residency"
)

func main() {
	slog.SetDefault(slog.New(slog.NewJSONHandler(os.Stdout, nil)))
	if err := run(); err != nil {
		slog.Error("policyd stopped", "err", err)
		os.Exit(1)
	}
}

func duration(key string, def time.Duration) time.Duration {
	if d, err := time.ParseDuration(os.Getenv(key)); err == nil && d > 0 {
		return d
	}
	return def
}

func run() error {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	token := os.Getenv("POLICYD_TOKEN")
	if token == "" {
		return errors.New("POLICYD_TOKEN is required: the gateways must prove who they are")
	}
	bank := os.Getenv("BANK_ID")
	var bankID *string
	if bank != "" {
		bankID = &bank
	}
	client := cp.New(cmp.Or(os.Getenv("CONTROL_PLANE_URL"), "http://localhost:8000"), os.Getenv("WORKER_SHARED_SECRET"))

	engine := policy.NewEngine(duration("POLICY_MAX_AGE", time.Hour))
	cost.Register(engine)
	access.Register(engine)
	residency.Register(engine)
	recorder := &policy.Recorder{CP: client, BankID: bankID}
	engine.Record = cost.Charge(engine, recorder.Record)
	defer cost.StartSync(client, bankID, 2*time.Second)()

	recorded := make(chan struct{})
	go func() { recorder.Run(ctx, 15*time.Second); close(recorded) }()
	go refresh(ctx, client, engine, bank, duration("POLICY_REFRESH", 5*time.Second))

	srv := &http.Server{Addr: cmp.Or(os.Getenv("LISTEN_ADDR"), ":8181"), Handler: routes(engine, token),
		ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 10 * time.Second,
		IdleTimeout: 2 * time.Minute} // gateways keep connections open; without it Go closes them after ReadTimeout
	failed := make(chan error, 3)
	if listen := os.Getenv("SEALED_READER_LISTEN"); listen != "" {
		target := os.Getenv("SEALED_READER_TARGET")
		if target == "" {
			return errors.New("SEALED_READER_TARGET is required: the address of QueryFlux or Trino behind the reader of encrypted columns")
		}
		go func() {
			if err := reader.Serve(ctx, client, listen, target, os.Getenv("WORKER_SHARED_SECRET")); err != nil {
				failed <- err
			}
		}()
		slog.Info("reader of encrypted columns listening", "addr", listen)
	}
	waitGateway, err := serveAgentGateway(ctx, engine, client, bankID, token, failed)
	if err != nil {
		return err
	}
	go func() { failed <- srv.ListenAndServe() }()
	slog.Info("policyd listening", "addr", srv.Addr)
	select {
	case err := <-failed:
		return err
	case <-ctx.Done():
	}
	sctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	err = srv.Shutdown(sctx)
	waitGateway()
	<-recorded
	return err
}

// refresh keeps the rules in memory up to date. If the control plane is away, the last
// rules stay in use until POLICY_MAX_AGE.
func refresh(ctx context.Context, client *cp.Client, engine *policy.Engine, bank string, every time.Duration) {
	etag := ""
	for {
		b, err := client.Bundle(ctx, bank, etag)
		switch {
		case err != nil:
			if ctx.Err() == nil {
				slog.Error("could not refresh rules", "err", err)
			}
		case b != nil:
			etag = b.ETag
			engine.Load(*b)
			slog.Info("rules loaded", "policies", len(b.Policies), "tables", len(b.Tables))
		default:
			engine.Confirm()
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(every):
		}
	}
}
