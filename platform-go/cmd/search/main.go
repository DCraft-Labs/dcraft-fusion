// search answers questions about the documents in vector stores, for people and agents. It
// decides by itself who may see what.
package main

import (
	"cmp"
	"context"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"

	"dcraft/platform/internal/access"
	_ "dcraft/platform/internal/connect/opensearch"
	_ "dcraft/platform/internal/connect/pgvector"
	_ "dcraft/platform/internal/connect/pinecone"
	_ "dcraft/platform/internal/connect/qdrant"
	"dcraft/platform/internal/cp"
	"dcraft/platform/internal/policy"
	"dcraft/platform/internal/residency"
	"dcraft/platform/internal/search"
	"dcraft/platform/internal/worker"
)

func main() {
	slog.SetDefault(slog.New(slog.NewJSONHandler(os.Stdout, nil)))
	if err := run(); err != nil {
		slog.Error("search stopped", "err", err)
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
	tokens := &search.Tokens{Issuer: os.Getenv("OIDC_ISSUER"), Audience: os.Getenv("OIDC_AUDIENCE"), KeysURL: os.Getenv("OIDC_JWKS_URL")}
	secret := os.Getenv("WORKER_SHARED_SECRET")
	if tokens.Issuer == "" || tokens.Audience == "" || secret == "" {
		return errors.New("OIDC_ISSUER, OIDC_AUDIENCE and WORKER_SHARED_SECRET are required: without them nobody can be recognised")
	}
	bank := os.Getenv("BANK_ID")
	var bankID *string
	if bank != "" {
		bankID = &bank
	}
	client := cp.New(cmp.Or(os.Getenv("CONTROL_PLANE_URL"), "http://localhost:8000"), secret)

	engine := policy.NewEngine(duration("POLICY_MAX_AGE", time.Hour))
	access.Register(engine)
	residency.Register(engine)
	recorder := &policy.Recorder{CP: client, BankID: bankID}
	engine.Record = recorder.Record
	catalog := &search.Catalog{CP: client, Bank: bank}
	journal := &search.Journal{CP: client, Bank: bankID}
	service := search.New(engine, catalog, journal)

	host, _ := os.Hostname()
	jobs := &worker.Worker{CP: client, Name: "search-" + host, Lease: time.Minute, Idle: 5 * time.Second, Parallel: 1}
	service.Jobs(jobs, client)

	var work, logs sync.WaitGroup
	logCtx, endLogs := context.WithCancel(context.Background()) // the logs end after the last answer
	defer endLogs()
	logs.Go(func() { recorder.Run(logCtx, 15*time.Second) })
	logs.Go(func() { journal.Run(logCtx, 3*time.Second) })
	work.Go(func() { policy.Follow(ctx, client, engine, bank, duration("POLICY_REFRESH", 5*time.Second)) })
	work.Go(func() { catalog.Follow(ctx, 15*time.Second) })
	work.Go(func() { _ = jobs.Run(ctx) })

	srv := &http.Server{Addr: cmp.Or(os.Getenv("SEARCH_LISTEN"), ":8185"), Handler: service.Handler(tokens, secret),
		ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 10 * time.Second, WriteTimeout: time.Minute, IdleTimeout: 2 * time.Minute}
	failed := make(chan error, 1)
	go func() { failed <- srv.ListenAndServe() }()
	slog.Info("search listening", "addr", srv.Addr)
	var err error
	select {
	case err = <-failed:
		stop()
	case <-ctx.Done():
		end, cancel := context.WithTimeout(context.Background(), 25*time.Second)
		defer cancel()
		err = srv.Shutdown(end)
	}
	work.Wait()
	endLogs()
	logs.Wait()
	return err
}
