package proof

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"dcraft/platform/internal/connect"
	"dcraft/platform/internal/contract"
	"dcraft/platform/internal/cp"

	_ "dcraft/platform/internal/connect/localtest"
)

// world is a source, two copies and a control plane, all in memory.
type world struct {
	sync.Mutex
	rows    []connect.Change            // what a whole read of the source gives, in order
	copies  map[string][]map[string]any // by table name
	columns []connect.StoredColumn
	traits  connect.Traits
	finds   bool
	reads   int
	sent    []fix
	repairs bool // whether what is sent arrives
}

var now *world

type fakeSource struct{}

func (fakeSource) Check(context.Context) error                       { return nil }
func (fakeSource) Discover(context.Context) ([]connect.Table, error) { return nil, nil }
func (fakeSource) Close() error                                      { return nil }
func (fakeSource) Read(ctx context.Context, f *connect.Feed) error {
	now.Lock()
	rows := slices.Clone(now.rows)
	now.reads++
	now.Unlock()
	if err := f.Schema(ctx, connect.Table{Schema: "s", Name: "t", Keys: []string{"id"}, Columns: []connect.Column{{Name: "id", Type: connect.Long}}}); err != nil {
		return err
	}
	for part := range slices.Chunk(rows, 3) {
		send := f.Rows
		if now.finds {
			send = func(ctx context.Context, schema, name string, rows []connect.Change) error {
				if err := f.Rows(ctx, schema, name, rows); err != nil { // a change beside the load is left out
					return err
				}
				return f.Load(ctx, schema, name, contract.Pos{1}, rows)
			}
		}
		if err := send(ctx, "s", "t", part); err != nil {
			return err
		}
	}
	return f.TableLoaded(ctx, "s", "t", int64(len(rows)))
}
func (fakeSource) Traits(context.Context, connect.Wanted) (connect.Traits, error) {
	return now.traits, nil
}
func (fakeSource) Mark(context.Context, connect.Wanted) (connect.Mark, error) {
	return connect.UpTo{7}, nil
}

type findingSource struct{ fakeSource }

func (findingSource) Find(_ context.Context, _ connect.Wanted, keys []map[string]any) (out []map[string]any, _ error) {
	for _, k := range keys {
		for _, r := range now.rows {
			if fmt.Sprint(r.Row["id"]) == fmt.Sprint(k["id"]) {
				out = append(out, r.Row)
			}
		}
	}
	return out, nil
}

type fakeCopy struct{ connect.Destination }

func (fakeCopy) Close() error          { return nil }
func (fakeCopy) Named(c string) string { return strings.ToUpper(c) }
func (fakeCopy) Stored(_ context.Context, schema, name string) (*connect.Stored, error) {
	if _, ok := now.copies[name]; !ok {
		return nil, nil
	}
	return &connect.Stored{Schema: schema, Name: name, Columns: now.columns}, nil
}
func (fakeCopy) ReadRows(_ context.Context, r connect.Reading, each func([][]byte) error) error {
	for _, row := range now.copies[r.Table.Name] {
		out := make([][]byte, len(r.Columns))
		for i, c := range r.Columns {
			if v := row[c.Name]; v != nil {
				out[i] = []byte(fmt.Sprint(v))
			}
		}
		if err := each(out); err != nil {
			return err
		}
	}
	return nil
}

func init() {
	connect.RegisterSource("fakesource", func(context.Context, connect.Settings) (connect.Source, error) {
		if now.finds {
			return findingSource{}, nil
		}
		return fakeSource{}, nil
	})
	connect.RegisterDestination("fakecopy", func(context.Context, connect.Settings) (connect.Destination, error) { return fakeCopy{}, nil })
}

func col(name, kind string) connect.StoredColumn {
	return connect.StoredColumn{Column: connect.Column{Name: name, Type: kind}, Native: "native " + kind}
}

func newWorld(n int) *world {
	w := &world{copies: map[string][]map[string]any{"t": nil}, finds: true, repairs: true, columns: []connect.StoredColumn{col("ID", connect.Long),
		col("AMOUNT", connect.Decimal), col("AT", connect.Timestamptz), col("DOC", connect.Struct), col("_CDC_MISFITS", connect.String), col("GONE", connect.String)}}
	for i := range n {
		w.rows = append(w.rows, change(i, fmt.Sprintf("%d.50", i), 0))
		w.copies["t"] = append(w.copies["t"], stored(i, fmt.Sprintf("%d.5", i), 0))
	}
	now = w
	return w
}

func change(id int, amount string, ago time.Duration) connect.Change {
	return connect.Change{Op: "INSERT", Key: map[string]any{"id": int64(id)}, Row: map[string]any{"id": int64(id), "amount": amount,
		"at": moment(ago).Format("2006-01-02T15:04:05Z"), "doc": json.RawMessage(`{"b": 1.0, "a": [true]}`)}}
}

func stored(id int, amount string, ago time.Duration) map[string]any {
	return map[string]any{"ID": id, "AMOUNT": amount, "AT": moment(ago).Format("2006-01-02 15:04:05.000000Z"), "DOC": `{"a":[true],"b":1}`}
}

var started = time.Now().UTC().Truncate(time.Second)

func moment(ago time.Duration) time.Time { return started.Add(-ago) }

// prove runs one job against the world.
func (w *world) prove(t *testing.T, more map[string]any) *result {
	t.Helper()
	task := map[string]any{"source": map[string]any{"engine": "connect", "kind": "fakesource", "settings": map[string]any{}},
		"source_schema": "s", "source_table": "t", "primary_keys": []string{"id"}, "steps": []any{}, "suppressed": []string{},
		"columns": []map[string]any{{"name": "id", "type": "long"}, {"name": "amount", "type": "decimal"}, {"name": "at", "type": "timestamptz"}, {"name": "doc", "type": "struct"}},
		"copy":    map[string]any{"kind": "fakecopy", "schema": "s", "table": "t"}}
	for k, v := range more {
		task[k] = v
	}
	srv := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/proof"):
			_ = json.NewEncoder(rw).Encode(task)
		case strings.HasSuffix(r.URL.Path, "/position"):
			_ = json.NewEncoder(rw).Encode(map[string]any{"epoch": 1, "safe_pos": contract.Pos{9}, "handled": true,
				"reader": map[string]any{"epoch": 1, "state": map[string]any{"safe": contract.Pos{8}}}})
		case strings.HasSuffix(r.URL.Path, "/repair"):
			var in struct{ Rows []fix }
			_ = json.NewDecoder(r.Body).Decode(&in)
			w.receive(in.Rows)
			_ = json.NewEncoder(rw).Encode(map[string]any{"entry": "1-0", "sent": len(in.Rows)})
		}
	}))
	defer srv.Close()
	id := "job"
	out, err := run(context.Background(), cp.New(srv.URL, "secret"), nil, &contract.Job{ID: id, Attempt: 1, ConnectionID: &id}, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	return out.(*result)
}

func (w *world) receive(rows []fix) {
	w.sent = append(w.sent, rows...)
	if !w.repairs {
		return
	}
	for _, f := range rows {
		w.copies["t"] = slices.DeleteFunc(w.copies["t"], func(r map[string]any) bool { return fmt.Sprint(r["ID"]) == fmt.Sprint(f.Key["id"]) })
		if !f.Delete {
			w.copies["t"] = append(w.copies["t"], map[string]any{"ID": f.Row["id"], "AMOUNT": f.Row["amount"], "AT": f.Row["at"], "DOC": `{"a":[true],"b":1}`})
		}
	}
}

func counts(r *result) string {
	return fmt.Sprintf("missing %d extra %d different %d duplicate %d unconfirmed %d", r.Missing, r.Extra, r.Different, r.Duplicates, r.Unconfirmed)
}

func want(t *testing.T, r *result, text string) {
	t.Helper()
	if got := counts(r); got != text {
		t.Fatalf("%s\nwant %s\nnotes %q", got, text, r.Notes)
	}
}

const alike = "missing 0 extra 0 different 0 duplicate 0 unconfirmed 0"

func TestCopyThatIsRight(t *testing.T) {
	w := newWorld(50)
	r := w.prove(t, nil)
	want(t, r, alike)
	if r.SourceRows != 50 || r.LakeRows != 50 || len(r.Compared) != 4 || r.Copy != "fakecopy" {
		t.Fatalf("%+v", r)
	}
}

func TestCopyThatDiffers(t *testing.T) {
	for _, finds := range []bool{true, false} {
		w := newWorld(50)
		w.finds = finds
		w.copies["t"] = w.copies["t"][1:]                                           // 0 is missing
		w.copies["t"][4] = stored(5, "5.51", 0)                                     // 5 is different
		w.copies["t"] = append(w.copies["t"], stored(99, "1", 0), w.copies["t"][9]) // 99 is extra, 10 is there twice
		r := w.prove(t, nil)
		want(t, r, "missing 1 extra 1 different 1 duplicate 1 unconfirmed 0")
		if len(r.ByColumn) != 1 || r.ByColumn["AMOUNT"] != 1 {
			t.Fatalf("columns %v", r.ByColumn)
		}
	}
}

func TestValuesThatDidNotFit(t *testing.T) {
	w := newWorld(5)
	w.copies["t"][2]["AMOUNT"], w.copies["t"][2]["_CDC_MISFITS"] = nil, `{"amount": "2.50"}`
	r := w.prove(t, nil)
	want(t, r, alike)
	if r.Misfits != 1 || len(r.Notes) != 1 {
		t.Fatalf("%d misfits, notes %q", r.Misfits, r.Notes)
	}
	w.copies["t"][2]["_CDC_MISFITS"] = `{"amount": "2.51"}`
	want(t, w.prove(t, nil), "missing 0 extra 0 different 1 duplicate 0 unconfirmed 0")
}

// A topic gives a key several times; the last one counts, also when the keys do not fit into memory at once.
func TestSourceThatRepeats(t *testing.T) {
	w := newWorld(40)
	w.finds, w.traits.Repeats = false, true
	first := make([]connect.Change, 0, 80)
	for i := range 40 {
		first = append(first, change(i, "777", 0))
	}
	w.rows = append(first, w.rows...)
	gone := change(7, "0", 0)
	gone.Op, gone.Row = "DELETE", nil
	w.rows = append(w.rows, gone)
	w.copies["t"] = slices.Delete(w.copies["t"], 7, 8)
	want(t, w.prove(t, nil), alike)

	s := &connectSource{src: fakeSource{}, w: connect.Wanted{Schema: "s", Name: "t", Keys: []string{"id"}}, traits: w.traits, who: &people{}, most: 9}
	fields, _ := (&storedCopy{t: &connect.Stored{Columns: w.columns[:2]}}).fields()
	var err error
	if s.plan, err = newPlanFor(fields, []sourceColumn{{name: "id", kind: kWhole}, {name: "amount", kind: kDecimal}}, []string{"id"}, nil, nil, view{named: strings.ToUpper}); err != nil {
		t.Fatal(err)
	}
	seen, reads := map[string]int{}, w.reads
	if err := s.all(context.Background(), func(page []record) error {
		for _, r := range page {
			seen[r.key]++
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	for k, n := range seen {
		if n != 1 {
			t.Fatalf("key %s came %d times", k, n)
		}
	}
	if len(seen) != 39 || w.reads-reads < 5 {
		t.Fatalf("%d keys in %d reads", len(seen), w.reads-reads)
	}
}

// Rows that the source forgot are neither right nor wrong.
func TestSourceThatForgets(t *testing.T) {
	w := newWorld(10)
	w.traits.Forgets = "the topic deletes old messages"
	w.rows = w.rows[3:]
	w.copies["t"] = w.copies["t"][:9]
	r := w.prove(t, nil)
	want(t, r, "missing 1 extra 0 different 0 duplicate 0 unconfirmed 0")
	if r.NotJudged != 3 {
		t.Fatalf("%d not judged", r.NotJudged)
	}
}

func TestOnlyRecentRows(t *testing.T) {
	w := newWorld(5)
	old := 100 * time.Hour
	w.rows = append(w.rows, change(10, "1", old), change(11, "2", 0))
	w.copies["t"] = append(w.copies["t"], stored(10, "9", old), stored(11, "1", old)) // 10 is wrong but old; 11 missed its change
	recent := map[string]any{"recent": map[string]any{"time_column": "at", "hours": 48}}
	r := w.prove(t, recent)
	want(t, r, "missing 0 extra 0 different 1 duplicate 0 unconfirmed 0")
	if r.Since == nil || r.SourceRows != 6 || r.LakeRows != 5 {
		t.Fatalf("since %v, %d and %d rows", r.Since, r.SourceRows, r.LakeRows)
	}
	want(t, w.prove(t, nil), "missing 0 extra 0 different 2 duplicate 0 unconfirmed 0")
}

func TestBesideAnotherTool(t *testing.T) {
	w := newWorld(20)
	w.copies["other"] = nil
	for i := range 20 {
		w.copies["other"] = append(w.copies["other"], stored(i, fmt.Sprintf("%d.5", i), 0))
	}
	w.copies["t"][3] = stored(3, "0", 0)     // wrong in both
	w.copies["t"][4] = stored(4, "0", 0)     // wrong in ours
	w.copies["other"][3] = stored(3, "1", 0) // wrong in both
	w.copies["other"][6]["GONE"] = "true"    // deleted there, so missing
	w.copies["other"][7]["GONE"] = "false"   // still there
	r := w.prove(t, map[string]any{"other": map[string]any{"kind": "fakecopy", "schema": "s", "table": "other", "name": "Airbyte", "deleted_column": "gone"}})
	b := r.Beside
	if b.Reason != "" || b.Both != 17 || b.Ours != 1 || b.Theirs != 1 || b.Neither != 1 {
		t.Fatalf("%+v", b)
	}
	want(t, r, "missing 0 extra 0 different 2 duplicate 0 unconfirmed 0")
	want(t, b.Other, "missing 1 extra 0 different 1 duplicate 0 unconfirmed 0")
	for _, c := range b.Columns {
		if c.Column == "amount" && (c.Source != "decimal" || c.Ours != "native decimal" || c.OursWrong != 2 || c.TheirWrong != 1) {
			t.Fatalf("%+v", c)
		}
	}
	r = w.prove(t, map[string]any{"other": map[string]any{"kind": "fakecopy", "schema": "s", "table": "nowhere"}})
	if r.Beside.Other != nil || !strings.Contains(r.Beside.Reason, "there is no table") {
		t.Fatalf("%+v", r.Beside)
	}
}

// Our connection renames one column and leaves another out. Neither is a difference, and the column
// that is left out never leaves this process.
func TestChosenColumns(t *testing.T) {
	w := newWorld(6)
	w.columns = append(w.columns, col("SUM", connect.Decimal))
	for i, r := range w.copies["t"] {
		w.copies["t"][i] = map[string]any{"ID": r["ID"], "SUM": r["AMOUNT"], "AT": r["AT"]}
	}
	w.copies["other"] = nil
	for i := range 6 {
		w.copies["other"] = append(w.copies["other"], stored(i, fmt.Sprintf("%d.5", i), 0))
	}
	w.copies["t"][2]["SUM"], w.copies["other"][3]["AMOUNT"] = "7", "8"
	ours := map[string]any{
		"column_choice": map[string]any{"columns": []string{"id", "amount", "at"}, "renames": map[string]string{"amount": "sum"}},
		"columns":       []map[string]any{{"name": "id", "type": "long"}, {"name": "sum", "type": "decimal"}, {"name": "at", "type": "timestamptz"}, {"name": "doc", "type": "struct"}},
		"other":         map[string]any{"kind": "fakecopy", "schema": "s", "table": "other"}}
	r := w.prove(t, ours)
	want(t, r, "missing 0 extra 0 different 1 duplicate 0 unconfirmed 0")
	if r.ByColumn["SUM"] != 1 || r.Beside.Ours != 1 || r.Beside.Theirs != 1 {
		t.Fatalf("%+v %+v", r.ByColumn, r.Beside)
	}
	for _, c := range r.Beside.Columns {
		if c.Column == "amount" && (c.OursWrong != 1 || c.TheirWrong != 1) {
			t.Fatalf("%+v", c)
		}
	}
	delete(ours, "other")
	ours["repair"], w.repairs = true, false
	w.prove(t, ours)
	for _, f := range w.sent {
		if _, sent := f.Row["doc"]; sent || f.Row["amount"] == nil {
			t.Fatalf("%+v", f)
		}
	}
	if len(w.sent) == 0 {
		t.Fatal("nothing was sent")
	}
}

func TestRepair(t *testing.T) {
	w := newWorld(30)
	w.copies["t"] = append(w.copies["t"][2:], stored(99, "1", 0))
	w.copies["t"][0] = stored(2, "0", 0)
	r := w.prove(t, map[string]any{"repair": true})
	want(t, r, "missing 2 extra 1 different 1 duplicate 0 unconfirmed 0")
	if f := r.Repair; f.Sent != 4 || f.Fixed != 4 || f.Left != 0 || f.Reason != "" {
		t.Fatalf("%+v", f)
	}
	for _, f := range w.sent {
		if f.Delete != (fmt.Sprint(f.Key["id"]) == "99") {
			t.Fatalf("%+v", f)
		}
	}
	want(t, w.prove(t, nil), alike)

	w.copies["t"], w.repairs = w.copies["t"][1:], false
	if f := w.prove(t, map[string]any{"repair": true}).Repair; f.Sent != repairRounds || f.Fixed != 0 || f.Left != 1 {
		t.Fatalf("a repair that does not arrive: %+v", f)
	}
}

func TestRefusalsRepeatNoRows(t *testing.T) {
	for in, want := range map[string]string{
		`control plane POST /x: 409 Conflict: {"detail":"The table is being loaded"}`:                    "The table is being loaded",
		`control plane POST /x: 422 Unprocessable: {"detail":[{"loc":["rows"],"input":{"name":"Ada"}}]}`: "the control plane refused the request",
		`control plane POST /x: 422 Unprocessable: {"detail":[{"input":"Ad`:                              "the control plane refused the request",
		`dial tcp: refused`: "dial tcp: refused",
	} {
		if got := refusal(errors.New(in)).Error(); got != want {
			t.Errorf("%q, want %q", got, want)
		}
	}
}
