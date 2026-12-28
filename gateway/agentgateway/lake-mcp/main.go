// lake-mcp is an example tool server that lets an AI agent query the lake.
//
// It holds no key to the lake. Each query goes to QueryFlux with the token of the person or
// agent who asked, so the SQL rules apply to them and not to this server.
package main

import (
	"cmp"
	"context"
	"crypto/subtle"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const gatewayHeader = "X-Gateway-Token"

func main() {
	if err := run(); err != nil {
		slog.Error("lake-mcp stopped", "error", err)
		os.Exit(1)
	}
}

func run() error {
	secret := os.Getenv("LAKE_MCP_TOKEN")
	if secret == "" {
		return errors.New("LAKE_MCP_TOKEN is required: it proves that a call came through agentgateway")
	}
	flux, err := newQueryFlux(os.Getenv("QUERYFLUX_URL"))
	if err != nil {
		return err
	}
	server := newServer(flux)
	calls := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server },
		&mcp.StreamableHTTPOptions{Stateless: true, JSONResponse: true})

	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	mux.Handle("/mcp", onlyGateway(secret, http.MaxBytesHandler(calls, 1<<20)))

	srv := &http.Server{
		Addr: cmp.Or(os.Getenv("LAKE_MCP_ADDR"), ":8183"), Handler: mux,
		ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 2 * time.Minute,
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	failed := make(chan error, 1)
	go func() { failed <- srv.ListenAndServe() }()
	slog.Info("lake-mcp listening", "addr", srv.Addr)
	select {
	case err := <-failed:
		return err
	case <-ctx.Done():
		end, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		return srv.Shutdown(end)
	}
}

// onlyGateway refuses callers that skipped agentgateway, and calls without a user token.
func onlyGateway(secret string, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if subtle.ConstantTimeCompare([]byte(r.Header.Get(gatewayHeader)), []byte(secret)) != 1 {
			http.Error(w, "this server answers only agentgateway", http.StatusUnauthorized)
			return
		}
		if token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer "); !ok || token == "" {
			http.Error(w, "no sign-in token", http.StatusUnauthorized)
			return
		}
		next.ServeHTTP(w, r)
	})
}
