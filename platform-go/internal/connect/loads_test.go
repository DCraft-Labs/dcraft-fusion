package connect

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"

	"dcraft/platform/internal/contract"
	"dcraft/platform/internal/cp"
)

// bench runs feeds of one source against a real Redis and keeps what was saved between them.
type bench struct {
	*testing.T
	rdb    *redis.Client
	cp     *cp.Client
	state  json.RawMessage
	epoch  uint64
	alerts int
}

func newBench(t *testing.T) *bench {
	at := os.Getenv("CONNECT_TEST_REDIS")
	if at == "" {
		t.Skip("CONNECT_TEST_REDIS is not set")
	}
	opt, err := redis.ParseURL(at)
	if err != nil {
		t.Fatal(err)
	}
	b := &bench{T: t, rdb: redis.NewClient(opt), epoch: 1}
	b.rdb.FlushDB(context.Background())
	plane := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			State json.RawMessage `json:"state"`
			Epoch uint64          `json:"epoch"`
		}
		_ = json.NewDecoder(r.Body).Decode(&in)
		switch {
		case strings.HasSuffix(r.URL.Path, "/state"):
			b.state, b.epoch = in.State, in.Epoch
		case strings.HasSuffix(r.URL.Path, "/lake/alerts"):
			b.alerts++
		}
		_, _ = w.Write([]byte(`{"schema_id": 7}`))
	}))
	t.Cleanup(plane.Close)
	b.cp = cp.New(plane.URL, "x")
	return b
}

// start is a new start of the source with these "connection table" pairs.
func (b *bench) start(reload string, pairs ...string) *Feed {
	b.Helper()
	a := assignment{SourceID: "src", Kind: "x", Reload: reload, State: b.state, Epoch: b.epoch}
	for _, pair := range pairs {
		conn, table, _ := strings.Cut(pair, " ")
		i := slices.IndexFunc(a.Tables, func(t assigned) bool { return t.Name == table })
		if i < 0 {
			i, a.Tables = len(a.Tables), append(a.Tables, assigned{Schema: "s", Name: table})
		}
		a.Tables[i].Routes = append(a.Tables[i].Routes, route{ConnectionID: conn, DestKind: "memory", DestSchema: "d", DestTable: table})
	}
	f, err := newFeed(b.cp, b.rdb, a, func() {})
	b.ok(err)
	for _, t := range a.Tables {
		b.ok(f.Schema(context.Background(), Table{Schema: "s", Name: t.Name, Keys: []string{"id"}, Columns: []Column{{Name: "id", Type: Long}}}))
	}
	return f
}

func (b *bench) ok(err error) {
	b.Helper()
	if err != nil {
		b.Fatal(err)
	}
}

func (b *bench) load(f *Feed, table string, id int) {
	b.Helper()
	b.ok(f.Load(context.Background(), "s", table, contract.Pos{1}, []Change{{Row: map[string]any{"id": id}}}))
}

func (b *bench) live(f *Feed, table string, id int) {
	b.Helper()
	b.ok(f.Rows(context.Background(), "s", table, []Change{{Op: "INSERT", Row: map[string]any{"id": id}, Pos: contract.Pos{2}}}))
}

func (b *bench) done(f *Feed, table string) {
	b.Helper()
	b.ok(f.TableLoaded(context.Background(), "s", table, 1))
}

func (b *bench) save(f *Feed) {
	b.Helper()
	b.ok(f.Save(context.Background(), 1, contract.Pos{2}))
}

// got empties the stream of a connection and tells what was in it.
func (b *bench) got(conn, want string) {
	b.Helper()
	ctx, out := context.Background(), []string{}
	res, err := b.rdb.XRange(ctx, streamPrefix()+conn, "-", "+").Result()
	b.ok(err)
	for _, one := range res {
		var m contract.Message
		b.ok(json.Unmarshal([]byte(one.Values["task"].(string)), &m))
		switch m.Type {
		case contract.TypeSnapshotBegin:
			out = append(out, fmt.Sprintf("begin(%s,%v,%d)", m.SourceTable, m.Reload, m.Epoch))
		case contract.TypeSnapshotComplete:
			out = append(out, "complete")
		case contract.TypeRows:
			kind := "live"
			if m.Snapshot {
				kind = "load"
			}
			out = append(out, fmt.Sprintf("%s(%s,%s)", kind, m.SourceTable, m.Events[0].PK))
		}
	}
	b.rdb.Del(ctx, streamPrefix()+conn)
	if text := strings.Join(out, " "); text != want {
		b.Errorf("connection %s\n got  %s\n want %s", conn, text, want)
	}
}

func TestLiveChangeBeforeTheFirstLoadedRow(t *testing.T) {
	b := newBench(t)
	f := b.start("", "a t")
	b.live(f, "t", 1)
	b.load(f, "t", 1)
	b.done(f, "t")
	b.live(f, "t", 2)
	b.got("a", `begin(t,false,1) live(t,{"id":1}) load(t,{"id":1}) complete live(t,{"id":2})`)
}

func TestEmptyTableIsLoadedToo(t *testing.T) {
	b := newBench(t)
	f := b.start("", "a t", "a u")
	b.done(f, "t")
	b.done(f, "u")
	b.got("a", "begin(t,false,1) begin(u,false,1) complete")
}

func TestConnectionThatJoinsHalfway(t *testing.T) {
	b := newBench(t)
	f := b.start("", "a t")
	b.load(f, "t", 1)
	b.save(f)
	b.got("a", `begin(t,false,1) load(t,{"id":1})`)

	f = b.start("", "a t", "c t") // c joins now
	if f.Tables()[0].Loaded {
		t.Fatal("the load must go on")
	}
	b.load(f, "t", 2)
	b.live(f, "t", 9)
	b.done(f, "t")

	f = b.start("", "a t", "c t") // it crashed before the source saved that the load is over
	if !f.Tables()[0].Loaded {
		t.Fatal("the source would go on with the load that is over")
	}
	stopped := false
	f.stop = func() { stopped = true }
	b.save(f)
	if !stopped || !f.restart {
		t.Fatal("Read must start again for c")
	}
	b.got("a", `begin(t,false,1) load(t,{"id":2}) live(t,{"id":9}) complete`)
	b.got("c", `live(t,{"id":9})`)

	f = b.start("", "a t", "c t")
	if f.Tables()[0].Loaded {
		t.Fatal("c has no rows yet")
	}
	b.load(f, "t", 1)
	b.load(f, "t", 2)
	b.done(f, "t")
	b.save(f)
	b.got("a", "")
	b.got("c", `begin(t,false,1) load(t,{"id":1}) load(t,{"id":2}) complete`)
	if f.restart {
		t.Fatal("nobody waits any more")
	}
}

func TestPausedConnectionIsLoadedAgain(t *testing.T) {
	b := newBench(t)
	f := b.start("", "a t", "c t")
	b.done(f, "t")
	b.save(f)
	f = b.start("", "a t", "c t")
	if !f.Tables()[0].Loaded {
		t.Fatal("a restart must not load again")
	}
	f = b.start("", "a t") // c is paused and misses this change
	b.live(f, "t", 5)
	b.save(f)
	b.rdb.FlushDB(context.Background())
	f = b.start("", "a t", "c t")
	if f.Tables()[0].Loaded {
		t.Fatal("c missed changes")
	}
	b.load(f, "t", 5)
	b.done(f, "t")
	b.got("a", "")
	b.got("c", `begin(t,true,2) load(t,{"id":5}) complete`)
}

func TestPausedHalfwayThenAnotherJoins(t *testing.T) {
	b := newBench(t)
	f := b.start("", "a t")
	b.load(f, "t", 1)
	b.save(f)
	f = b.start("", "c t") // the source has saved half a load that c did not get
	if !f.Tables()[0].Loaded {
		t.Fatal("the source must forget that load")
	}
	b.save(f)
	if !f.restart {
		t.Fatal("Read must start again for c")
	}
	if f = b.start("", "c t"); f.Tables()[0].Loaded {
		t.Fatal("c has no rows yet")
	}
}

func TestReloadAndTableRemovedDuringALoad(t *testing.T) {
	b := newBench(t)
	f := b.start("", "a t", "a u")
	b.done(f, "t")
	b.load(f, "u", 1)
	b.save(f)
	b.rdb.FlushDB(context.Background())
	f = b.start("", "a t") // u is switched off: the load of a is over
	b.save(f)
	b.got("a", "complete")
	f = b.start("again", "a t", "a u")
	b.done(f, "t")
	b.save(f) // the source forgets its half load of u
	b.got("a", "begin(t,true,3)")
	f = b.start("again", "a t", "a u")
	b.load(f, "u", 1)
	b.save(f)
	b.got("a", `begin(u,true,3) load(u,{"id":1})`)
	f = b.start("again", "a t") // rows of u that did not come again must stay
	if got := f.loadedOf("a"); len(got) != 1 || got[0].Table != "t" {
		t.Fatal(got)
	}
	b.save(f)
	b.got("a", "complete")
}

func TestWarnOnce(t *testing.T) {
	b := newBench(t)
	f := b.start("", "a t", "c t")
	f.Warn(context.Background(), "s", "t", "one column is not captured")
	f.Warn(context.Background(), "s", "t", "one column is not captured")
	if b.alerts != 2 {
		t.Fatalf("%d alerts, want one per connection", b.alerts)
	}
}

func TestGuardForgetsAnOlderEpoch(t *testing.T) {
	b, ctx := newBench(t), context.Background()
	noted := func(l load) bool {
		g := newGuard(b.rdb, "a")
		isNew, err := g.isNew(ctx, "t", l)
		b.ok(err)
		b.ok(g.begin(ctx, "t", l, isNew, func(redis.Pipeliner) {}))
		got, err := g.replaced(ctx, "t", []string{"k"})
		b.ok(err)
		return got[0]
	}
	noted(load{1, 5})
	g := newGuard(b.rdb, "a")
	b.ok(g.changed(ctx, "t", []string{"k"}))
	if !noted(load{1, 5}) {
		t.Fatal("a restart must not forget the change")
	}
	if noted(load{1, 6}) {
		t.Fatal("the capture worker began a new load in the same epoch, which is newer than the change")
	}
	b.ok(g.changed(ctx, "t", []string{"k"}))
	if noted(load{2, 0}) {
		t.Fatal("a load of a new epoch is newer than the change")
	}
	b.ok(g.end(ctx))
	if n := b.rdb.DBSize(ctx).Val(); n != 0 {
		t.Fatalf("%d keys are left", n)
	}
}

// halfway loads two rows with a Save between them. While the first is saved, another connection joins.
type halfway struct{ joined chan struct{} }

func (halfway) Check(context.Context) error               { return nil }
func (halfway) Discover(context.Context) ([]Table, error) { return nil, nil }
func (halfway) Close() error                              { return nil }
func (h halfway) Read(ctx context.Context, f *Feed) error {
	st := struct{ Next int }{1}
	if _, err := f.State(&st); err != nil {
		return err
	}
	if err := f.Schema(ctx, Table{Schema: "s", Name: "t", Keys: []string{"id"}, Columns: []Column{{Name: "id", Type: Long}}}); err != nil {
		return err
	}
	loaded := f.Tables()[0].Loaded
	if !loaded && st.Next > 2 {
		st.Next = 1
	}
	for ; !loaded && st.Next <= 2; st.Next++ {
		if err := f.Load(ctx, "s", "t", contract.Pos{1}, []Change{{Row: map[string]any{"id": st.Next}}}); err != nil {
			return err
		}
		if st.Next == 1 {
			if err := f.Save(ctx, map[string]int{"Next": 2}, contract.Pos{1}); err != nil {
				return err
			}
			select {
			case <-h.joined: // only the first time
			case <-ctx.Done():
				return ctx.Err()
			}
		}
	}
	if !loaded {
		if err := f.TableLoaded(ctx, "s", "t", 2); err != nil {
			return err
		}
	}
	if err := f.Save(ctx, map[string]int{"Next": 3}, contract.Pos{1}); err != nil {
		return err
	}
	<-ctx.Done()
	return ctx.Err()
}

func TestReaderLoadsForTheLateOneAndWriterStops(t *testing.T) {
	b := newBench(t)
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	h := halfway{joined: make(chan struct{})}
	RegisterSource("halfway", func(context.Context, Settings) (Source, error) { return h, nil })
	var mu sync.Mutex
	conns, state, closed := []string{"a"}, json.RawMessage("{}"), map[string]int{}
	dests := map[string]*memory{"a": {rows: map[string]Row{}}, "c": {rows: map[string]Row{}}}
	RegisterDestination("late", func(_ context.Context, s Settings) (Destination, error) {
		return counted{dests[s.Str("who")], func() { mu.Lock(); closed[s.Str("who")]++; mu.Unlock() }}, nil
	})
	plane := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		var in struct {
			State json.RawMessage `json:"state"`
		}
		_ = json.NewDecoder(r.Body).Decode(&in)
		say := func(v any) { _ = json.NewEncoder(w).Encode(v) }
		path := strings.TrimPrefix(r.URL.Path, "/api/v1/internal")
		if strings.HasSuffix(path, "/state") && r.Method == http.MethodPut {
			state = in.State
		}
		switch {
		case path == "/connect/sources":
			routes := []any{}
			for _, c := range conns {
				routes = append(routes, map[string]any{"connection_id": c, "dest_connector_type": "late", "dest_schema": "d", "dest_table": "t"})
			}
			say([]any{map[string]any{"source_id": "src", "connector_type": "halfway", "epoch": 1, "state": state,
				"tables": []any{map[string]any{"schema": "s", "name": "t", "routes": routes}}}})
		case strings.HasSuffix(path, "/state"):
			say(map[string]any{"state": state, "epoch": 1})
		case strings.HasPrefix(path, "/connect/destinations/"):
			say(map[string]any{"connector_type": "late", "settings": map[string]any{"who": strings.TrimPrefix(path, "/connect/destinations/")}})
		case path == "/privacy/suppressed":
			say(map[string]any{"valid_for_seconds": 150, "tables": map[string]any{}})
		default:
			say(map[string]any{"schema_id": 7, "columns": []Column{{Name: "id", Type: Long}}})
		}
	}))
	defer plane.Close()
	client := cp.New(plane.URL, "x")
	go (&Reader{CP: client, Redis: b.rdb, Every: 50 * time.Millisecond}).Run(ctx)
	go (&Writer{CP: client, Redis: b.rdb, Every: 50 * time.Millisecond, Batch: 100, Wait: 20 * time.Millisecond}).Run(ctx)
	wait := func(what string, ok func() bool) {
		t.Helper()
		for range 100 {
			if ok() {
				return
			}
			time.Sleep(50 * time.Millisecond)
		}
		t.Fatal("timed out: " + what)
	}
	size := func(who string) int { dests[who].mu.Lock(); defer dests[who].mu.Unlock(); return len(dests[who].rows) }
	wait("a has the first row", func() bool { return size("a") == 1 })
	mu.Lock()
	conns = []string{"a", "c"}
	mu.Unlock()
	time.Sleep(200 * time.Millisecond)
	close(h.joined)
	wait("both have all rows", func() bool { return size("a") == 2 && size("c") == 2 })

	b.rdb.SRem(ctx, activeSet(), "c")
	wait("the writer of c ended", func() bool { mu.Lock(); defer mu.Unlock(); return closed["c"] == 1 && closed["a"] == 0 })
}

type counted struct {
	*memory
	closed func()
}

func (c counted) Close() error { c.closed(); return nil }

func TestProgressIsToldNowAndThen(t *testing.T) {
	b := newBench(t)
	f := b.start("", "c t", "c u")
	told := 0
	plane := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/first-load") {
			told++
		}
		_, _ = w.Write([]byte(`{}`))
	}))
	defer plane.Close()
	f.cp = cp.New(plane.URL, "x")
	for i := range int64(500) {
		f.Progress(t.Context(), "s", "t", i, 500)
		f.Progress(t.Context(), "s", "u", i, 500)
	}
	if told != 2 {
		t.Errorf("%d reports about two tables, not one for each", told)
	}
	f.shown[tableKey("s", "t")] = time.Now().Add(-showEvery)
	if f.Progress(t.Context(), "s", "t", 500, 500); told != 3 {
		t.Error("no report after a while")
	}
}
