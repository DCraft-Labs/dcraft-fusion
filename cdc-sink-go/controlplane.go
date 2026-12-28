package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

// controlPlane is the client for the control plane's internal API. A nil client means the sink runs without one.
type controlPlane struct {
	base, token string
	http        *http.Client
}

func newControlPlane() *controlPlane {
	base := os.Getenv("CONTROL_PLANE_URL")
	if base == "" {
		return nil
	}
	return &controlPlane{base: strings.TrimRight(base, "/") + "/api/v1/internal", token: os.Getenv("WORKER_SHARED_SECRET"),
		http: &http.Client{Timeout: 15 * time.Second}}
}

var errNoControlPlane = errors.New("CONTROL_PLANE_URL is not set")

// do sends one request and returns the HTTP status. in and out may be nil.
func (c *controlPlane) do(ctx context.Context, method, path string, in, out any) (int, error) {
	if c == nil {
		return 0, errNoControlPlane
	}
	var body io.Reader
	if in != nil {
		raw, err := json.Marshal(in)
		if err != nil {
			return 0, err
		}
		body = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.base+path, body)
	if err != nil {
		return 0, err
	}
	req.Header.Set("X-Worker-Token", c.token)
	req.Header.Set("Content-Type", "application/json")
	res, err := c.http.Do(req)
	if err != nil {
		return 0, err
	}
	defer res.Body.Close()
	if res.StatusCode >= 400 {
		msg, _ := io.ReadAll(io.LimitReader(res.Body, 512))
		return res.StatusCode, fmt.Errorf("control plane %s %s: %s: %s", method, path, res.Status, msg)
	}
	if out == nil {
		_, _ = io.Copy(io.Discard, res.Body)
		return res.StatusCode, nil
	}
	return res.StatusCode, json.NewDecoder(res.Body).Decode(out)
}

// SourceColumn is one column of a declared schema.
type SourceColumn struct {
	Name      string `json:"name"`
	Type      string `json:"type"`
	Precision *int   `json:"precision"`
	Scale     *int   `json:"scale"`
}

// schemas keeps column lists by schema_id. A list never changes, so each one is fetched once.
type schemas struct {
	cp   *controlPlane
	mu   sync.Mutex
	byID map[int64][]SourceColumn
}

func (s *schemas) get(ctx context.Context, id int64) ([]SourceColumn, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if cols, ok := s.byID[id]; ok {
		return cols, nil
	}
	var out struct {
		Columns []SourceColumn `json:"columns"`
	}
	code, err := s.cp.do(ctx, http.MethodGet, "/table-schemas/"+strconv.FormatInt(id, 10), nil, &out)
	if code == http.StatusNotFound {
		return nil, &badMessage{task: anyTask, err: errors.New("its schema_id is not known")}
	}
	if err != nil {
		return nil, fmt.Errorf("columns of schema %d: %w", id, err)
	}
	s.byID[id] = out.Columns
	return out.Columns, nil
}

// alerts tells people about problems that do not stop the sink. The same problem is reported again only after
// alertEvery, with the number of times it happened. Texts must not hold values from the data.
type alerts struct {
	cp   *controlPlane
	conn string
	mu   sync.Mutex
	open map[string]*alert
}

type alert struct {
	kind, severity, title, message string
	count                          int
	total                          bool // count is how many there are now, not how many more
	sent                           time.Time
}

const alertEvery = 30 * time.Minute

func newAlerts(ctx context.Context, cp *controlPlane, conn string) *alerts {
	a := &alerts{cp: cp, conn: conn, open: map[string]*alert{}}
	go func() {
		for t := time.NewTicker(5 * time.Second); ; {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				a.flush(ctx)
			}
		}
	}()
	return a
}

func (a *alerts) raise(kind, severity, title, message string, count int) {
	a.mu.Lock()
	defer a.mu.Unlock()
	al := a.open[kind+title]
	if al == nil {
		al = &alert{kind: kind, severity: severity, title: title}
		a.open[kind+title] = al
		log.Printf("[ALERT] conn %s: %s: %s", a.conn, title, message)
	}
	al.message, al.count = message, al.count+count
}

// state reports how many problems of a kind there are now.
func (a *alerts) state(kind, severity, title, message string, count int) {
	a.raise(kind, severity, title, message, count)
	a.mu.Lock()
	defer a.mu.Unlock()
	al := a.open[kind+title]
	al.count, al.total = count, true
}

func (a *alerts) flush(ctx context.Context) {
	if a.cp == nil {
		return
	}
	a.mu.Lock()
	var due []*alert
	for key, al := range a.open {
		switch {
		case time.Since(al.sent) < alertEvery:
		case al.count > 0:
			due = append(due, al)
		default:
			delete(a.open, key)
		}
	}
	a.mu.Unlock()
	for _, al := range due {
		a.mu.Lock()
		n, body := al.count, map[string]any{"connection_id": a.conn, "alert_type": al.kind, "severity": al.severity,
			"title": al.title, "message": al.message, "context": map[string]any{"count": al.count, "total": al.total}}
		a.mu.Unlock()
		if _, err := a.cp.do(ctx, http.MethodPost, "/lake/alerts", body, nil); err != nil {
			log.Printf("conn %s: alert not delivered, trying again: %v", a.conn, err)
			return
		}
		a.mu.Lock()
		al.count, al.sent = al.count-n, time.Now()
		a.mu.Unlock()
	}
}
