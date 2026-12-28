package main

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/iceberg-go/table"
	"github.com/redis/go-redis/v9"
)

func (r *sinkRun) keep(mode string, run int64) {
	r.w.settings.History = map[string]History{"s.t": {mode, run}}
}

// changesOf lists the rows of the changes table as "op id val", in the order of the source.
func changesOf(t *testing.T, w *Writer) (out []string, tbl *table.Table) {
	t.Helper()
	tbl, err := w.cat.LoadTable(context.Background(), table.Identifier{"s", "t_changes"})
	if err != nil {
		t.Fatal(err)
	}
	_, recs, err := tbl.Scan().ToArrowRecords(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for rec, err := range recs {
		if err != nil {
			t.Fatal(err)
		}
		text := func(name string, i int) string { return rec.Column(rec.Schema().FieldIndices(name)[0]).ValueStr(i) }
		for i := range int(rec.NumRows()) {
			if text(atColumn, i) == array.NullValueStr {
				t.Fatal("a change without a time")
			}
			out = append(out, strings.Join([]string{text(orderColumn, i), text(opColumn, i), text("id", i), text("val", i)}, " "))
		}
	}
	slices.Sort(out)
	for i := range out {
		out[i] = strings.SplitN(out[i], " ", 2)[1]
	}
	return out, tbl
}

func marksOf(t *testing.T, tbl *table.Table) map[string]historyMark {
	t.Helper()
	out := map[string]historyMark{}
	for k, v := range tbl.Properties() {
		if name, ok := strings.CutPrefix(k, markProperty); ok {
			var m historyMark
			if err := json.Unmarshal([]byte(v), &m); err != nil {
				t.Fatal(err)
			}
			_, kind, _ := strings.Cut(name, ".")
			out[kind] = m
		}
	}
	return out
}

func TestChangesAreAllKept(t *testing.T) {
	for _, version := range []int{2, 3} {
		r := newSinkRun(t, version)
		r.live(change{"INSERT", 1, "before"})
		before, _ := r.w.cat.LoadTable(context.Background(), table.Identifier{"s", "t"})
		r.keep("beside", 7)
		r.live(change{"UPDATE", 1, "a"}, change{"UPDATE", 1, "b"}, change{"DELETE", 1, ""}, change{"INSERT", 1, "c"}, change{"INSERT", 2, "x"})
		got, tbl := changesOf(t, r.w)
		if want := []string{"U 1 a", "U 1 b", "D 1 (null)", "I 1 c", "I 2 x"}; !slices.Equal(got, want) {
			t.Fatalf("v%d: %q", version, got)
		}
		if m := marksOf(t, tbl); m["s"].Snapshot != before.CurrentSnapshot().SnapshotID || len(m) != 1 {
			t.Fatalf("v%d: marks %+v", version, m)
		}
		r.want("the newest state", map[string]string{"1": "c", "2": "x"})

		r.send(beginReload)
		r.loaded("t", map[string]string{"1": "c"})
		r.send(complete)
		got, tbl = changesOf(t, r.w)
		if m := marksOf(t, tbl); len(got) != 6 || m["r"].From == "" || m["r"].At == 0 {
			t.Fatalf("v%d: %q, marks %+v", version, got, m)
		}
		r.want("after the reload", map[string]string{"1": "c"})
	}
}

// With only the history kept, the table stays as it was and says so.
func TestChangesInsteadOfTheTable(t *testing.T) {
	r := newSinkRun(t, 2)
	r.live(change{"INSERT", 1, "a"})
	r.keep("instead", 1)
	r.live(change{"UPDATE", 1, "b"})
	r.want("not written", map[string]string{"1": "a"})
	old, _ := r.w.cat.LoadTable(context.Background(), table.Identifier{"s", "t"})
	if got, _ := changesOf(t, r.w); !slices.Equal(got, []string{"U 1 b"}) || old.Properties()[replacedBy] != "t_history" {
		t.Fatalf("%q, %v", got, old.Properties())
	}
}

func TestChangesOfTransformedRows(t *testing.T) {
	r := newSinkRun(t, 2)
	r.keep("beside", 1)
	steps := `"transform_steps":[{"type":"mask","column":"val","strategy":"last4"}],"format"`
	raw := strings.Replace(message(t, []change{{"INSERT", 1, "secret-1234"}, {"UPDATE", 1, "secret-5678"}, {"DELETE", 1, ""}}), `"format"`, steps, 1)
	j := &job{Batch: newBatch()}
	if err := j.Add("1-0", raw); err != nil {
		t.Fatal(err)
	}
	r.w.useHistory(j.Batch)
	if err := prepareJob(context.Background(), r.w, j, r.w.cfg.StepTimeout, NewTransformer); err != nil {
		t.Fatal(err)
	}
	if err := commitJob(context.Background(), r.w, j, r.w.cfg.StepTimeout); err != nil {
		t.Fatal(err)
	}
	got, _ := changesOf(t, r.w)
	if len(got) != 3 || strings.Contains(fmt.Sprint(got), "secret") || !strings.HasSuffix(got[0], "1234") || !strings.HasSuffix(got[1], "5678") {
		t.Fatalf("%q", got)
	}
}

// The changes and the table itself are in the same step.
func TestChangesInOneStep(t *testing.T) {
	r := newBankRun(t, 2)
	r.w.settings.History = map[string]History{"s.a": {"beside", 1}}
	send := func(id int, raw string) {
		m := redis.XMessage{ID: fmt.Sprintf("%d-0", id), Values: map[string]any{"task": raw}}
		r.unacked = append(r.unacked, m)
		r.deliver([]redis.XMessage{m}, 1, false)
	}
	send(1, bankMessage(t, "a", Pos{0, 9, 0}, []bankChange{{"a", 1, "x", Pos{1, 1, 0}}, {"a", 1, "y", Pos{1, 2, 0}}, {"a", 2, "z", Pos{2, 1, 0}}}))
	send(2, `{"format":2,"type":"heartbeat","epoch":1,"safe_pos":[1,9,0]}`)
	log, err := r.w.cat.LoadTable(context.Background(), table.Identifier{"s", "a_changes"})
	if err != nil || r.cat.steps != 1 {
		t.Fatalf("%v after %d steps", err, r.cat.steps)
	}
	if n := log.CurrentSnapshot().Summary.Properties["added-records"]; n != "2" {
		t.Fatalf("%s changes, want those of the first transaction", n)
	}
}

func TestChangeOrder(t *testing.T) {
	in := []string{
		changeOrder("9-0", 900), changeOrder("10-0", 5), changeOrder("10-0", 40), changeOrder("10-2", 0), changeOrder("10-10", 0),
		changeOrder("1798285322422-0", 1<<30-1), changeOrder("1798285322422-1", 0), changeOrder("1798285322422-300000", 0), changeOrder("1798285322423-0", 0),
	}
	for i, s := range in {
		if len(s) != 16 || i > 0 && in[i-1] >= s {
			t.Fatalf("%d: %q", i, in)
		}
	}
}

// Rows with several key columns have an order too, and an entry that comes twice gives the same orders again.
func TestOrderOfSeveralKeys(t *testing.T) {
	raw := `{"format":2,"type":"cdc_transform","dest_schema":"s","dest_table":"t","primary_keys":["a","b"],"schema_id":1,"epoch":1,"safe_pos":[1,0,0],"events":[` +
		`{"op":"I","pk":{"a":1,"b":2},"after":{"a":1,"b":2},"pos":[1,0,0],"ts":5},{"op":"D","pk":{"a":1,"b":2},"after":null,"pos":[1,0,1],"ts":5}]}`
	var got [2][]string
	for i := range got {
		b := newBatch()
		if err := b.Add("7-1", raw); err != nil {
			t.Fatal(err)
		}
		tb := b.Tables["s.t"]
		for j := range tb.Events {
			got[i] = append(got[i], tb.order(&tb.Events[j]))
		}
	}
	if !slices.Equal(got[0], got[1]) || len(got[0]) != 2 || got[0][0] >= got[0][1] {
		t.Fatalf("%q", got)
	}
}
