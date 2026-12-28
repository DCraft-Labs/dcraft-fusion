// Package shortcut stands in front of Trino and answers some queries without it: from the
// result of an earlier run, or from DuckDB when that is cheaper. It gets the SQL after QueryFlux
// applied every rule, so masks and row filters are part of the text.
//
// policyd says for each query what is allowed. At any doubt, and at any failure before the first
// byte of an answer, the query goes to Trino as if this service were not there.
package shortcut

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httputil"
	"net/url"
	"regexp"
	"strings"
	"sync/atomic"
	"time"
)

const (
	longestQuery = 1 << 20
	planTime     = 300 * time.Millisecond
	duckTime     = 15 * time.Second
	keptResult   = 4 << 20 // bytes of rows; larger results are neither kept nor compared
)

// Plan is what policyd says about one query. Its zero value means: just run it on Trino.
type Plan struct {
	Print        string   `json:"print"`         // names the query without its literals
	Tables       []string `json:"tables"`        // schema.table, all of them
	Fixed        bool     `json:"fixed"`         // the same tables always give the same answer
	ReuseSeconds int      `json:"reuse_seconds"` // 0: do not reuse
	ReuseShared  bool     `json:"reuse_shared"`  // also for other users
	ReuseUSD     float64  `json:"reuse_usd"`     // what one run costs on Trino
	Move         string   `json:"move"`          // "" | watch: only say whether it could | compare | move
	MoveUSD      float64  `json:"move_usd"`      // what DuckDB would take off
	// Columns are those Trino gave when the two engines agreed.
	Columns json.RawMessage `json:"columns,omitempty"`
}

// Event tells policyd what happened, for the reports and for later plans.
type Event struct {
	Kind    string          `json:"kind"` // reused | could | moved | fell_back | same | different | unclear | stays | problem | fine
	Print   string          `json:"print,omitempty"`
	Why     string          `json:"why,omitempty"` // never holds a value of a query or a result
	Columns json.RawMessage `json:"columns,omitempty"`
	USD     float64         `json:"usd,omitempty"`
	TrinoMS int64           `json:"trino_ms,omitempty"`
	DuckMS  int64           `json:"duckdb_ms,omitempty"`
}

// Policy is the part of policyd that is asked here.
type Policy interface {
	// Plan is asked with the catalog that the client chose for names without one.
	Plan(ctx context.Context, sql, catalog string) (Plan, error)
	Tell(Event)
}

type Front struct {
	Policy  Policy
	Catalog Catalog
	Duck    *Duck // nil: queries never move
	kept    *store
	flights flights
	work    chan func()
	proxy   *httputil.ReverseProxy
	sick    atomic.Bool // DuckDB or the translator does not answer, so no query waits for it
}

func New(trino *url.URL, policy Policy, catalog Catalog, duck *Duck, keep int64) *Front {
	f := &Front{Policy: policy, Catalog: catalog, Duck: duck, kept: newStore(keep), work: make(chan func(), 16)}
	f.proxy = &httputil.ReverseProxy{
		Rewrite: func(r *httputil.ProxyRequest) {
			r.SetURL(trino)
			r.Out.Host = r.In.Host // Trino builds the address of the next page from this, so that it comes here too
		},
		FlushInterval:  -1,
		ModifyResponse: f.watch,
	}
	go func() { // one comparison at a time, so that they never crowd out queries
		for job := range f.work {
			job()
		}
	}()
	return f
}

var reads = regexp.MustCompile(`(?i)^\s*(select|with)\b`)

func (f *Front) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost || r.URL.Path != "/v1/statement" || needsTrino(r.Header) {
		f.proxy.ServeHTTP(w, r)
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, longestQuery+1))
	if err != nil {
		http.Error(w, "the query could not be read", http.StatusBadRequest)
		return
	}
	r.Body = struct {
		io.Reader
		io.Closer
	}{io.MultiReader(bytes.NewReader(body), r.Body), r.Body}
	sql := string(body)
	if len(body) > longestQuery || !reads.MatchString(sql) {
		f.proxy.ServeHTTP(w, r)
		return
	}
	ctx, end := context.WithTimeout(r.Context(), planTime)
	plan, err := f.Policy.Plan(ctx, sql, r.Header.Get("X-Trino-Catalog"))
	end()
	if err != nil || (plan.ReuseSeconds == 0 && plan.Move == "") || len(plan.Tables) == 0 {
		f.proxy.ServeHTTP(w, r)
		return
	}
	f.answer(w, r, sql, plan)
}

// answer tries what the plan allows, and otherwise lets Trino run the query and watches the result.
func (f *Front) answer(w http.ResponseWriter, r *http.Request, sql string, plan Plan) {
	tables, err := f.Catalog.Look(r.Context(), plan.Tables)
	if err != nil { // also for a view: it has no version
		f.Policy.Tell(Event{Kind: "stays", Print: plan.Print, Why: "a table is not in the lake catalog, or the catalog did not answer"})
		f.proxy.ServeHTTP(w, r)
		return
	}
	fl := &flight{plan: plan, sql: sql, versions: tables.versions(), began: time.Now()}
	if plan.ReuseSeconds > 0 && plan.Fixed {
		fl.key = keyOf(r.Header, sql, fl.versions, plan.ReuseShared)
		if found := f.kept.get(fl.key); found != nil {
			f.Policy.Tell(Event{Kind: "reused", Print: plan.Print, USD: plan.ReuseUSD})
			reply(w, r, found)
			return
		}
	}
	if plan.Move != "" && f.Duck != nil && !f.sick.Load() {
		if why := sameClock(r.Header, tables); why != "" {
			f.Policy.Tell(Event{Kind: "stays", Print: plan.Print, Why: why})
		} else if text, why := f.Duck.translate(r.Context(), sql, tables.careful()); why != "" {
			f.Policy.Tell(Event{Kind: "stays", Print: plan.Print, Why: why})
		} else if f.Policy.Tell(Event{Kind: "could", Print: plan.Print, USD: plan.MoveUSD}); plan.Move == "compare" {
			fl.duck = text
		} else if plan.Move == "move" {
			fl.duck = text
			if got := f.move(r.Context(), fl); got != nil {
				f.keep(fl, got)
				reply(w, r, got)
				return
			}
			fl.duck = "" // no comparison right after a failure
		}
	}
	if fl.key == "" && fl.duck == "" {
		f.proxy.ServeHTTP(w, r)
		return
	}
	r.Header.Del("Accept-Encoding")             // the pages are read here
	r.Header.Del("X-Trino-Query-Data-Encoding") // or the rows would come from somewhere else
	f.proxy.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), flightKey{}, fl)))
}

func (f *Front) move(ctx context.Context, fl *flight) *Result {
	ctx, end := context.WithTimeout(ctx, duckTime)
	defer end()
	got, err := f.Duck.run(ctx, fl.duck, fl.plan.Columns)
	if err != nil {
		slog.Warn("a query went to Trino after all", "query", fl.plan.Print, "why", err)
		f.Policy.Tell(Event{Kind: "fell_back", Print: fl.plan.Print, Why: err.Error()})
		return nil
	}
	f.Policy.Tell(Event{Kind: "moved", Print: fl.plan.Print, USD: fl.plan.MoveUSD, DuckMS: time.Since(fl.began).Milliseconds()})
	return got
}

func (f *Front) keep(fl *flight, got *Result) {
	if fl.key != "" {
		f.kept.put(fl.key, got, time.Duration(fl.plan.ReuseSeconds)*time.Second)
	}
}

// needsTrino reports whether the client asked for more than the text says.
func needsTrino(h http.Header) bool {
	tx := h.Get("X-Trino-Transaction-Id")
	return (tx != "" && !strings.EqualFold(tx, "NONE")) || h.Get("X-Trino-Prepared-Statement") != "" ||
		h.Get("X-Trino-Extra-Credential") != ""
}

// sameClock: DuckDB runs in UTC, and what a time with a zone means depends on the client's zone.
func sameClock(h http.Header, tables Tables) string {
	if h.Get("X-Trino-Session") != "" || h.Get("X-Trino-Role") != "" || h.Get("X-Trino-Path") != "" {
		return "the client set session properties, a role or a path"
	}
	switch strings.ToUpper(h.Get("X-Trino-Time-Zone")) {
	case "", "UTC", "ETC/UTC", "Z", "GMT":
		return ""
	}
	if tables.zoned() {
		return "a table holds times with a zone, and the client is not in UTC"
	}
	return ""
}

// Result is a whole answer. Rows are as Trino writes them.
type Result struct {
	Columns json.RawMessage
	Rows    []json.RawMessage
}

func (r *Result) size() (n int64) {
	n = int64(len(r.Columns))
	for _, row := range r.Rows {
		n += int64(len(row)) + 24
	}
	return n
}
