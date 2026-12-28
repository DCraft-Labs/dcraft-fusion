package main

import (
	"context"
	"fmt"
	"maps"
	"math/rand/v2"
	"net"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/apache/iceberg-go"
	"github.com/apache/iceberg-go/table"
	"github.com/redis/go-redis/v9"
)

// fakeRedis keeps the hash of the guards and accepts everything else.
type fakeRedis struct{ hash map[string]string }

func (f *fakeRedis) DialHook(redis.DialHook) redis.DialHook {
	return func(context.Context, string, string) (net.Conn, error) {
		return nil, fmt.Errorf("no server in this test")
	}
}

func (f *fakeRedis) ProcessHook(redis.ProcessHook) redis.ProcessHook {
	return func(_ context.Context, cmd redis.Cmder) error { return f.run(cmd) }
}

func (f *fakeRedis) ProcessPipelineHook(redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return func(_ context.Context, cmds []redis.Cmder) error {
		for _, c := range cmds {
			_ = f.run(c)
		}
		return nil
	}
}

func (f *fakeRedis) run(cmd redis.Cmder) error {
	args := cmd.Args()
	switch cmd.Name() {
	case "hget":
		v, ok := f.hash[args[2].(string)]
		if !ok {
			cmd.SetErr(redis.Nil)
			return redis.Nil
		}
		cmd.(*redis.StringCmd).SetVal(v)
	case "hset":
		for i := 2; i+1 < len(args); i += 2 {
			f.hash[fmt.Sprint(args[i])] = fmt.Sprint(args[i+1])
		}
	case "hdel":
		for _, a := range args[2:] {
			delete(f.hash, a.(string))
		}
	}
	return nil
}

// sinkRun drives the same steps as the pipeline, one batch at a time.
type sinkRun struct {
	t      *testing.T
	w      *Writer
	s      *stream
	g      *guards
	redis  *fakeRedis
	entry  int
	agreed *contractList // nil: no data contracts
}

func newSinkRun(t *testing.T, version int) *sinkRun {
	f := &fakeRedis{hash: map[string]string{}}
	rdb := redis.NewClient(&redis.Options{Addr: "none:1"})
	rdb.AddHook(f)
	w := v3Writer(t, t.TempDir(), 2)
	w.version, w.cfg.StepTimeout = version, time.Minute
	r := &sinkRun{t: t, w: w, redis: f, s: &stream{rdb: rdb, conn: "c", stats: newConnStats("c"), alerts: &alerts{conn: "c", open: map[string]*alert{}}}}
	r.restart()
	return r
}

// restart forgets everything that is only in memory.
func (r *sinkRun) restart() {
	r.w.forgetTables()
	r.w.vectors = map[string]*vectorTable{}
	r.g = &guards{load: &SnapshotGuard{touched: map[string]*touchedKeys{}}, truncations: Truncations{}, alerts: r.s.alerts,
		reloads: restoreReloads(r.redis.hash), reloading: map[string]uint64{}, reloadIn: map[string]*loadID{}, outside: map[string]bool{}}
	for name, t := range r.g.reloads.tables {
		r.g.reloading[name] = t.epoch
	}
}

func (r *sinkRun) try(raw string) (*job, func()) {
	r.t.Helper()
	ctx := context.Background()
	r.entry++
	j := &job{Batch: newBatch()}
	if err := j.Add(fmt.Sprintf("%d-0", 1000+r.entry), raw); err != nil {
		j.setAside(fmt.Sprintf("%d-0", 1000+r.entry), raw, err)
	}
	r.w.useHistory(j.Batch)
	r.g.filter("c", j.Batch)
	r.agreed.filter(ctx, j.Batch, func(err error) { r.t.Error(err) })
	must := func(err error) {
		r.t.Helper()
		if err != nil {
			r.t.Fatal(err)
		}
	}
	must(prepareJob(ctx, r.w, j, time.Minute, nil))
	must(r.g.reloads.before(ctx, r.w, j.Batch))
	must(commitJob(ctx, r.w, j, time.Minute))
	must(r.g.reloads.after(ctx, r.w, r.s, j.Batch))
	r.g.reloads.note(j.prepared)
	return j, func() { r.s.finish(ctx, j.Batch, &laterChange{}, r.g.reloads, func() []deadLetter { return nil }) }
}

func (r *sinkRun) send(raw string) {
	r.t.Helper()
	_, ack := r.try(raw)
	ack()
}

func (r *sinkRun) live(c ...change) { r.t.Helper(); r.send(message(r.t, c)) }

func (r *sinkRun) loaded(table string, rows map[string]string) {
	r.t.Helper()
	var c []change
	for k, v := range rows {
		n, _ := strconv.Atoi(k)
		c = append(c, change{"INSERT", n, v})
	}
	raw := strings.Replace(message(r.t, c), `"format"`, `"snapshot":true,"format"`, 1)
	r.send(strings.Replace(raw, `"dest_table":"t"`, `"dest_table":"`+table+`"`, 1))
}

const (
	beginLoad   = `{"format":2,"type":"snapshot_begin","connection_id":"c","dest_schema":"s","dest_table":"t","reload":false}`
	beginReload = `{"format":2,"type":"snapshot_begin","connection_id":"c","dest_schema":"s","dest_table":"t","reload":true}`
	complete    = `{"format":2,"type":"snapshot_complete","connection_id":"c"}`
)

func (r *sinkRun) want(what string, rows map[string]string) {
	r.t.Helper()
	if got, _ := contents(r.t, r.w); !maps.Equal(got, rows) {
		r.t.Fatalf("%s: %v, want %v", what, got, rows)
	}
}

func (r *sinkRun) kept() bool {
	for _, a := range r.s.alerts.open {
		if a.kind == "sink_reload_kept" {
			return true
		}
	}
	return false
}

func TestReloadEqualsSource(t *testing.T) {
	for _, version := range []int{2, 3} {
		for seed := range uint64(6) {
			rnd := rand.New(rand.NewPCG(seed, uint64(version)))
			r := newSinkRun(t, version)
			source := map[string]string{}
			for i := range 4 {
				r.live(randomChanges(rnd, source, 30, 60, i, func(k int) any { return k })...)
			}
			for k := range source { // gone at the source, and nobody told us
				if rnd.IntN(3) == 0 {
					delete(source, k)
				}
			}
			r.send(beginReload)
			for i := range 6 {
				part := map[string]string{}
				for k, v := range source {
					if n, _ := strconv.Atoi(k); n%6 == i {
						part[k] = v
					}
				}
				// Read from the source first, then overtaken by a live change.
				r.live(randomChanges(rnd, source, 8, 60, 100+i, func(k int) any { return k })...)
				if len(part) > 0 {
					r.loaded("t", part)
				}
				if rnd.IntN(3) == 0 {
					r.send(beginReload) // sent again
				}
			}
			r.send(complete)
			r.want(fmt.Sprintf("v%d seed %d", version, seed), source)
			if r.kept() || r.redis.hash["reload:s.t"] != "" {
				t.Fatalf("not finished: %v", r.redis.hash)
			}
			r.live(change{"UPDATE", 3, "later"}) // the table still works
			source["3"] = "later"
			r.want("after the reload", source)
		}
	}
}

func TestReloadAcrossRestarts(t *testing.T) {
	r := newSinkRun(t, 3)
	r.live(change{"INSERT", 1, "a"}, change{"INSERT", 2, "gone"}, change{"INSERT", 3, "c"})
	r.send(beginReload)
	r.restart()
	r.loaded("t", map[string]string{"1": "a"})
	// Committed, but the sink stops before it can acknowledge: the batch comes again.
	raw := strings.Replace(message(t, []change{{"INSERT", 3, "c"}}), `"format"`, `"snapshot":true,"format"`, 1)
	r.try(raw)
	r.restart()
	r.send(raw)
	r.try(complete)
	r.want("removed before the acknowledgement", map[string]string{"1": "a", "3": "c"})
	r.restart()
	r.send(complete)
	r.want("completed twice", map[string]string{"1": "a", "3": "c"})
	r.live(change{"INSERT", 4, "d"})
	r.send(beginReload)
	r.loaded("t", map[string]string{"4": "d"})
	r.send(complete)
	r.want("a second reload", map[string]string{"4": "d"})
}

func TestReloadKeepsWhenInDoubt(t *testing.T) {
	all := map[string]string{"1": "a", "2": "gone"}
	start := func() *sinkRun {
		r := newSinkRun(t, 3)
		r.live(change{"INSERT", 1, "a"}, change{"INSERT", 2, "gone"})
		r.send(beginReload)
		return r
	}
	t.Run("not complete", func(t *testing.T) {
		r := start()
		r.loaded("t", map[string]string{"1": "a"})
		r.want("no snapshot_complete", all)
	})
	t.Run("message set aside", func(t *testing.T) {
		r := start()
		r.loaded("t", map[string]string{"1": "a"})
		r.send(`{"format":2,"type":"cdc_transform","dest_schema":"s","dest_table":"t","events":[{]}`)
		r.restart()
		r.send(complete)
		r.want("a message was set aside", all)
		if !r.kept() {
			t.Fatal("nobody was told")
		}
	})
	t.Run("lost entries", func(t *testing.T) {
		r := start()
		r.loaded("t", map[string]string{"1": "a"})
		r.redis.hash["reload_lost"] = fmt.Sprint(entryOrder("2000-0"))
		r.send(complete)
		r.want("entries were lost", all)
	})
	t.Run("nobody asked for a reload", func(t *testing.T) {
		r := newSinkRun(t, 3)
		r.live(change{"INSERT", 1, "a"}, change{"INSERT", 2, "gone"})
		r.send(beginLoad)
		r.loaded("t", map[string]string{"1": "a"})
		r.send(complete)
		r.want("a first load", all)
	})
	t.Run("merged by another service", func(t *testing.T) {
		r := start()
		r.loaded("t", map[string]string{"1": "a"})
		rewriteWithoutJob(t, r.w, "s")
		r.send(message(t, []change{{"INSERT", 3, "c"}})) // Nessie shows only this snapshot, not the foreign one
		all["3"] = "c"
		r.send(complete)
		r.want("files were merged", all)
		if !r.kept() {
			t.Fatal("nobody was told")
		}
	})
}

// In a new epoch the source sends every row again. What was deleted while its log was gone, nobody says.
func TestReloadStartsAnewInHigherEpoch(t *testing.T) {
	begin := func(epoch int) string {
		return strings.Replace(beginReload, `"reload"`, fmt.Sprintf(`"epoch":%d,"reload"`, epoch), 1)
	}
	r := newSinkRun(t, 3)
	r.live(change{"INSERT", 1, "gone first"})
	r.send(begin(1))
	r.loaded("t", map[string]string{"2": "gone later", "3": "c"})
	r.restart()
	r.send(begin(1)) // the same epoch: loaded rows do not come again
	r.loaded("t", map[string]string{"4": "d"})
	id, before, _ := reloadMark(tableOf(t, r).Properties())
	r.try(begin(2)) // not acknowledged, so it comes again
	r.restart()
	r.entry-- // with the same entry ID
	r.send(begin(2))
	if now, at, open := reloadMark(tableOf(t, r).Properties()); !open || now == id || at <= before {
		t.Fatalf("the mark is %s %d, was %s %d", now, at, id, before)
	}
	r.restart()
	r.loaded("t", map[string]string{"3": "c", "4": "d"})
	r.send(complete)
	r.want("after the second epoch", map[string]string{"3": "c", "4": "d"})
	if r.kept() || r.redis.hash["reload:s.t"] != "" {
		t.Fatalf("not finished: %v", r.redis.hash)
	}
}

func tableOf(t *testing.T, r *sinkRun) *table.Table {
	t.Helper()
	_, tbl := contents(t, r.w)
	return tbl
}

func TestReloadOfAnEmptyTable(t *testing.T) {
	r := newSinkRun(t, 3)
	r.live(change{"INSERT", 1, "gone"})
	r.send(beginReload)
	r.live(change{"INSERT", 2, "new"})
	r.send(complete)
	r.want("only the row written since", map[string]string{"2": "new"})
}

// Loads begin table by table, so one can be asked for again while another is in the middle of its first load.
func TestReloadLeavesOtherTablesAlone(t *testing.T) {
	r := newSinkRun(t, 3)
	other := strings.Replace(beginReload, `"dest_table":"t"`, `"dest_table":"other"`, 1)
	r.loaded("other", map[string]string{"1": "x"})
	r.send(beginLoad)
	r.loaded("t", map[string]string{"1": "first page"})
	r.live(change{"UPDATE", 2, "newer"})
	r.send(other)
	r.loaded("other", map[string]string{"1": "x"})
	r.loaded("t", map[string]string{"2": "older", "3": "second page"})
	r.send(complete)
	r.want("the first load of t", map[string]string{"1": "first page", "2": "newer", "3": "second page"})
}

// A change from before the reload must not keep the loaded row out: its own row is removed at the end.
func TestReloadForgetsEarlierChanges(t *testing.T) {
	r := newSinkRun(t, 3)
	r.loaded("other", map[string]string{"1": "x"}) // a load is running, so changes are noted
	r.live(change{"INSERT", 1, "a"}, change{"INSERT", 2, "b"})
	r.send(beginReload)
	r.live(change{"UPDATE", 2, "newest"})
	r.send(beginReload) // sent again: the change since the first one still counts
	r.loaded("t", map[string]string{"1": "a", "2": "b"})
	r.send(complete)
	r.want("after the reload", map[string]string{"1": "a", "2": "newest"})

	// The same after a restart, from the stored pieces.
	g, now := NewSnapshotGuard(), NewSnapshotGuard()
	noted := func(key string) [][]byte {
		return g.Filter(map[string]*TableBatch{"s.t": {Events: []Event{{PK: key, Epoch: 1}}}})
	}
	pieces := append(append(noted("old"), g.forget("s.t")), noted("new")...)
	for _, p := range pieces {
		if !now.restore(string(p)) {
			t.Fatalf("%q cannot be read", p)
		}
	}
	if len(pieces) != 3 || !maps.Equal(now.touched["s.t"].keys, g.touched["s.t"].keys) || len(now.touched["s.t"].keys) != 1 {
		t.Fatalf("%d pieces, %v restored, want %v", len(pieces), now.touched["s.t"], g.touched["s.t"])
	}
}

// rewriteWithoutJob commits a replace snapshot that is not ours.
func rewriteWithoutJob(t *testing.T, w *Writer, schema string) {
	t.Helper()
	ctx := context.Background()
	tbl, err := w.cat.LoadTable(ctx, table.Identifier{schema, "t"})
	if err != nil {
		t.Fatal(err)
	}
	tasks, err := tbl.Scan().PlanFiles(ctx)
	if err != nil {
		t.Fatal(err)
	}
	byPartition := map[string][]table.FileScanTask{}
	for _, task := range tasks {
		p := fmt.Sprint(task.File.Partition())
		byPartition[p] = append(byPartition[p], task)
	}
	var groups []table.CompactionTaskGroup
	for p, tasks := range byPartition {
		groups = append(groups, table.CompactionTaskGroup{PartitionKey: p, Tasks: tasks})
	}
	tx := tbl.NewTransaction()
	if _, err := tx.RewriteDataFiles(ctx, groups, table.RewriteDataFilesOptions{SnapshotProps: iceberg.Properties{}}); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
}

func TestRetryWait(t *testing.T) {
	var before time.Duration
	for i := 1; i < 100; i++ {
		d := retryWait(i)
		if d < before || d > time.Minute {
			t.Fatalf("attempt %d waits %v", i, d)
		}
		before = d
	}
	if before != time.Minute {
		t.Fatal("never reaches the longest wait")
	}
}
