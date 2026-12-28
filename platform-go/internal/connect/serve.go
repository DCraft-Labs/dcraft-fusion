package connect

import (
	"cmp"
	"context"
	"crypto/subtle"
	"encoding/json"
	"net/http"
	"os"
	"time"
)

func env(name, otherwise string) string { return cmp.Or(os.Getenv(name), otherwise) }

// question asks about a source or destination that may not be saved yet.
type question struct {
	Category string   `json:"category"` // source or destination
	Kind     string   `json:"connector_type"`
	Settings Settings `json:"settings"`
}

// Handler answers the control plane: does a login work, and which tables are there.
func Handler(token string) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	mux.HandleFunc("GET /v1/kinds", guarded(token, func(_ context.Context, _ question) (any, error) {
		kinds := map[string][]string{"source": {}, "destination": {}}
		for k := range sources {
			kinds["source"] = append(kinds["source"], k)
		}
		for k := range destinations {
			kinds["destination"] = append(kinds["destination"], k)
		}
		return kinds, nil
	}))
	mux.HandleFunc("POST /v1/check", guarded(token, func(ctx context.Context, q question) (any, error) {
		started := time.Now()
		if q.Category == "destination" {
			d, err := openDestination(ctx, q.Kind, q.Settings)
			if err != nil {
				return nil, err
			}
			defer d.Close()
			if err := d.Check(ctx); err != nil {
				return nil, err
			}
		} else {
			s, err := openSource(ctx, q.Kind, q.Settings)
			if err != nil {
				return nil, err
			}
			defer s.Close()
			if err := s.Check(ctx); err != nil {
				return nil, err
			}
		}
		return map[string]any{"ok": true, "latency_ms": time.Since(started).Milliseconds()}, nil
	}))
	mux.HandleFunc("POST /v1/discover", guarded(token, func(ctx context.Context, q question) (any, error) {
		s, err := openSource(ctx, q.Kind, q.Settings)
		if err != nil {
			return nil, err
		}
		defer s.Close()
		tables, err := s.Discover(ctx)
		if tables == nil {
			tables = []Table{}
		}
		return map[string]any{"tables": tables}, err
	}))
	mux.HandleFunc("POST /v1/sample", guarded(token, takeSample))
	mux.HandleFunc("POST /v1/preview", guarded(token, preview))
	return mux
}

func guarded[Q any](token string, answer func(context.Context, Q) (any, error)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if token == "" || subtle.ConstantTimeCompare([]byte(r.Header.Get("X-Worker-Token")), []byte(token)) != 1 {
			http.Error(w, "not allowed", http.StatusUnauthorized)
			return
		}
		var q Q
		if r.Method == http.MethodPost {
			if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<20)).Decode(&q); err != nil {
				http.Error(w, "the request is not valid JSON", http.StatusBadRequest)
				return
			}
		}
		ctx, cancel := context.WithTimeout(r.Context(), 60*time.Second)
		defer cancel()
		out, err := answer(ctx, q)
		w.Header().Set("Content-Type", "application/json")
		if err != nil {
			w.WriteHeader(http.StatusUnprocessableEntity)
			out = map[string]any{"ok": false, "error": cut(err.Error(), 2000)}
		}
		_ = json.NewEncoder(w).Encode(out)
	}
}
