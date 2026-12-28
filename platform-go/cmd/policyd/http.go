package main

import (
	"crypto/subtle"
	"encoding/json"
	"net/http"
	"strings"

	"dcraft/platform/internal/access"
	"dcraft/platform/internal/access/toolguard"
	"dcraft/platform/internal/contract"
	"dcraft/platform/internal/cost"
	"dcraft/platform/internal/policy"
	"dcraft/platform/internal/residency"
)

const maxBody = 4 << 20

func routes(e *policy.Engine, token string) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	mux.HandleFunc("GET /readyz", func(w http.ResponseWriter, _ *http.Request) {
		if e.State() == nil {
			http.Error(w, "no rules loaded", http.StatusServiceUnavailable)
		}
	})
	api := http.NewServeMux()
	api.HandleFunc("POST /v1/decide", func(w http.ResponseWriter, r *http.Request) {
		var q contract.Question
		if !read(w, r, &q) {
			return
		}
		a := e.Decide(q, contract.ModuleCost, contract.ModuleAccess, contract.ModuleResidency)
		logDecide(e, q, a)
		write(w, a)
	})
	api.HandleFunc("POST /v1/check", func(w http.ResponseWriter, r *http.Request) {
		var q contract.Question
		if !read(w, r, &q) {
			return
		}
		write(w, e.Check(q, contract.ModuleCost, contract.ModuleAccess, contract.ModuleResidency))
	})
	cost.Routes(api, e)
	cost.ShortcutRoutes(api, e, sameOnBoth)
	api.Handle("POST /v1/check/batch", access.CheckHandler(e))
	api.Handle("POST /v1/residency/places", residency.PlacesHandler(e))
	api.HandleFunc("POST /v1/residency/countries", residency.CountriesHandler)
	api.HandleFunc("POST /v1/residency/allowed", residency.AllowedHandler)
	// QueryFlux calls these two. Cost and access use different hooks because they fail in
	// opposite ways: set failOpen/fail_behavior "allow" for the first, "deny" for the second.
	api.HandleFunc("POST /v1/queryflux/guard", func(w http.ResponseWriter, r *http.Request) { queryfluxGuard(e, w, r) })
	api.HandleFunc("POST /v1/data/queryflux/access", logQueries(e, func(w http.ResponseWriter, r *http.Request) { queryfluxAccess(e, w, r) }))
	api.HandleFunc("POST /v1/queryflux/route", residency.RouteHandler(e))
	modelRoutes(api, &toolguard.Guard{Engine: e, Log: calls.Add})
	mux.Handle("/v1/", requireToken(token, api))
	return mux
}

func requireToken(token string, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		if !ok || subtle.ConstantTimeCompare([]byte(got), []byte(token)) != 1 {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func read(w http.ResponseWriter, r *http.Request, into any) bool {
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBody)).Decode(into); err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return false
	}
	return true
}

func write(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}
