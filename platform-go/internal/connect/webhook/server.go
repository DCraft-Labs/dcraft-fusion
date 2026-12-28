package webhook

import (
	"cmp"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"dcraft/platform/internal/connect/appkit"
)

// registry holds the endpoints that are being read in this process.
type registry struct {
	mu     sync.Mutex
	all    map[string]*endpoint // by path: "<address>/<name>", or only "<name>" for a source from before
	failed map[string]int       // by path: how often in a row events could not be stored
}

var hooks = &registry{all: map[string]*endpoint{}, failed: map[string]int{}}

// stored notes whether events could be stored and returns the number of failures in a row.
func (r *registry) stored(path string, ok bool) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.failed[path]++; ok {
		delete(r.failed, path)
	}
	return r.failed[path]
}

func (r *registry) add(e *endpoint) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	// The control plane gives every path to one source. A path can still be held by a source that is just ending.
	for _, p := range e.paths() {
		if r.all[p] != nil {
			return errors.New("the address is still held by a reader that is ending")
		}
	}
	for _, p := range e.paths() {
		r.all[p] = e
	}
	return nil
}

func (r *registry) remove(e *endpoint) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, p := range e.paths() {
		if r.all[p] == e {
			delete(r.all, p)
		}
	}
}

func (r *registry) get(path string) *endpoint {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.all[path]
}

var started struct {
	sync.Mutex
	on bool
}

// listen opens the port once, when the first webhook source is read.
func listen() error {
	started.Lock()
	defer started.Unlock()
	if started.on {
		return nil
	}
	l, err := net.Listen("tcp", cmp.Or(os.Getenv("CONNECT_WEBHOOK_LISTEN"), ":8184"))
	if err != nil {
		return fmt.Errorf("the port for webhooks cannot be opened: %w", err)
	}
	server := &http.Server{Handler: handler(), ReadHeaderTimeout: 10 * time.Second, ReadTimeout: 30 * time.Second,
		WriteTimeout: 90 * time.Second, IdleTimeout: time.Minute, MaxHeaderBytes: 32 << 10}
	started.on = true
	go func() {
		_ = server.Serve(l)
		started.Lock()
		started.on = false
		started.Unlock()
	}()
	return nil
}

const patient = 45 * time.Second

func handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /hooks/{address}/{name}", func(w http.ResponseWriter, r *http.Request) {
		receive(w, r, r.PathValue("address")+"/"+r.PathValue("name"))
	})
	mux.HandleFunc("POST /hooks/{name}", func(w http.ResponseWriter, r *http.Request) {
		receive(w, r, r.PathValue("name"))
	})
	return mux
}

// later asks the sender to deliver again. An event is never confirmed before it is stored.
func later(w http.ResponseWriter) {
	w.Header().Set("Retry-After", "30")
	http.Error(w, "try again later", http.StatusServiceUnavailable)
}

func receive(w http.ResponseWriter, r *http.Request, path string) {
	refuse := func() { http.Error(w, "not accepted", http.StatusUnauthorized) }
	e := hooks.get(path)
	if e == nil { // perhaps only not read yet, after a start. A refusal would make some senders drop the event
		later(w)
		return
	}
	in, err := e.body(w, r)
	var ev *event
	stored := false
	defer func() {
		if ev == nil || stored {
			in.free()
			return
		}
		go func() { // the event still waits in memory, although its sender got an answer
			select {
			case <-ev.done:
			case <-e.gone:
			}
			in.free()
		}()
	}()
	raw := in.bytes
	var large *http.MaxBytesError
	switch {
	case errors.As(err, &large):
		http.Error(w, "the event is too large", http.StatusRequestEntityTooLarge)
		return
	case errors.Is(err, errFull):
		later(w)
		return
	case errors.Is(err, errSlow):
		http.Error(w, "the request was too slow", http.StatusRequestTimeout)
		return
	case err != nil:
		http.Error(w, "the request broke off", http.StatusBadRequest)
		return
	}
	body, now := string(raw), time.Now()
	id, err := e.verify(r.Header, body, now)
	if err != nil {
		refuse()
		return
	}
	if e.scheme == slack && challenge(w, raw) {
		return
	}
	rows, err := e.rows(in, id, body, r.Header, now)
	if err != nil {
		later(w)
		return
	}
	next := &event{rows: rows, done: make(chan error, 1)}
	wait := time.NewTimer(patient)
	defer wait.Stop()
	select {
	case e.queue <- next:
		ev = next
	default:
		later(w)
		return
	}
	select {
	case err := <-ev.done:
		stored = true
		if err != nil {
			later(w)
			return
		}
		w.WriteHeader(http.StatusOK)
	case <-e.gone:
		// It may have been stored just now. A second delivery gives the same row.
		later(w)
	case <-wait.C:
		later(w)
	case <-r.Context().Done():
	}
}

const (
	mostEntries = 10_000 // of a list that is split
	entryTakes  = 1 << 10
)

// rows makes one row of an event, or one for each entry of a list where the owner chose that. The key of an
// entry is that of the whole event with its place, so that a second delivery gives the same rows.
func (e *endpoint) rows(in *held, id, body string, h http.Header, now time.Time) ([]map[string]any, error) {
	whole := e.row(id, body, h, now)
	if start := strings.TrimLeft(body, " \t\r\n"); !e.split || !strings.HasPrefix(start, "[") {
		return []map[string]any{whole}, nil
	}
	if err := in.more(int64(min(strings.Count(body, ",")+1, mostEntries))*entryTakes + int64(len(body))); err != nil {
		return nil, err
	}
	entries, ok := entriesOf(body)
	if !ok {
		return []map[string]any{whole}, nil // stored as it is: nothing is lost
	}
	out := make([]map[string]any, len(entries))
	for i, one := range entries {
		out[i] = e.row(fmt.Sprintf("%v#%d", whole["event_id"], i+1), string(one), h, now)
	}
	return out, nil
}

// entriesOf stops at mostEntries: a body of a few MB can hold a million.
func entriesOf(body string) (out []json.RawMessage, ok bool) {
	d := json.NewDecoder(strings.NewReader(body))
	if _, err := d.Token(); err != nil {
		return nil, false
	}
	for d.More() {
		var one json.RawMessage
		if len(out) == mostEntries || d.Decode(&one) != nil {
			return nil, false
		}
		out = append(out, one)
	}
	if _, err := d.Token(); err != nil || len(out) == 0 {
		return nil, false
	}
	_, err := d.Token()
	return out, err == io.EOF
}

// row builds the event. Its key is the ID that the sender signed, or else a sum of the body, so
// that a repeated or replayed delivery is the same row and not a second one.
func (e *endpoint) row(id, body string, h http.Header, now time.Time) map[string]any {
	if id == "" {
		sum := sha256.Sum256([]byte(body))
		id = base64.RawURLEncoding.EncodeToString(sum[:12]) // enough for billions of events; a longer key halves the speed of PostgreSQL
	}
	kind := map[string]string{github: "X-GitHub-Event", shopify: "X-Shopify-Topic"}[e.scheme]
	text, encoding := body, "text"
	if !utf8.ValidString(body) || strings.ContainsRune(body, 0) {
		text, encoding = base64.StdEncoding.EncodeToString([]byte(body)), "base64"
	}
	var named struct{ Type string }
	if kind != "" {
		named.Type = h.Get(kind)
	} else if json.Unmarshal([]byte(body), &named) != nil {
		named.Type = ""
	}
	return map[string]any{"event_id": id, "received_at": appkit.Stamp(now), "event_type": short(named.Type),
		"content_type": short(h.Get("Content-Type")), "body": text, "body_encoding": encoding}
}

func short(s string) any {
	if len(s) > 200 || !utf8.ValidString(s) {
		return nil
	}
	return appkit.Text(s)
}

// challenge answers the question with which Slack tests a new address.
func challenge(w http.ResponseWriter, body []byte) bool {
	var q struct{ Type, Challenge string }
	if json.Unmarshal(body, &q) != nil || q.Type != "url_verification" {
		return false
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	_, _ = io.WriteString(w, q.Challenge)
	return true
}
