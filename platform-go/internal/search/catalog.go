package search

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/url"
	"sync"
	"time"

	"dcraft/platform/internal/connect"
	"dcraft/platform/internal/connect/vectors"
	"dcraft/platform/internal/cp"
)

// Collection is one table with documents that may be searched, as the control plane sends it.
type Collection struct {
	ID           string           `json:"collection_id"`
	Name         string           `json:"name"`
	About        string           `json:"description"`
	Store        string           `json:"connector_type"`
	Destination  string           `json:"destination_id"`
	Settings     connect.Settings `json:"settings"` // with passwords: never log or return them
	Schema       string           `json:"schema"`
	Table        string           `json:"table"`
	PerMinute    int              `json:"per_minute"`
	LogQuestions bool             `json:"log_questions"`
}

const (
	catalogOld = 5 * time.Minute // without news for so long, a collection could be switched off by now
	readerOld  = time.Minute     // then the notes about the table are read again
	readerIdle = 3 * time.Minute
)

// Catalog knows the collections and keeps their stores open.
type Catalog struct {
	CP   *cp.Client
	Bank string
	Open func(ctx context.Context, c *Collection, next bool) (*vectors.Reader, error) // for tests; nil is vectors.OpenReader

	mu      sync.Mutex
	byName  map[string]*Collection
	heard   time.Time
	readers map[[32]byte]*shared
}

// shared is a reader that several questions use. It is closed when the last one is done.
type shared struct {
	ready        chan struct{} // closed once reader or err is set
	reader       *vectors.Reader
	err          error
	users        int
	dropped      bool
	opened, used time.Time
}

// Follow keeps the list up to date until ctx ends.
func (c *Catalog) Follow(ctx context.Context, every time.Duration) {
	for {
		if err := c.Refresh(ctx); err != nil && ctx.Err() == nil {
			slog.Error("could not read the list of collections", "err", err)
		}
		c.sweep()
		select {
		case <-ctx.Done():
			return
		case <-time.After(every):
		}
	}
}

func (c *Catalog) Refresh(ctx context.Context) error {
	path := "/search/collections"
	if c.Bank != "" {
		path += "?bank_id=" + url.QueryEscape(c.Bank)
	}
	var list []*Collection
	if _, err := c.CP.Do(ctx, http.MethodGet, path, nil, nil, &list); err != nil {
		return err
	}
	c.Set(list)
	return nil
}

// Set replaces the list.
func (c *Catalog) Set(list []*Collection) {
	byName := make(map[string]*Collection, len(list))
	for _, x := range list {
		byName[x.Name] = x
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.byName, c.heard = byName, time.Now()
}

// List returns the collections, or false when the list is missing or too old to be trusted.
func (c *Catalog) List() (map[string]*Collection, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.byName, time.Since(c.heard) < catalogOld
}

// Reader opens a collection or shares one that is open. Call done when the question is answered.
func (c *Catalog) Reader(ctx context.Context, x *Collection, next bool) (r *vectors.Reader, done func(), err error) {
	raw, err := json.Marshal([]any{x.Store, x.Settings, x.Schema, x.Table, next})
	if err != nil {
		return nil, nil, err
	}
	key := sha256.Sum256(raw)
	c.mu.Lock()
	s := c.readers[key]
	if s == nil || time.Since(s.opened) > readerOld {
		if s != nil {
			c.drop(key, s)
		}
		if c.readers == nil {
			c.readers = map[[32]byte]*shared{}
		}
		s = &shared{ready: make(chan struct{}), opened: time.Now()}
		c.readers[key] = s
		go func() {
			// Not the context of this question: others may wait for the same reader.
			octx, stop := context.WithTimeout(context.Background(), 20*time.Second)
			defer stop()
			r, err := c.open(octx, x, next)
			c.mu.Lock()
			defer c.mu.Unlock()
			s.reader, s.err = r, err
			close(s.ready)
			if err != nil && c.readers[key] == s {
				delete(c.readers, key) // the next question tries again
			}
			s.closeIfUnused()
		}()
	}
	s.users++
	s.used = time.Now()
	c.mu.Unlock()
	done = func() {
		c.mu.Lock()
		defer c.mu.Unlock()
		s.users--
		s.closeIfUnused()
	}
	select {
	case <-s.ready:
	case <-ctx.Done():
		done()
		return nil, nil, ctx.Err()
	}
	if s.err != nil {
		done()
		return nil, nil, s.err
	}
	return s.reader, done, nil
}

func (c *Catalog) open(ctx context.Context, x *Collection, next bool) (*vectors.Reader, error) {
	if c.Open != nil {
		return c.Open(ctx, x, next)
	}
	return vectors.OpenReader(ctx, x.Store, x.Settings, x.Schema, x.Table, next)
}

func (c *Catalog) drop(key [32]byte, s *shared) {
	delete(c.readers, key)
	s.dropped = true
	s.closeIfUnused()
}

func (s *shared) closeIfUnused() {
	if s.dropped && s.users == 0 && s.reader != nil {
		r := s.reader
		s.reader = nil
		go func() { _ = r.Close() }()
	}
}

func (c *Catalog) sweep() {
	c.mu.Lock()
	defer c.mu.Unlock()
	for key, s := range c.readers {
		if s.users == 0 && time.Since(s.used) > readerIdle {
			c.drop(key, s)
		}
	}
}
