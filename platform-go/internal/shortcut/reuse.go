package shortcut

import (
	"container/list"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"
)

// store keeps results in memory only, so nothing is left of them after MaxKept, or after a restart.
type store struct {
	mu    sync.Mutex
	most  int64
	size  int64
	order *list.List // newest use first
	by    map[string]*list.Element
}

// MaxKept is the longest a result is kept, whatever the settings say. A table from which a person
// was erased has a new version, so its old results are never given out again; after this time they are gone too.
const MaxKept = time.Hour

type entry struct {
	key  string
	got  *Result
	size int64
	ends time.Time
}

func newStore(most int64) *store {
	s := &store{most: most, order: list.New(), by: map[string]*list.Element{}}
	go func() {
		for range time.Tick(time.Minute) {
			s.sweep(time.Now())
		}
	}()
	return s
}

func (s *store) sweep(now time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, e := range s.by {
		if now.After(e.Value.(*entry).ends) {
			s.drop(e)
		}
	}
}

func (s *store) drop(e *list.Element) {
	v := s.order.Remove(e).(*entry)
	delete(s.by, v.key)
	s.size -= v.size
}

func (s *store) get(key string) *Result {
	s.mu.Lock()
	defer s.mu.Unlock()
	e := s.by[key]
	if e == nil {
		return nil
	}
	if time.Now().After(e.Value.(*entry).ends) {
		s.drop(e)
		return nil
	}
	s.order.MoveToFront(e)
	return e.Value.(*entry).got
}

func (s *store) put(key string, got *Result, keep time.Duration) bool {
	v := &entry{key, got, got.size(), time.Now().Add(min(keep, MaxKept))}
	if v.size > s.most/4 {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if e := s.by[key]; e != nil {
		s.drop(e)
	}
	for s.size+v.size > s.most {
		s.drop(s.order.Back())
	}
	s.by[key] = s.order.PushFront(v)
	s.size += v.size
	return true
}

// These say who asks and why, and change no result. Every other X-Trino header is part of the key.
var sayNothing = []string{"X-Trino-Source", "X-Trino-Trace-Token", "X-Trino-Client-Info", "X-Trino-Client-Tags", "X-Trino-Query-Data-Encoding"}

// keyOf joins the text with its masks and row filters, the versions of the tables, the session
// and, unless results are shared, the user.
func keyOf(h http.Header, sql, versions string, shared bool) string {
	parts := []string{sql, versions}
	for name, values := range h {
		if !strings.HasPrefix(name, "X-Trino-") || slices.Contains(sayNothing, name) || (shared && name == "X-Trino-User") {
			continue
		}
		parts = append(parts, name+"="+strings.Join(values, "\x01"))
	}
	if !shared {
		parts = append(parts, "login="+h.Get("Authorization"))
	}
	slices.Sort(parts[2:])
	sum := sha256.New()
	for _, p := range parts {
		fmt.Fprintf(sum, "%d:%s", len(p), p) // with the length, so that no two lists look alike
	}
	return string(sum.Sum(nil))
}

// reply writes a whole answer as the first and only page.
func reply(w http.ResponseWriter, r *http.Request, got *Result) {
	id := "shortcut_" + strings.ToLower(rand.Text())
	page := map[string]any{"id": id, "infoUri": "http://" + r.Host + "/ui/query.html?" + id, "columns": got.Columns, "warnings": []any{},
		"stats": map[string]any{"state": "FINISHED", "queued": false, "scheduled": true, "progressPercentage": 100.0, "nodes": 0, "totalSplits": 0,
			"queuedSplits": 0, "runningSplits": 0, "completedSplits": 0, "cpuTimeMillis": 0, "wallTimeMillis": 0, "queuedTimeMillis": 0,
			"elapsedTimeMillis": 0, "processedRows": 0, "processedBytes": 0, "physicalInputBytes": 0, "peakMemoryBytes": 0, "spilledBytes": 0}}
	if len(got.Rows) > 0 {
		page["data"] = got.Rows
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(page)
}
