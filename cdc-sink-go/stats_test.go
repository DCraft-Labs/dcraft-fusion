package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
)

func parsed(t *testing.T, raws ...string) map[string]*TableBatch {
	t.Helper()
	tables, _, err := ParseTasks(raws)
	if err != nil {
		t.Fatal(err)
	}
	for _, tb := range tables {
		tb.Counts = countOps(tb.Events)
	}
	return tables
}

// batch is a table batch of n inserts, for tests that only care about counts.
func batch(n int64) map[string]*TableBatch {
	return map[string]*TableBatch{"dw.t": {Schema: "dw", Table: "t", Counts: opCounts{Inserts: n}}}
}

func TestConnStatsSnapshot(t *testing.T) {
	cs := newConnStats("conn-123")
	cs.RecordCommit(batch(500), time.Millisecond)
	cs.RecordError(errors.New("catalog timeout"))

	snap, cur := cs.Snapshot(0, 5.0)
	if cur != 500 || snap.EventsApplied != 500 || snap.Commits != 1 {
		t.Fatalf("unexpected commit stats: %+v", snap)
	}
	if snap.EventsPerSec != 100.0 {
		t.Fatalf("expected 100/s, got %v", snap.EventsPerSec)
	}
	if snap.EventsLastHour != 500 {
		t.Fatalf("expected EventsLastHour=500, got %v", snap.EventsLastHour)
	}
	if snap.Errors != 1 || snap.LastError != "catalog timeout" || snap.LastErrorAt == "" {
		t.Fatalf("unexpected error stats: %+v", snap)
	}
	if snap.LastCommitAt == "" || snap.UpdatedAt == "" {
		t.Fatalf("expected timestamps populated: %+v", snap)
	}
}

func TestActivityCountsByOpAndTable(t *testing.T) {
	cs := newConnStats("c")
	cs.RecordCommit(parsed(t,
		`{"dest_schema":"dw","dest_table":"orders","primary_key":"id","source_schema":"shop","events":[`+
			`{"op":"INSERT","pk":{"id":1},"after":{"id":1}},{"op":"UPDATE","pk":{"id":1},"after":{"id":1}},`+
			`{"op":"DELETE","pk":{"id":2},"after":null}]}`,
		// a snapshot row is an insert whatever its op; a null source_schema must not break parsing
		`{"snapshot":true,"dest_schema":"dw","dest_table":"users","primary_key":"id","source_schema":null,"events":[`+
			`{"op":"UPDATE","pk":{"id":7},"after":{"id":7}}]}`,
	), 1500*time.Millisecond)

	a := cs.Activity(time.Now())
	if len(a.Minutes) < 1 || len(a.Minutes) > 2 { // 2 if the minute turned over mid-test
		t.Fatalf("minutes must start when the sink did, got %d", len(a.Minutes))
	}
	var sum opCounts
	for _, m := range a.Minutes {
		sum.add(m.opCounts)
	}
	if (sum != opCounts{Inserts: 2, Updates: 1, Deletes: 1}) {
		t.Fatalf("minute counts: %+v", sum)
	}
	if len(a.Tables) != 2 || a.Tables[0].Table != "shop.orders" || a.Tables[0].DestinationTable != "dw.orders" ||
		a.Tables[0].Inserts1h != 1 || a.Tables[0].Updates1h != 1 || a.Tables[0].Deletes1h != 1 ||
		a.Tables[1].Table != "dw.users" || a.Tables[1].Inserts1h != 1 || a.Tables[1].LastCommitAt == "" {
		t.Fatalf("tables: %+v", a.Tables)
	}
	c := a.Commits[0]
	if len(a.Commits) != 1 || c.Seq != 1 || c.DurationMs != 1500 || c.Inserts != 2 || c.Deletes != 1 ||
		len(c.Tables) != 2 || c.Tables[0].Table != "shop.orders" || c.Tables[0].Rows != 3 {
		t.Fatalf("commit: %+v", c)
	}

	// wire format of the contract: op counts are flat fields
	b, err := json.Marshal(a)
	if err != nil {
		t.Fatal(err)
	}
	var w map[string][]map[string]any
	_ = json.Unmarshal(b, &w) // updated_at is a string: that one error is expected
	for _, k := range []string{"inserts", "updates", "deletes"} {
		if _, ok := w["minutes"][0][k]; !ok {
			t.Fatalf("minute lacks %q: %s", k, b)
		}
		if _, ok := w["commits"][0][k]; !ok {
			t.Fatalf("commit lacks %q: %s", k, b)
		}
	}
}

func TestActivityIdleAndEmptyBatch(t *testing.T) {
	cs := newConnStats("c")
	cs.RecordCommit(map[string]*TableBatch{}, 0) // snapshot marker only
	b, _ := json.Marshal(cs.Activity(time.Now()))
	a := cs.Activity(time.Now())
	if a.Commits == nil || a.Tables == nil || len(a.Commits) != 0 || len(a.Tables) != 0 {
		t.Fatalf("idle payload must have empty lists: %s", b)
	}
	if snap, _ := cs.Snapshot(0, 5); snap.Commits != 1 {
		t.Fatalf("empty batch still counts as a commit, as before: %+v", snap)
	}
}

func TestActivityRings(t *testing.T) {
	cs := newConnStats("c")
	for i := 0; i < activityCommits+5; i++ {
		cs.RecordCommit(batch(1), 0)
	}
	a := cs.Activity(time.Now())
	if len(a.Commits) != activityCommits || a.Commits[0].Seq != activityCommits+5 || a.Commits[len(a.Commits)-1].Seq != 6 {
		t.Fatalf("want the newest %d commits, newest first: %d %d", activityCommits, len(a.Commits), a.Commits[0].Seq)
	}

	// an idle hour later: 60 zero buckets, nothing left in the 1h table sums
	a = cs.Activity(time.Now().Add(2 * time.Hour))
	if len(a.Minutes) != activityMinutes || a.Tables[0].Inserts1h != 0 || a.Tables[0].LastCommitAt == "" {
		t.Fatalf("after 2h: %d minutes, %+v", len(a.Minutes), a.Tables[0])
	}
	for i, m := range a.Minutes {
		if m.total() != 0 || (i > 0 && m.T <= a.Minutes[i-1].T) {
			t.Fatalf("minute %d: %+v", i, m)
		}
	}

	var r hourRing
	r.add(100, opCounts{Inserts: 1})
	r.add(160, opCounts{Updates: 1}) // same slot, an hour later: replaces
	if r.at(100).total() != 0 || r.sum(160).total() != 1 {
		t.Fatalf("ring slot not reset: %+v", r.sum(160))
	}

	many := map[string]*TableBatch{}
	for i := 0; i < activityTablesPerCommit+3; i++ {
		many[fmt.Sprintf("dw.t%03d", i)] = &TableBatch{Counts: opCounts{Inserts: int64(i + 1)}}
	}
	cs = newConnStats("c")
	cs.RecordCommit(many, 0)
	c := cs.Activity(time.Now()).Commits[0]
	if len(c.Tables) != activityTablesPerCommit || c.TablesTotal != activityTablesPerCommit+3 || c.Tables[0].Rows != int64(activityTablesPerCommit+3) {
		t.Fatalf("table cap: %d of %d, first %+v", len(c.Tables), c.TablesTotal, c.Tables[0])
	}
}

// The commit path must not allocate per event: recording costs the same for 1 event as for a million.
func TestRecordCommitAllocs(t *testing.T) {
	cs := newConnStats("c")
	small, big := batch(1), batch(1_000_000)
	cs.RecordCommit(small, 0) // creates the table entry
	a := testing.AllocsPerRun(100, func() { cs.RecordCommit(small, 0) })
	b := testing.AllocsPerRun(100, func() { cs.RecordCommit(big, 0) })
	if a > 1 || b > 1 {
		t.Fatalf("allocs per commit: %v / %v", a, b)
	}
}

// What the last error says is shown to people. DuckDB repeats the value that a step fails on.
func TestErrorsHoldNoValuesOfRows(t *testing.T) {
	const canary = "canary-4711"
	db, err := NewTransformer()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	cause := db.run(context.Background(), "SELECT CAST(v AS INTEGER) FROM (SELECT '"+canary+"' AS v)")
	if cause == nil || !strings.Contains(cause.Error(), canary) {
		t.Fatal("DuckDB does not repeat the value any more:", cause)
	}
	cs := newConnStats("c")
	for _, err := range []error{&badMessage{task: anyTask, err: &transformError{cause, "a transform step fails on it"}},
		fmt.Errorf("s.t: %w", &transformError{cause, "the transform steps ran out of time or memory"})} {
		cs.RecordError(err)
		if got, _ := cs.Snapshot(0, 1); strings.Contains(fmt.Sprintf("%+v", got), canary) || strings.Contains(failureText(err), canary) {
			t.Error("the value is in the last error")
		}
	}
}
