package connect

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/redis/go-redis/v9"

	"dcraft/platform/internal/contract"
	"dcraft/platform/internal/cp"
)

// marking is a destination that can end a reload. Every row remembers the mark it came with.
type marking struct {
	rows   map[string]string // table/key: mark
	calls  int
	failAt int // this call fails, and all later ones until alive is called: the writer was killed
	after  bool
	dead   bool
	refuse int    // this key cannot be stored
	during func() // is called while a batch is written
	log    []string
	values map[string][]any // of the newest rows
	// counted: every write has a number, and the mark is one of them, as in ClickHouse. So a row that is written once more looks new.
	counted bool
	number  int
}

// at is what a row remembers.
func (m *marking) at(mark string) string {
	if !m.counted {
		return mark
	}
	m.number++
	return fmt.Sprintf("%09d", m.number)
}

var theMarking *marking

func init() {
	RegisterDestination("marking", func(context.Context, Settings) (Destination, error) { return theMarking, nil })
}

var errKilled = errors.New("killed")

func (m *marking) step(do func()) error {
	if m.calls++; m.calls == m.failAt {
		m.dead = true
		if m.after {
			do()
		}
	}
	if m.dead {
		return errKilled
	}
	do()
	return nil
}
func (m *marking) Check(context.Context) error            { return nil }
func (m *marking) Prepare(context.Context, *Target) error { return m.step(func() {}) }
func (m *marking) Close() error                           { return nil }
func (m *marking) Truncate(_ context.Context, t *Target) error {
	return m.step(func() { maps.DeleteFunc(m.rows, func(k, _ string) bool { return strings.HasPrefix(k, t.Name+"/") }) })
}
func (m *marking) Apply(_ context.Context, t *Target, rows []Row) error {
	if m.during != nil {
		m.during()
	}
	for _, r := range rows {
		if m.refuse != 0 && r.Key[0] == int64(m.refuse) {
			return BadRow(errors.New("refused"))
		}
	}
	return m.step(func() {
		for _, r := range rows {
			k := fmt.Sprint(t.Name, "/", r.Key[0])
			if delete(m.rows, k); !r.Delete {
				m.rows[k] = m.at(t.Mark)
				if m.values != nil {
					m.values[k] = r.Values
				}
			}
		}
	})
}
func (m *marking) StartReload(_ context.Context, t *Target, id string) (mark string, err error) {
	return m.at(id), m.step(func() { m.log = append(m.log, "start "+t.Name) })
}
func (m *marking) EndReload(_ context.Context, t *Target, mark string, remove bool) (n int64, err error) {
	err = m.step(func() {
		for k, had := range m.rows {
			if remove && strings.HasPrefix(k, t.Name+"/") && (had != mark && !m.counted || m.counted && had <= mark) {
				delete(m.rows, k)
				n++
			}
		}
		m.log = append(m.log, fmt.Sprint("end ", t.Name, " ", remove))
	})
	return n, err
}

// sweeper drives the writer of connection c message by message.
type sweeper struct {
	*bench
	dest   *marking
	w      *Writer
	tables []copied
	report string
	alerts []string
	broken string // the control plane fails for this path
	agreed agreed // see contracts_test.go
}

func newSweeper(t *testing.T) *sweeper {
	s := &sweeper{bench: newBench(t), dest: &marking{rows: map[string]string{}}}
	for _, name := range []string{"t", "u"} {
		s.tables = append(s.tables, copied{SourceSchema: "s", SourceTable: name, DestSchema: "D", DestTable: name, Enabled: true})
	}
	plane := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var in map[string]any
		_ = json.NewDecoder(r.Body).Decode(&in)
		say := func(v any) { _ = json.NewEncoder(w).Encode(v) }
		path := strings.TrimPrefix(r.URL.Path, "/api/v1/internal")
		if path == s.broken {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		if s.agreed.serve(path, in, say) {
			return
		}
		switch path {
		case "/connect/destinations/c":
			say(map[string]any{"connector_type": "marking", "settings": map[string]any{}})
		case "/connect/connections/c/tables":
			say(map[string]any{"tables": s.tables})
		case "/connect/connections/c/reloaded":
			s.report = ""
			for _, one := range in["tables"].([]any) {
				o := one.(map[string]any)
				s.report += fmt.Sprintf("%v removed %v %v;", o["table_ref"], o["removed"], o["kept_because"])
			}
		case "/privacy/suppressed":
			say(map[string]any{"valid_for_seconds": 150, "tables": map[string]any{}})
		case "/lake/alerts":
			s.alerts = append(s.alerts, fmt.Sprint(in["alert_type"]))
		default:
			say(map[string]any{"schema_id": 7, "columns": []Column{{Name: "id", Type: Long}}})
		}
	}))
	t.Cleanup(plane.Close)
	theMarking = s.dest
	s.w = &Writer{CP: cp.New(plane.URL, "x"), Redis: s.rdb, Batch: 100, Wait: 1}
	return s
}

// send adds messages: "begin t 2", "again t 2" (a reload), "load t 2 1 5", "live t 2 6 -7", "empty t 2 40", "complete 2".
// The number after the table is the epoch. 5@30 is the row 5 at the place 30 of the log.
func (s *sweeper) send(list ...string) (ids []string) {
	s.Helper()
	for _, text := range list {
		w := strings.Fields(text)
		m := contract.Message{Format: 2, SchemaID: 7, SourceSchema: "s", DestSchema: "D", PrimaryKeys: []string{"id"}}
		if w[0] != "complete" && w[0] != "replay" && w[0] != "force" {
			m.SourceTable, m.DestTable = w[1], w[1]
			w = slices.Delete(w, 1, 2)
		}
		_, _ = fmt.Sscan(w[1], &m.Epoch)
		m.Type = map[string]string{"begin": contract.TypeSnapshotBegin, "again": contract.TypeSnapshotBegin, "complete": contract.TypeSnapshotComplete, "empty": contract.TypeTruncate}[w[0]]
		if m.Reload = w[0] == "again"; m.Type == "" {
			m.Type, m.Snapshot = contract.TypeRows, w[0] == "load"
			for _, key := range w[2:] {
				key, at, _ := strings.Cut(key, "@")
				ev := contract.Event{Op: "INSERT", PK: json.RawMessage(`{"id":` + strings.TrimPrefix(key, "-") + `}`)}
				_, _ = fmt.Sscan(at, &ev.Pos[0])
				if ev.After = ev.PK; key[0] == '-' {
					ev.Op, ev.After = "DELETE", nil
				}
				m.Events = append(m.Events, ev)
			}
		}
		if w[0] == "replay" || w[0] == "force" {
			s.add(fmt.Sprintf(`{"format":2,"type":"replay","letter":%q,"force":%v}`, w[1], w[0] == "force"))
			continue
		}
		if m.Type == contract.TypeTruncate {
			_, _ = fmt.Sscan(w[2], &m.SafePos[0])
		}
		ids = append(ids, s.add(string(marshal(m))))
	}
	return ids
}

func (s *sweeper) add(task string) string {
	return s.rdb.XAdd(context.Background(), &redis.XAddArgs{Stream: streamPrefix() + "c", Values: []any{"task", task}}).Val()
}

// run is one life of the writer, until nothing is left or it is killed.
func (s *sweeper) run() error {
	return s.live(&delivery{w: s.w, conn: "c", log: slog.New(slog.DiscardHandler)})
}

func (s *sweeper) live(d *delivery) error {
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	return d.run(ctx, func() {
		if g := s.rdb.XInfoGroups(ctx, d.key()).Val(); len(g) == 1 && g[0].Lag == 0 && g[0].Pending == 0 {
			stop()
		}
	})
}

func (s *sweeper) see(what, want string) {
	s.Helper()
	if got := strings.Join(slices.Sorted(maps.Keys(s.dest.rows)), " "); got != want {
		s.Fatalf("%s: there is %q, wanted %q", what, got, want)
	}
}

func (s *sweeper) all(list ...string) {
	s.Helper()
	s.send(list...)
	if err := s.run(); err != nil && !errors.Is(err, context.Canceled) {
		s.Fatal(err)
	}
}

func TestRowsDeletedDuringAPause(t *testing.T) {
	s := newSweeper(t)
	s.all("begin t 1", "begin u 1", "load t 1 1 2 3", "load u 1 1 2", "complete 1", "live t 1 4")
	s.see("first load", "t/1 t/2 t/3 t/4 u/1 u/2")
	if s.report != "" {
		t.Fatal(s.report)
	}
	// While it was paused, t/2, t/4 and u/2 were deleted.
	s.all("again t 2", "again u 2", "load t 2 1 3 5", "live t 2 6 -5", "load u 2 1")
	s.see("before the end", "t/1 t/2 t/3 t/4 t/6 u/1 u/2")
	s.all("complete 2", "live t 2 7")
	s.see("after the end", "t/1 t/3 t/6 t/7 u/1")
	if s.report != "d.t removed 2 ;d.u removed 1 ;" {
		t.Fatal(s.report)
	}
	s.all("again t 3", "complete 3")
	s.see("an empty table", "u/1")
	if n := s.rdb.Keys(context.Background(), "fusion:connect:guard:*").Val(); len(n) > 0 {
		t.Fatalf("left behind: %v", n)
	}
}

// The writer is killed at every call to the destination, before or after it had its effect, and
// for every size of a batch.
func TestReloadKilledAnywhere(t *testing.T) {
	killedAnywhere(t, "t/1 t/7 t/8 u/1 u/9", "begin t 1", "load t 1 1 2 3", "complete 1", "live t 1 4", "again t 2", "again u 2", "load t 2 1 3", "live t 2 6 -3", "load u 2 1", "complete 2",
		"live t 2 7", "again t 3", "load t 3 1", "again t 3", "load t 3 1 7", "again t 4", "load t 4 1 7", "live t 4 8", "complete 4", "live u 4 9")
}

// Rows that were read before the table was emptied arrive after it.
func TestEmptiedWhileItLoads(t *testing.T) {
	killedAnywhere(t, "t/5 t/6 t/7 u/5", "begin t 1", "load t 1 1@10 2@10", "live t 1 4@20", "empty t 1 30", "load t 1 3@10 5@40", "live t 1 6@50",
		"empty t 1 30", "complete 1", "live t 1 7@60")
	s := newSweeper(t)
	s.tables[0].Shared = true
	s.all("live t 1 1", "live u 1 1", "empty t 1 30", "empty u 1 30")
	s.see("a table with rows of others", "t/1")
	if !slices.Contains(s.alerts, "connect_not_emptied") {
		t.Fatal(s.alerts)
	}
}

func killedAnywhere(t *testing.T, want string, script ...string) {
	s := newSweeper(t)
	for _, batch := range []int{1, 3, 100} {
		for _, after := range []bool{false, true} {
			for at := 1; ; at++ {
				s.rdb.FlushDB(context.Background())
				*s.dest = marking{rows: map[string]string{"u/5": ""}, failAt: at, after: after}
				s.w.Batch = batch
				s.send(script...)
				err := s.run()
				died := s.dest.dead
				if s.dest.dead = false; died {
					if !errors.Is(err, errKilled) {
						t.Fatal(err)
					}
					err = s.run()
				}
				if !errors.Is(err, context.Canceled) {
					t.Fatal(err)
				}
				s.see(fmt.Sprint("batch ", batch, " killed at ", at, after), want)
				if !died {
					break
				}
			}
		}
	}
}

func TestReloadThatMustKeepRows(t *testing.T) {
	for name, one := range map[string]struct {
		change func(*sweeper)
		why    string
	}{
		"switched off": {func(s *sweeper) { s.tables[0].Enabled = false }, "switched off"},
		"shared":       {func(s *sweeper) { s.tables[0].Shared = true }, "something else"},
		"dead letter":  {func(s *sweeper) { s.dest.refuse = 3 }, "set aside"},
		"lost": {func(s *sweeper) {
			ids := s.send("load t 2 9")
			s.broken = "/privacy/suppressed" // read, but not finished
			if s.run() == nil {
				t.Fatal("it was written")
			}
			s.broken = ""
			s.rdb.XDel(context.Background(), streamPrefix()+"c", ids...)
		}, "lost"},
	} {
		t.Run(name, func(t *testing.T) {
			s := newSweeper(t)
			s.all("begin t 1", "begin u 1", "load t 1 1 2", "load u 1 1 2", "complete 1", "again t 2", "again u 2")
			one.change(s)
			s.all("load t 2 1 3", "load u 2 1", "complete 2")
			want := "t/1 t/2 t/3 u/1"
			if name == "dead letter" {
				want = "t/1 t/2 u/1"
			} else if name == "lost" { // of which table is not known
				want = "t/1 t/2 t/3 u/1 u/2"
			}
			s.see(name, want)
			if !strings.Contains(s.report, "d.t removed 0 ") || !strings.Contains(s.report, one.why) {
				t.Fatal(s.report)
			}
			if name == "lost" && !slices.Contains(s.alerts, "connect_entries_lost") {
				t.Fatal(s.alerts)
			}
			s.dest.refuse, s.tables[0].Enabled, s.tables[0].Shared = 0, true, false
			s.all("again t 3", "load t 3 3", "complete 3")
			if s.dest.rows["t/1"] != "" || !strings.HasPrefix(s.report, "d.t removed") || strings.Contains(s.report, one.why) {
				t.Fatal("the next complete reload must remove them: ", s.report)
			}
		})
	}
}

// The capture worker begins again in the same epoch. A later time says that it is a new load.
func TestSecondLoadInTheSameEpoch(t *testing.T) {
	a := contract.Message{Snapshot: true, Epoch: 1, TS: 5}
	if l := loadOf(a); l != (load{1, 5}) {
		t.Fatal(l)
	}
	a.Snapshot = false
	if l := loadOf(a); l != (load{1, 0}) {
		t.Fatal(l)
	}
}

func TestNoAnswerNoRemoval(t *testing.T) {
	s := newSweeper(t)
	s.all("begin t 1", "load t 1 1 2", "complete 1")
	s.send("again t 2", "load t 2 1", "complete 2")
	s.broken = "/connect/connections/c/tables"
	if err := s.run(); err == nil || errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	s.see("the control plane is away", "t/1 t/2")
	s.broken = "/connect/connections/c/reloaded"
	if err := s.run(); err == nil || errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	s.broken = ""
	s.all()
	s.see("it is back", "t/1")
	if s.report != "d.t removed 1 ;" { // the number is not lost
		t.Fatal(s.report)
	}
}
