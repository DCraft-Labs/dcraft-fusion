// connect reads sources and writes destinations that have no worker of their own.
// CONNECT_ROLE is "read", "write" or empty for both. Run one instance of each role.
package main

import (
	"cmp"
	"context"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"sync"
	"syscall"
	"time"

	"github.com/redis/go-redis/v9"

	"dcraft/platform/internal/connect"
	"dcraft/platform/internal/connect/directory"
	"dcraft/platform/internal/copies"
	"dcraft/platform/internal/cp"
	"dcraft/platform/internal/redisurl"
)

func main() {
	slog.SetDefault(slog.New(slog.NewJSONHandler(os.Stdout, nil)))
	if err := run(); err != nil {
		slog.Error("connect stopped", "err", err)
		os.Exit(1)
	}
}

func run() error {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	role, token := os.Getenv("CONNECT_ROLE"), os.Getenv("WORKER_SHARED_SECRET")
	if role != "" && role != "read" && role != "write" {
		return errors.New("CONNECT_ROLE must be read, write or empty")
	}
	if token == "" {
		return errors.New("WORKER_SHARED_SECRET is not set")
	}
	at, err := redisurl.Options(cmp.Or(os.Getenv("REDIS_URL"), "redis://localhost:6379/0"))
	if err != nil {
		return err
	}
	rdb := redis.NewClient(at)
	defer rdb.Close()
	client := cp.New(cmp.Or(os.Getenv("CONTROL_PLANE_URL"), "http://localhost:8000"), token)

	server := &http.Server{Addr: cmp.Or(os.Getenv("CONNECT_LISTEN"), ":8183"), Handler: connect.Handler(token), ReadHeaderTimeout: 10 * time.Second}
	failed := make(chan error, 1)
	go func() { failed <- server.ListenAndServe() }()

	var work sync.WaitGroup
	if role != "write" {
		r := &connect.Reader{CP: client, Redis: rdb, Every: 10 * time.Second}
		work.Go(func() { r.Run(ctx) })
		work.Go(func() { directory.Run(ctx, client) })
	}
	if role != "read" {
		w := &connect.Writer{CP: client, Redis: rdb, Every: 5 * time.Second, Batch: number("CONNECT_BATCH_ROWS", 10_000),
			Wait: time.Duration(number("CONNECT_BATCH_WAIT_MS", 1000)) * time.Millisecond, Key: []byte(os.Getenv("PERSON_HASH_KEY"))}
		work.Go(func() { w.Run(ctx) })
		work.Go(func() { copies.Run(ctx, client) })
	}
	select {
	case err = <-failed:
		stop()
	case <-ctx.Done():
	}
	work.Wait()
	_ = server.Close()
	return err
}

func number(name string, otherwise int) int {
	if n, err := strconv.Atoi(os.Getenv(name)); err == nil && n > 0 {
		return n
	}
	return otherwise
}
