package shortcut

import (
	"bytes"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"
)

// flight is a query that Trino runs while we collect its pages.
type flight struct {
	plan     Plan
	sql      string
	versions string
	key      string // set when the result may be reused
	duck     string // set when the result is to be compared with DuckDB
	began    time.Time

	mu   sync.Mutex
	seen map[string]bool // addresses of pages; a page that is asked for twice ends the collecting
	got  Result
	size int64
}

type flightKey struct{}

// flights finds the query of a page by the ID in its address.
type flights struct {
	mu sync.Mutex
	by map[string]*flight
}

const mostFlights = 1000

func (f *flights) add(id string, fl *flight) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.by == nil {
		f.by = map[string]*flight{}
	}
	if len(f.by) >= mostFlights { // clients that went away
		for id, old := range f.by {
			if time.Since(old.began) > MaxKept {
				delete(f.by, id)
			}
		}
	}
	if len(f.by) < mostFlights {
		f.by[id] = fl
	}
}

func (f *flights) of(path string) (string, *flight) {
	parts := strings.Split(path, "/") // /v1/statement/executing/<id>/<slug>/<number>
	if len(parts) < 6 || parts[1] != "v1" || parts[2] != "statement" {
		return "", nil
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	return parts[4], f.by[parts[4]]
}

func (f *flights) end(id string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.by, id)
}

type page struct {
	ID      string            `json:"id"`
	NextURI string            `json:"nextUri"`
	Columns json.RawMessage   `json:"columns"`
	Data    []json.RawMessage `json:"data"`
	Error   json.RawMessage   `json:"error"`
	Stats   struct {
		State string `json:"state"`
	} `json:"stats"`
}

// watch sees every response of Trino and collects the pages of the queries we follow.
func (f *Front) watch(res *http.Response) error {
	req := res.Request
	fl, _ := req.Context().Value(flightKey{}).(*flight)
	id := ""
	if fl == nil {
		if id, fl = f.flights.of(req.URL.Path); fl == nil {
			return nil
		}
		if req.Method != http.MethodGet { // cancelled
			f.flights.end(id)
			return nil
		}
	}
	if res.StatusCode != http.StatusOK {
		if res.StatusCode != http.StatusServiceUnavailable { // the client then asks for the page again
			f.flights.end(id)
		}
		return nil
	}
	head, err := io.ReadAll(io.LimitReader(res.Body, 4*keptResult))
	if err != nil {
		return err
	}
	res.Body = struct {
		io.Reader
		io.Closer
	}{io.MultiReader(bytes.NewReader(head), res.Body), res.Body}
	var p page
	if json.Unmarshal(head, &p) != nil || len(p.Error) > 0 || p.Stats.State == "FAILED" || !fl.add(req.URL.Path, &p) {
		f.flights.end(cmpOr(id, p.ID))
		return nil
	}
	if p.NextURI != "" && p.Stats.State != "FINISHED" {
		if id == "" {
			f.flights.add(p.ID, fl)
		}
		return nil
	}
	f.flights.end(cmpOr(id, p.ID))
	f.finished(fl)
	return nil
}

func cmpOr(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

func (fl *flight) add(path string, p *page) bool {
	fl.mu.Lock()
	defer fl.mu.Unlock()
	if fl.seen == nil {
		fl.seen = map[string]bool{}
	}
	if fl.seen[path] {
		return false
	}
	fl.seen[path] = true
	if len(p.Columns) > 0 {
		fl.got.Columns = p.Columns
	}
	for _, row := range p.Data {
		fl.size += int64(len(row))
	}
	fl.got.Rows = append(fl.got.Rows, p.Data...)
	return fl.size <= keptResult
}

func (f *Front) finished(fl *flight) {
	got := &fl.got
	if len(got.Columns) == 0 {
		return
	}
	f.keep(fl, got)
	if fl.duck == "" {
		return
	}
	took := time.Since(fl.began)
	select {
	case f.work <- func() { f.compare(fl, got, took) }:
	default:
		slog.Info("no comparison: others are waiting", "query", fl.plan.Print)
	}
}
