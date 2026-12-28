package main

// Keeps erased people out of the lake ("do not load again", contract/README.md section 3).
//
// The list of person hashes comes from the control plane and is held in memory. It may be used only for the time the
// control plane allows: an erasure starts deleting after that time, so no batch checked against an older list can
// still be committed by then. Without a valid list the connection stops writing; its entries stay in Redis.
//
//	first-load rows of an erased person   dropped
//	live changes of an erased person      not written, counted and reported (this raises an alert); the row they
//	                                      changed is deleted, because the lake would otherwise keep its old version

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/apache/iceberg-go"

	"cdcsink/keys"
)

const (
	suppressRefresh   = 10 * time.Second
	suppressRetry     = 2 * time.Second
	minPersonKeyBytes = 32
)

var errRefiltered = errors.New("a person was erased, or other columns are to be encrypted, since this batch was prepared; preparing it again")

type personHash [sha256.Size]byte

// tablePeople is the list for one table. It is never changed after loading.
type tablePeople struct {
	field     string // where the source row holds the person; empty when the control plane cannot tell any more
	people    map[personHash]struct{}
	signature string // same signature = same list
}

type peopleList struct {
	tables map[string]*tablePeople
	sealed map[string]*keys.Plan // columns that are stored encrypted, by table; see seal.go
	writes map[string]bool       // what this connection writes, as the control plane knows it; nil: nobody is on the list
	until  time.Time
}

type heldKey struct{ table, person string }

type Suppressor struct {
	conn, base, token, reader string
	key                       []byte
	columns                   *schemas // the declared types: how a value is written depends on them
	off                       bool
	step                      time.Duration
	onError                   func(error)
	http                      *http.Client

	mu      sync.Mutex
	list    *peopleList
	loadErr error
	met     map[string]bool        // tables that a list was loaded for after their name was first seen
	checked map[*TableBatch]string // signature each batch in the pipeline was checked against
	held    map[heldKey]int        // not yet reported
}

// NewSuppressor starts keeping the list for one connection up to date. SINK_SUPPRESSION=off is for benchmarks without
// a control plane only.
func NewSuppressor(ctx context.Context, conn string, columns *schemas, step time.Duration, onError func(error)) *Suppressor {
	host, _ := os.Hostname()
	s := &Suppressor{conn: conn, columns: columns, base: strings.TrimRight(os.Getenv("CONTROL_PLANE_URL"), "/"), token: os.Getenv("WORKER_SHARED_SECRET"),
		reader: "cdc-sink-go/" + host, key: []byte(os.Getenv("PERSON_HASH_KEY")), off: os.Getenv("SINK_SUPPRESSION") == "off",
		step: step, onError: onError, http: &http.Client{Timeout: 10 * time.Second},
		loadErr: errors.New("not loaded yet"), met: map[string]bool{}, checked: map[*TableBatch]string{}, held: map[heldKey]int{}}
	if s.off {
		log.Printf("conn %s: WARNING: SINK_SUPPRESSION=off: erased people are NOT kept out", conn)
		return s
	}
	s.refresh(ctx)
	go func() {
		t := time.NewTicker(suppressRefresh)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				s.refresh(ctx)
			}
		}
	}()
	return s
}

// Filter removes erased people from a new batch. It returns only when that is done and reported.
func (s *Suppressor) Filter(tables map[string]*TableBatch) {
	if !s.off {
		s.apply(tables, 0)
	}
}

// BeforeCommit checks a prepared batch again, because someone may have been erased since Filter. On an error the
// batch no longer holds that person, but its files do: prepare it again.
func (s *Suppressor) BeforeCommit(tables map[string]*TableBatch) error {
	if s.off {
		return nil
	}
	if s.apply(tables, s.step) { // the commit may take this long
		return errRefiltered
	}
	s.mu.Lock()
	for _, tb := range tables {
		delete(s.checked, tb)
	}
	s.mu.Unlock()
	return nil
}

// apply waits for a list that stays valid for `need`, then filters every table it was not yet used on.
func (s *Suppressor) apply(tables map[string]*TableBatch, need time.Duration) (changed bool) {
	for {
		list, err := s.current(need)
		if err == nil && s.isNew(list, tables) {
			if err = s.refresh(context.Background()); err == nil {
				s.meet(tables)
				list, err = s.current(need)
			}
		}
		if err == nil {
			err = s.usable(list, tables)
		}
		kinds := map[*TableBatch]valueKind{}
		for _, tb := range tables {
			if p := list.of(tb); err == nil && p != nil {
				kinds[tb], err = s.kindOf(tb.SchemaID, p.field, ofText)
			}
		}
		if err == nil {
			for _, tb := range tables {
				if plan := list.sealed[tableKey(tb)]; !samePlan(tb.Seal, plan) {
					tb.Seal, changed = plan, true
				}
				changed = s.filterTable(list, tb, kinds[tb]) || changed
			}
			if err = s.reportHeld(); err == nil {
				return changed
			}
		}
		s.onError(fmt.Errorf("writing stopped to keep erased people out: %w", err))
		log.Printf("conn %s: writing stopped to keep erased people out: %v", s.conn, err)
		time.Sleep(suppressRetry)
	}
}

func (s *Suppressor) current(need time.Duration) (*peopleList, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.list != nil && time.Now().Add(need).Before(s.list.until) {
		return s.list, nil
	}
	if s.loadErr != nil {
		return nil, fmt.Errorf("the do-not-load list is not available: %w", s.loadErr)
	}
	return nil, fmt.Errorf("the do-not-load list is too old for a step of %v; SINK_STEP_TIMEOUT_S must be well below the time the control plane allows", need)
}

// isNew tells whether a table got its name after the list was made. The control plane carries the people of the old
// name over when it is asked, so the list has to be loaded again before the first row is written.
func (s *Suppressor) isNew(list *peopleList, tables map[string]*TableBatch) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, tb := range tables {
		if key := tableKey(tb); list.writes != nil && !list.writes[key] && list.tables[key] == nil && !s.met[key] {
			return true
		}
	}
	return false
}

func (s *Suppressor) meet(tables map[string]*TableBatch) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, tb := range tables {
		s.met[tableKey(tb)] = true
	}
}

func tableKey(tb *TableBatch) string { return strings.ToLower(tb.Schema + "." + tb.Table) }

func (s *Suppressor) usable(list *peopleList, tables map[string]*TableBatch) error {
	for _, tb := range tables {
		p := list.of(tb)
		switch {
		case p == nil:
		case len(s.key) < minPersonKeyBytes:
			return fmt.Errorf("people were erased from %s, but PERSON_HASH_KEY is not set to at least %d characters", tableKey(tb), minPersonKeyBytes)
		case p.field == "":
			return fmt.Errorf("people were erased from %s, but its person key can no longer be read from the source rows; check its table rule and transform steps", tableKey(tb))
		}
	}
	return nil
}

func (l *peopleList) of(tb *TableBatch) *tablePeople {
	if l == nil {
		return nil
	}
	return l.tables[tableKey(tb)]
}

// kindOf tells how the values of the person column are written. unknown is for a schema the control plane does not
// know. That is no reason to wait: its rows are set aside.
func (s *Suppressor) kindOf(schemaID int64, field string, unknown valueKind) (valueKind, error) {
	if schemaID == 0 {
		return ofText, nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), s.http.Timeout)
	defer cancel()
	cols, err := s.columns.get(ctx, schemaID)
	if bad := (*badMessage)(nil); errors.As(err, &bad) {
		return unknown, nil
	}
	if err != nil {
		return ofText, err
	}
	i := slices.IndexFunc(cols, func(c SourceColumn) bool { return strings.EqualFold(c.Name, field) })
	if i < 0 {
		return ofText, nil // a field inside a nested value
	}
	switch t, _ := cols[i].icebergType(); t.(type) {
	case iceberg.BinaryType:
		return ofBytes, nil
	case iceberg.DecimalType, iceberg.Int32Type, iceberg.Int64Type, iceberg.Float32Type, iceberg.Float64Type:
		return ofNumbers, nil
	}
	return ofText, nil
}

func (s *Suppressor) filterTable(list *peopleList, tb *TableBatch, how valueKind) bool {
	name, p := tableKey(tb), list.of(tb)
	if p == nil {
		return false
	}
	s.mu.Lock()
	done := s.checked[tb] == p.signature
	s.checked[tb] = p.signature
	s.mu.Unlock()
	if done {
		return false
	}
	m := &personMatcher{mac: hmac.New(sha256.New, s.key), people: p.people, path: strings.Split(p.field, "."), whole: p.field, kind: how}
	personKey := slices.IndexFunc(tb.PrimaryKeys, func(k string) bool { return strings.EqualFold(k, p.field) }) // -1: not in the row key
	held := map[string]int{}
	kept, changed := tb.Events[:0], false
	for _, e := range tb.Events {
		if e.Op == 'D' {
			// A delete marker for this key would itself hold the person, and the row is gone or about to be erased.
			if personKey >= 0 {
				off, end := tb.keySpan(e, personKey)
				c := &scanner{s: tb.Raws[e.Task][:end], i: int(off)}
				m.found = ""
				if m.leaf(c); m.found != "" {
					changed = true
					continue
				}
			}
			kept = append(kept, e)
			continue
		}
		person := m.match(tb.Raws[e.Task][:e.End], int(e.Off))
		if person == "" {
			kept = append(kept, e)
			continue
		}
		changed = true
		if e.Snap {
			continue
		}
		held[person]++
		if personKey < 0 {
			e.Op, e.Off, e.End = 'D', 0, 0
			kept = append(kept, e)
		}
	}
	tb.Events = kept
	s.mu.Lock()
	for person, n := range held {
		s.held[heldKey{name, person}] += n
	}
	s.mu.Unlock()
	return changed
}

// ---------------------------------------------------------------- control plane

func (s *Suppressor) refresh(ctx context.Context) error {
	list, err := s.load(ctx)
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.loadErr = err; err == nil {
		s.list = list
	}
	return err
}

func (s *Suppressor) load(ctx context.Context) (*peopleList, error) {
	asked := time.Now() // the answer is at least as new as this moment
	var in struct {
		ValidFor int      `json:"valid_for_seconds"`
		Writes   []string `json:"writes"` // null: nobody is on the list
		Tables   map[string]struct {
			Field  *string  `json:"person_field"`
			People []string `json:"people"`
		} `json:"tables"`
		Sealed map[string]*keys.Plan `json:"sealed"`
	}
	q := url.Values{"connection_id": {s.conn}, "reader": {s.reader}}
	if err := s.call(ctx, http.MethodGet, "/suppressed?"+q.Encode(), nil, &in); err != nil {
		return nil, err
	}
	list := &peopleList{tables: make(map[string]*tablePeople, len(in.Tables)), until: asked.Add(time.Duration(in.ValidFor) * time.Second), sealed: in.Sealed}
	if in.Writes != nil {
		list.writes = make(map[string]bool, len(in.Writes))
		for _, name := range in.Writes {
			list.writes[name] = true
		}
	}
	for name, t := range in.Tables {
		if len(t.People) == 0 {
			continue
		}
		p := &tablePeople{people: make(map[personHash]struct{}, len(t.People))}
		if t.Field != nil {
			p.field = *t.Field
		}
		for _, person := range t.People {
			var h personHash
			if n, err := hex.Decode(h[:], []byte(person)); err != nil || n != len(h) {
				return nil, fmt.Errorf("the control plane sent a person hash that is not valid for %s", name)
			}
			p.people[h] = struct{}{}
		}
		slices.Sort(t.People)
		sum := sha256.Sum256([]byte(p.field + "\n" + strings.Join(t.People, "\n")))
		p.signature = string(sum[:])
		list.tables[name] = p
	}
	return list, nil
}

func (s *Suppressor) reportHeld() error {
	type item struct {
		Table  string `json:"table_ref"`
		Person string `json:"person_hash"`
		Count  int    `json:"count"`
	}
	const most = 5000 // per request
	for {
		s.mu.Lock()
		var items []item
		for k, n := range s.held {
			if items = append(items, item{k.table, k.person, n}); len(items) == most {
				break
			}
		}
		s.mu.Unlock()
		if len(items) == 0 {
			return nil
		}
		if err := s.call(context.Background(), http.MethodPost, "/held", map[string]any{"connection_id": s.conn, "held": items}, nil); err != nil {
			return fmt.Errorf("held changes could not be reported: %w", err)
		}
		s.mu.Lock()
		for _, it := range items {
			k := heldKey{it.Table, it.Person}
			if s.held[k] -= it.Count; s.held[k] <= 0 {
				delete(s.held, k)
			}
		}
		s.mu.Unlock()
	}
}

func (s *Suppressor) call(ctx context.Context, method, path string, in, out any) error {
	if s.base == "" {
		return errors.New("CONTROL_PLANE_URL is not set")
	}
	var body io.Reader
	if in != nil {
		raw, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, s.base+"/api/v1/internal/privacy"+path, body)
	if err != nil {
		return err
	}
	req.Header.Set("X-Worker-Token", s.token)
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	res, err := s.http.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode >= 300 {
		return fmt.Errorf("the control plane answered %s", res.Status)
	}
	if out == nil {
		_, _ = io.Copy(io.Discard, res.Body)
		return nil
	}
	return json.NewDecoder(res.Body).Decode(out)
}
