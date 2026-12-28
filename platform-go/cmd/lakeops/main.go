// lakeops runs lake jobs queued by the control plane: upkeep, erasure and proof. It also reads files of tables
// for the control plane, which has no storage keys.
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
	"syscall"
	"time"

	"dcraft/platform/internal/access/scan"
	"dcraft/platform/internal/cp"
	"dcraft/platform/internal/erase"
	"dcraft/platform/internal/lake"
	"dcraft/platform/internal/proof"
	"dcraft/platform/internal/upkeep"
	"dcraft/platform/internal/worker"
)

func main() {
	slog.SetDefault(slog.New(slog.NewJSONHandler(os.Stdout, nil)))
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()

	host, _ := os.Hostname()
	token := os.Getenv("WORKER_SHARED_SECRET")
	client := cp.New(cmp.Or(os.Getenv("CONTROL_PLANE_URL"), "http://localhost:8000"), token)
	parallel, _ := strconv.Atoi(cmp.Or(os.Getenv("LAKEOPS_PARALLEL"), "2"))
	w := &worker.Worker{
		CP:       client,
		Name:     "lakeops-" + host,
		Lease:    2 * time.Minute,
		Idle:     5 * time.Second,
		Parallel: parallel,
	}
	upkeep.Register(w)
	erase.Register(w)
	proof.Register(w)
	scan.Register(w)
	server := &http.Server{Addr: cmp.Or(os.Getenv("LAKEOPS_LISTEN"), ":8187"), Handler: lake.FileHandler(lake.New(client), token), ReadHeaderTimeout: 10 * time.Second}
	defer server.Close()
	go func() {
		if err := server.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
			slog.Error("lakeops stopped", "err", err)
			os.Exit(1)
		}
	}()
	if err := w.Run(ctx); err != nil && ctx.Err() == nil {
		slog.Error("lakeops stopped", "err", err)
		os.Exit(1)
	}
}
