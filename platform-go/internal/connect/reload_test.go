package connect

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"dcraft/platform/internal/contract"
	"dcraft/platform/internal/cp"
)

func (b *bench) has(f *Feed, want string) {
	b.Helper()
	var state json.RawMessage
	found, err := f.State(&state)
	b.ok(err)
	if !found {
		state = nil
	}
	if string(state) != want {
		b.Fatalf("the source starts with %q, want %q", state, want)
	}
}

func TestReloadKeepsThePosition(t *testing.T) {
	b := newBench(t)
	f := b.start("", "a t")
	b.done(f, "t")
	b.save(f)
	b.rdb.FlushDB(context.Background())
	f = b.start("again", "a t")
	b.has(f, "1") // so that rows deleted until now are deleted in the copies too
	if !f.saved.Kept || f.isLoaded(f.a.Tables[0]) {
		t.Fatal("the table must be loaded again, with the old position")
	}
	b.done(f, "t")
	b.save(f)
	b.got("a", "begin(t,true,2) complete")
	if f = b.start("again", "a t"); f.saved.Kept {
		t.Fatal("the reload is over, so a lost position must not start another one")
	}
}

func TestTheNextCopyOfASourceNobodyFollows(t *testing.T) {
	b := newBench(t)
	begin := func(tag string) *Feed {
		f := b.start("", "a t")
		a := f.a
		a.Once, a.State, a.Epoch = true, b.state, b.epoch
		a.Tables[0].Routes[0].Reload = tag
		f, err := newFeed(b.cp, b.rdb, a, func() {})
		b.ok(err)
		b.ok(f.Schema(context.Background(), Table{Schema: "s", Name: "t", Keys: []string{"id"}, Columns: []Column{{Name: "id", Type: Long}}}))
		return f
	}
	f := begin("")
	b.has(f, "")
	b.save(f) // halfway
	b.has(begin(""), "1")
	b.done(f, "t")
	b.save(f)
	b.rdb.FlushDB(context.Background())
	f = begin("next")
	b.has(f, "")
	if f.Safe() != (contract.Pos{}) || f.isLoaded(f.a.Tables[0]) {
		t.Fatal("it must begin at a new place, with all rows")
	}
	b.done(f, "t")
	b.save(f)
	b.got("a", "begin(t,true,2) complete")
}

func TestReloadDuringAReload(t *testing.T) {
	b := newBench(t)
	f := b.start("", "a t")
	b.done(f, "t")
	b.save(f)
	f = b.start("one", "a t")
	b.load(f, "t", 1)
	b.save(f)
	f = b.start("two", "a t")
	if !f.isLoaded(f.a.Tables[0]) { // the source voids its half load
		t.Fatal("the second reload must not go on with the first")
	}
	b.save(f)
	b.rdb.FlushDB(context.Background())
	if f = b.start("two", "a t"); f.isLoaded(f.a.Tables[0]) || !f.saved.Kept {
		t.Fatal("the table must be loaded from its beginning now")
	}
	b.done(f, "t")
	b.save(f)
	b.got("a", "begin(t,true,3) complete")
}

// forgetful has lost the log behind every saved position.
type forgetful struct{ reads chan bool }

func (forgetful) Check(context.Context) error               { return nil }
func (forgetful) Discover(context.Context) ([]Table, error) { return nil, nil }
func (forgetful) Close() error                              { return nil }
func (g forgetful) Read(ctx context.Context, f *Feed) error {
	var at int
	found, err := f.State(&at)
	if err != nil {
		return err
	}
	g.reads <- found
	if found {
		return Lost(errors.New("the log is gone. Load this source again"))
	}
	<-ctx.Done()
	return ctx.Err()
}

func TestLostPosition(t *testing.T) {
	b := newBench(t)
	g := forgetful{make(chan bool, 10)}
	RegisterSource("forgetful", func(context.Context, Settings) (Source, error) { return g, nil })
	f := b.start("", "a t", "c t")
	b.done(f, "t")
	b.save(f)
	var mu sync.Mutex
	state, epoch, alerts, reload := b.state, b.epoch, 0, ""
	plane := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		var in struct {
			State json.RawMessage `json:"state"`
			Epoch uint64          `json:"epoch"`
		}
		_ = json.NewDecoder(r.Body).Decode(&in)
		switch path := r.URL.Path; {
		case path == "/api/v1/internal/lake/alerts":
			alerts++
		case r.Method == http.MethodPut:
			state, epoch = in.State, in.Epoch
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"state": state, "epoch": epoch, "schema_id": 7})
	}))
	defer plane.Close()
	once := func() error {
		mu.Lock()
		a := assignment{SourceID: "src", Kind: "forgetful", State: state, Epoch: epoch, Reload: reload,
			Tables: []assigned{{Schema: "s", Name: "t", Routes: []route{{ConnectionID: "a"}, {ConnectionID: "c"}}}}}
		mu.Unlock()
		ctx, stop := context.WithTimeout(context.Background(), time.Second)
		defer stop()
		return (&Reader{CP: cp.New(plane.URL, "x"), Redis: b.rdb}).once(ctx, a, func() {})
	}
	if err := once(); !isLost(err) || !isFatal(err) || !<-g.reads || alerts != 0 {
		t.Fatalf("without a reload the source must stop and keep its position: %v, %d alerts", err, alerts)
	}
	reload = "again"
	if err := once(); err != errAgain || !<-g.reads || alerts != 2 || epoch <= b.epoch {
		t.Fatalf("a reload must start over and tell both connections: %v, %d alerts, epoch %d", err, alerts, epoch)
	}
	if err := once(); !errors.Is(err, context.DeadlineExceeded) || <-g.reads {
		t.Fatalf("the source must begin without a position: %v", err)
	}
	var s saved
	b.ok(json.Unmarshal(state, &s))
	if s.Kept || s.Safe.Compare(contract.Pos{}) != 0 {
		t.Fatalf("still has the old position: %+v", s)
	}
}
