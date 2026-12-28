package erase

import (
	"context"
	"encoding/json"
	"maps"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"dcraft/platform/internal/contract"
	"dcraft/platform/internal/cp"
	"dcraft/platform/internal/lake/laketest"
	"github.com/apache/iceberg-go"
)

const testPerson = "17"

// newTask is an erase job for the row with id 17, with a control plane that allows it. asked is called for every question.
func newTask(t *testing.T, w *laketest.Writer, asked func()) *task {
	t.Helper()
	return newTaskFor(t, w, asked, one{requestID: "r", value: testPerson})
}

func newTaskFor(t *testing.T, w *laketest.Writer, asked func(), who ...one) *task {
	t.Helper()
	old := settleTime
	settleTime = 100 * time.Millisecond
	t.Cleanup(func() { settleTime = old })
	t.Setenv("PERSON_HASH_KEY", strings.Repeat("k", 32))
	key, _ := HashKey()
	var people []map[string]any
	for i, o := range who {
		if o.hash == "" {
			who[i].hash = Hash(key, o.value)
		}
		people = append(people, map[string]any{"erasure_request_id": o.requestID, "person": o.value, "person_hash": who[i].hash})
	}
	t.Setenv("ALLOWED_INTERNAL_HOSTS", "127.0.0.1")
	srv := httptest.NewServer(http.HandlerFunc(func(out http.ResponseWriter, in *http.Request) {
		if strings.Contains(in.URL.Path, "/person") {
			asked()
			_ = json.NewEncoder(out).Encode(map[string]any{"people": people, "key_check": Hash(key, keyCheck), "person_key": "id"})
			return
		}
		_, _ = out.Write([]byte("{}"))
	}))
	t.Cleanup(srv.Close)
	ref, dest := "s.t", "d"
	e := &task{eraser: &eraser{cp: cp.New(srv.URL, "x")}, job: &contract.Job{ID: "j", Kind: contract.JobErase, TableRef: &ref, DestinationID: &dest}}
	e.who = newPeople(key, "id", who)
	e.table = w.Table(t)
	var err error
	if e.fs, err = e.table.FS(context.Background()); err != nil {
		t.Fatal(err)
	}
	if e.col, err = findColumn(e.table.Metadata(), "id"); err != nil {
		t.Fatal(err)
	}
	e.files, e.inv = newReader(e.fs, e.who, e.col), newInventory(e.fs, e.who, e.col)
	return e
}

// The sink replaces and deletes other people's rows in the files that are being rewritten.
func TestEraseWhileVectorsArrive(t *testing.T) {
	ctx := context.Background()
	for _, version := range []int{2, 3} {
		w, r := laketest.New(t, version), rand.New(rand.NewPCG(1, uint64(version)))
		for range 6 {
			if err := w.Batch(r, 200, 300); err != nil {
				t.Fatal(err)
			}
		}
		if w.Model[testPerson] == "" {
			t.Fatal("the person should be in the table")
		}
		w.Skip = testPerson
		asked := 0
		job := newTask(t, w, func() {
			if asked++; asked <= 5 { // the question comes right before each commit
				if err := w.Batch(r, 60, 300); err != nil {
					t.Error(err)
				}
			}
		})
		_, before := laketest.Contents(t, w.Table(t))
		result, err := job.erase(ctx, job)
		if err != nil {
			t.Fatal(err)
		}
		delete(w.Model, testPerson)
		got, after := laketest.Contents(t, w.Table(t))
		if !maps.Equal(got, w.Model) {
			t.Fatalf("format %d: %d rows, want %d, or other values", version, len(got), len(w.Model))
		}
		same := 0
		for k, id := range after {
			if before[k] == id {
				same++
			}
		}
		if version == 3 && same == 0 {
			t.Fatal("no row kept its row id")
		}
		t.Logf("format %d: %+v, %d questions", version, result, asked)
		check := newTask(t, w, func() {}) // a job of its own, as in production: nothing remembered
		found, err := check.verify(ctx, check)
		if err != nil {
			t.Fatal(err)
		}
		if raw, _ := json.Marshal(found); !strings.Contains(string(raw), `"found":0`) {
			t.Fatalf("format %d: %s", version, raw)
		}
	}
}

// Rewriting files during a reload must not make old rows look new.
func TestEraseKeepsReloadMark(t *testing.T) {
	ctx := context.Background()
	w, r := laketest.New(t, 3), rand.New(rand.NewPCG(5, 6))
	for range 3 {
		if err := w.Batch(r, 200, 300); err != nil {
			t.Fatal(err)
		}
	}
	mark := w.Mark(t)
	old := liveUpTo(t, w, mark)
	w.Skip = testPerson
	for range 3 {
		if err := w.Batch(r, 200, 300); err != nil {
			t.Fatal(err)
		}
	}
	all := liveUpTo(t, w, 1<<62)
	job := newTask(t, w, func() {})
	if _, err := job.erase(ctx, job); err != nil {
		t.Fatal(err)
	}
	if now := liveUpTo(t, w, mark); now != old || liveUpTo(t, w, 1<<62) != all {
		t.Fatalf("%d of %d files are from before the reload, want %d of %d", now, liveUpTo(t, w, 1<<62), old, all)
	}
}

func liveUpTo(t *testing.T, w *laketest.Writer, seq int64) (n int) {
	t.Helper()
	ctx := context.Background()
	tbl := w.Table(t)
	fs, err := tbl.FS(ctx)
	if err != nil {
		t.Fatal(err)
	}
	ms, err := tbl.CurrentSnapshot().Manifests(ctx, fs)
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range ms {
		for e, err := range m.Entries(ctx, fs, true) {
			if err != nil {
				t.Fatal(err)
			}
			if e.DataFile().ContentType() == iceberg.EntryContentData && e.DataSequenceNumber() <= seq {
				n++
			}
		}
	}
	return n
}
