package main

import (
	"context"
	"fmt"
	"maps"
	"math/rand/v2"
	"strconv"
	"strings"
	"testing"

	"github.com/apache/iceberg-go"
	"github.com/apache/iceberg-go/table"
)

// rowsAndDeletes counts what a reader has to go through: rows, twice when a key is there twice, and live equality deletes.
func rowsAndDeletes(t *testing.T, w *Writer) (rows, deletes int64) {
	t.Helper()
	ctx := context.Background()
	tbl, err := w.cat.LoadTable(ctx, table.Identifier{"s", "t"})
	if err != nil {
		t.Fatal(err)
	}
	read, err := tbl.Scan().ToArrowTable(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer read.Release()
	fs, _ := tbl.FS(ctx)
	manifests, err := tbl.CurrentSnapshot().Manifests(ctx, fs)
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range manifests {
		for e, err := range m.Entries(ctx, fs, true) {
			if err != nil {
				t.Fatal(err)
			}
			if e.DataFile().ContentType() == iceberg.EntryContentEqDeletes {
				deletes += e.DataFile().Count()
			}
		}
	}
	return read.NumRows(), deletes
}

func (r *sinkRun) wantOnce(what string, rows map[string]string) (deletes int64) {
	r.t.Helper()
	r.want(what, rows)
	n, deletes := rowsAndDeletes(r.t, r.w)
	if int(n) != len(rows) {
		r.t.Fatalf("%s: %d rows for %d keys", what, n, len(rows))
	}
	return deletes
}

// A load leaves no deletes behind that remove nothing, neither the first one nor a later one.
func TestLoadsLeaveNoDeadDeletes(t *testing.T) {
	r := newSinkRun(t, 2)
	r.send(beginLoad)
	source := map[string]string{}
	load := func(part int) map[string]string {
		rows := map[string]string{}
		for i := range 50 {
			rows[strconv.Itoa(part*50+i)] = fmt.Sprint("v", part, i)
		}
		maps.Copy(source, rows)
		return rows
	}
	first := load(0)
	r.loaded("t", first)
	r.loaded("t", load(1))
	if n := r.wantOnce("first load", source); n != 0 {
		t.Fatalf("%d deletes after a first load", n)
	}
	r.loaded("t", first) // the same message twice
	r.live(change{"UPDATE", 3, "live"})
	source["3"] = "live"
	r.loaded("t", load(2))
	r.send(complete)
	if n := r.wantOnce("a first load with changes", source); n != 51 {
		t.Fatalf("%d deletes, want one for each key that came twice", n)
	}

	r.send(beginReload)
	delete(source, "7")
	for part := range 3 {
		rows := map[string]string{}
		for i := range 50 {
			if k := strconv.Itoa(part*50 + i); source[k] != "" {
				rows[k] = source[k]
			}
		}
		r.loaded("t", rows)
	}
	before := maps.Clone(source)
	before["7"] = first["7"]
	if n := r.wantOnce("during the reload", before); n < 149 {
		t.Fatalf("%d deletes while the old rows are still there", n)
	}
	r.send(complete)
	if n := r.wantOnce("after the reload", source); n != 0 {
		t.Fatalf("%d deletes after a reload", n)
	}
}

// repeat does what the pipeline does after a commit whose answer got lost.
func (r *sinkRun) repeat(j *job) {
	r.t.Helper()
	for _, tb := range j.Tables {
		tb.again = true
	}
	if err := prepareJob(context.Background(), r.w, j, r.w.cfg.StepTimeout, nil); err != nil {
		r.t.Fatal(err)
	}
	if err := commitJob(context.Background(), r.w, j, r.w.cfg.StepTimeout); err != nil {
		r.t.Fatal(err)
	}
}

func TestRepeatedCommitOfALoad(t *testing.T) {
	r := newSinkRun(t, 2)
	r.send(beginLoad)
	j, acknowledge := r.try(strings.Replace(message(t, []change{{"INSERT", 1, "a"}, {"INSERT", 2, "b"}}), `"format"`, `"snapshot":true,"format"`, 1))
	r.repeat(j)
	acknowledge()
	r.wantOnce("after a second commit", map[string]string{"1": "a", "2": "b"})
}

// Whatever happens during a load, no row may be there twice or be gone.
func TestLoadsWithTrouble(t *testing.T) {
	for seed := range uint64(12) {
		rnd := rand.New(rand.NewPCG(seed, 9))
		r := newSinkRun(t, 2)
		source := map[string]string{}
		for round, begin := range []string{beginLoad, beginReload} {
			r.send(begin)
			for i := range 8 {
				r.live(randomChanges(rnd, source, 6, 60, 100*round+i, func(k int) any { return k })...)
				part := []change{}
				for k, v := range source {
					if n, _ := strconv.Atoi(k); n%8 == i {
						part = append(part, change{"INSERT", n, v})
					}
				}
				if len(part) == 0 {
					continue
				}
				raw := strings.Replace(message(t, part), `"format"`, `"snapshot":true,"format"`, 1)
				switch rnd.IntN(5) {
				case 0: // committed, but the sink stops before the acknowledgement
					r.try(raw)
					r.restart()
				case 1: // delivered twice
					r.send(raw)
				case 2:
					r.restart()
				case 3: // the commit worked, its answer got lost
					j, acknowledge := r.try(raw)
					r.repeat(j)
					acknowledge()
					continue
				}
				r.send(raw)
			}
			// Rows of a first load that came before the change are already in; the rest of the source has to be there.
			r.send(complete)
			r.wantOnce(fmt.Sprintf("seed %d round %d", seed, round), source)
		}
	}
}

func TestFirstWritesFillUp(t *testing.T) {
	f := newFirstWrites()
	f.layers = []keyLayer{newKeyLayer(64 * 100)}
	room, wrong := f.layers[0].room, 0
	for i := range uint64(room) {
		if !f.add(i) {
			wrong++
		}
	}
	for i := range uint64(room) {
		if f.add(i) {
			t.Fatalf("key %d was forgotten", i)
		}
	}
	if len(f.layers) != 1 || wrong > room/20 {
		t.Fatalf("%d layers, %d of %d keys taken for known ones", len(f.layers), wrong, room)
	}
}
