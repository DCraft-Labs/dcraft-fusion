// Command shortcuts stands between QueryFlux and Trino. It answers a query from an earlier result
// or from DuckDB when the settings of the cost module allow that. See internal/shortcut.
package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"

	"dcraft/platform/internal/shortcut"
)

func main() {
	slog.SetDefault(slog.New(slog.NewJSONHandler(os.Stdout, nil)))
	if err := run(); err != nil {
		slog.Error("shortcuts stopped", "err", err)
		os.Exit(1)
	}
}

func run() error {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	trino, err := address("TRINO_URL", "http://trino:8080")
	if err != nil {
		return err
	}
	policyd, err := address("POLICYD_URL", "http://policyd:8181")
	if err != nil {
		return err
	}
	catalog, err := address("ICEBERG_REST_URI", "")
	if err != nil {
		return err
	}
	if os.Getenv("POLICYD_TOKEN") == "" {
		return errors.New("POLICYD_TOKEN is required")
	}
	// The addresses come from whoever installs this, and none of them may send us somewhere else.
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		Transport: &http.Transport{MaxIdleConnsPerHost: 32, IdleConnTimeout: time.Minute, ResponseHeaderTimeout: time.Minute}}
	var duck *shortcut.Duck
	if at := os.Getenv("DUCKDB_URL"); at != "" {
		duck = &shortcut.Duck{URL: at, User: "queryflux", Password: os.Getenv("DUCKDB_PASSWORD"),
			Translator: cmp.Or(os.Getenv("TRANSLATOR_URL"), "http://shortcuts-translator:8090"), HTTP: client}
	}
	keep := int64(128)
	if mb, err := strconv.ParseInt(os.Getenv("REUSE_MEMORY_MB"), 10, 64); err == nil && mb > 0 {
		keep = mb
	}
	policy := shortcut.NewPolicyd(policyd.String(), os.Getenv("POLICYD_TOKEN"), client)
	go policy.Run(ctx)
	rest := &shortcut.REST{URI: catalog.String(), Warehouse: os.Getenv("ICEBERG_WAREHOUSE"), HTTP: client}
	front := shortcut.New(trino, policy, rest, duck, keep<<20)
	go front.Check(ctx, 15*time.Second)

	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(http.ResponseWriter, *http.Request) {})
	mux.Handle("/", front)
	srv := &http.Server{Addr: cmp.Or(os.Getenv("LISTEN_ADDR"), ":8080"), Handler: mux, ReadHeaderTimeout: 10 * time.Second}
	go func() {
		<-ctx.Done()
		last, end := context.WithTimeout(context.Background(), 20*time.Second)
		defer end()
		_ = srv.Shutdown(last)
	}()
	slog.Info("shortcuts ready", "addr", srv.Addr, "duckdb", duck != nil)
	if err := srv.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

func address(name, def string) (*url.URL, error) {
	u, err := url.Parse(cmp.Or(os.Getenv(name), def))
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, fmt.Errorf("%s must be an http address", name) // not the value: it can hold a password
	}
	return u, nil
}
