package upkeep

import (
	"context"
	"encoding/json"
	"fmt"
	"io/fs"
	"maps"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"dcraft/platform/internal/lake"
	"dcraft/platform/internal/lake/laketest"
	"github.com/apache/iceberg-go/table"
)

// fakeNessie answers like Nessie 0.92.1: every version of a table is a metadata file of its own that shows one
// snapshot, and commits name them.
type fakeNessie struct {
	*testing.T
	w       *laketest.Writer
	r       *rand.Rand
	folder  string
	commits []fakeCommit
	refs    map[string]int // place in commits
	broken  string         // answers with an error when the address contains this
	calls   int
	srv     *httptest.Server
}

type fakeCommit struct {
	at       time.Time
	metadata string
	contents map[string]string
}

const day = 24 * time.Hour

func newFakeNessie(t *testing.T) *fakeNessie {
	t.Setenv("ALLOWED_INTERNAL_HOSTS", "127.0.0.1")
	f := &fakeNessie{T: t, w: laketest.New(t, 2), r: rand.New(rand.NewPCG(1, 2)), refs: map[string]int{}}
	f.folder = strings.TrimPrefix(f.w.Table(t).Location(), "file://")
	f.srv = httptest.NewServer(f)
	t.Cleanup(f.srv.Close)
	return f
}

// write commits a batch that is some days old, with all of its files.
func (f *fakeNessie) write(age time.Duration) int {
	f.Helper()
	before := f.disk()
	if err := f.w.Batch(f.r, 30, 60); err != nil {
		f.Fatal(err)
	}
	tbl := f.w.Table(f.T)
	at := strings.TrimPrefix(tbl.MetadataLocation(), "file://")
	raw, err := os.ReadFile(at)
	if err != nil {
		f.Fatal(err)
	}
	var meta map[string]any
	if err := json.Unmarshal(raw, &meta); err != nil {
		f.Fatal(err)
	}
	snaps := meta["snapshots"].([]any)
	meta["snapshots"] = snaps[len(snaps)-1:]
	meta["snapshot-log"], meta["metadata-log"] = []any{}, []any{}
	if raw, err = json.Marshal(meta); err != nil {
		f.Fatal(err)
	}
	if err := os.WriteFile(at, raw, 0o600); err != nil {
		f.Fatal(err)
	}
	when := time.Now().Add(-age)
	for path := range f.disk() {
		if !before[path] || path == at {
			_ = os.Chtimes(path, when, when)
		}
	}
	vals, _ := laketest.Contents(f.T, f.w.Table(f.T))
	f.commits = append(f.commits, fakeCommit{when, at, vals})
	f.refs["main"] = len(f.commits) - 1
	return len(f.commits) - 1
}

func (f *fakeNessie) disk() map[string]bool {
	out := map[string]bool{}
	_ = filepath.WalkDir(f.folder, func(p string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() && !strings.HasPrefix(d.Name(), ".") {
			out[p] = true
		}
		return nil
	})
	return out
}

func (f *fakeNessie) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.calls++
	path, _ := url.PathUnescape(r.URL.EscapedPath())
	path = strings.TrimPrefix(path, "/api/v2/trees")
	if f.broken != "" && strings.Contains(path, f.broken) {
		http.Error(w, "no", http.StatusInternalServerError)
		return
	}
	hash := func(i int) string { return fmt.Sprintf("c%d", i) }
	table := func(i int) map[string]any {
		return map[string]any{"type": "ICEBERG_TABLE", "id": "id1", "metadataLocation": f.commits[i].metadata}
	}
	answer := map[string]any{"hasMore": false}
	if path == "/-" {
		answer["reference"] = map[string]any{"name": "main"}
	} else if path == "" {
		var refs []any
		for _, name := range slices.Sorted(maps.Keys(f.refs)) {
			refs = append(refs, map[string]any{"name": name, "hash": hash(f.refs[name])})
		}
		if len(refs) > 1 && r.URL.Query().Get("page-token") == "" { // in two pages
			answer["hasMore"], answer["token"], refs = true, "next", refs[:1]
		} else if len(refs) > 1 {
			refs = refs[1:]
		}
		answer["references"] = refs
	} else {
		var i int
		ref, what, _ := strings.Cut(strings.TrimPrefix(path, "/"), "/")
		_, at, _ := strings.Cut(ref, "@")
		_, _ = fmt.Sscanf(at, "c%d", &i)
		if what == "entries" {
			name := []string{"s", "t"}
			if !strings.HasPrefix(ref, "main") {
				name = []string{"other", "renamed"}
			}
			answer["entries"] = []any{map[string]any{"type": "ICEBERG_TABLE", "name": map[string]any{"elements": name}, "contentId": "id1", "content": table(i)}}
		} else {
			var log []any
			for ; i >= 0; i-- {
				log = append(log, map[string]any{"commitMeta": map[string]any{"hash": hash(i), "commitTime": f.commits[i].at},
					"operations": []any{map[string]any{"type": "PUT", "content": table(i)}}})
			}
			answer["logEntries"] = log
		}
	}
	_ = json.NewEncoder(w).Encode(answer)
}

func (f *fakeNessie) sweep(keepDays int) (*sweep, error) {
	tbl := f.w.Table(f.T)
	tbl.Settings = lake.Settings{Catalog: "nessie", URI: f.srv.URL + "/iceberg/"}
	return newSweep(context.Background(), tbl, &lake.NessieHistory{}, settings{KeepDays: keepDays, KeepSnapshots: 1, TargetFileMB: 1})
}

func (f *fakeNessie) run(s *sweep) *removedResult {
	f.Helper()
	res := &removedResult{}
	if err := s.delete(context.Background(), s.unused(), res); err != nil {
		f.Fatal(err)
	}
	return res
}

// reads reports whether a version still has all of its files and rows.
func (f *fakeNessie) reads(i int) bool {
	c := f.commits[i]
	tbl, err := table.NewFromLocation(context.Background(), table.Identifier{"s", "t"}, c.metadata, f.w.Table(f.T).Table.FS, nil)
	if err != nil {
		return false
	}
	_, recs, err := tbl.Scan().ToArrowRecords(context.Background())
	if err != nil {
		return false
	}
	rows := 0
	for rec, err := range recs {
		if err != nil {
			return false
		}
		rows += int(rec.NumRows())
		rec.Release()
	}
	return rows == len(c.contents)
}

func (f *fakeNessie) expect(readable ...int) {
	f.Helper()
	for i := range f.commits {
		if want := slices.Contains(readable, i); f.reads(i) != want {
			f.Errorf("version %d: readable is %v, want %v", i, !want, want)
		}
	}
}

// merge rewrites the table, so that old data files are no longer used by newer versions.
func (f *fakeNessie) merge() {
	f.Helper()
	if res, _ := compactAll(f.T, f.w); res.FilesBefore <= res.FilesAfter {
		f.Fatalf("nothing merged: %+v", res)
	}
}

func (f *fakeNessie) fill() {
	for _, age := range []time.Duration{20 * day, 18 * day, 16 * day, 14 * day, 13 * day, 12 * day} {
		f.write(age)
	}
	f.merge()
	f.write(10 * day)
	f.write(4 * day)
	f.write(time.Hour)
}

func TestSweepKeepsWhatIsReached(t *testing.T) {
	f := newFakeNessie(t)
	f.fill()
	f.refs["audit"], f.refs["v1.0"] = 1, 3 // a branch and a tag on old commits, where the table has another name
	junk, own := f.folder+"/data/upload.parquet", f.folder+"/data/readme.txt"
	young := f.folder + "/data/young.parquet"
	for _, p := range []string{junk, own, young} {
		if err := os.WriteFile(p, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		if p != young {
			_ = os.Chtimes(p, time.Now().Add(-9*day), time.Now().Add(-9*day))
		}
	}
	s, err := f.sweep(5)
	if err != nil {
		t.Fatal(err)
	}
	res := f.run(s)
	// 6 was current five days ago; 7 and 8 are younger.
	f.expect(1, 3, 6, 7, 8)
	disk := f.disk()
	if disk[junk] || !disk[own] || !disk[young] || res.Files == 0 || res.Bytes == 0 || res.Snapshots == 0 {
		t.Fatalf("%+v, unused upload %v, somebody's file %v, young upload %v", res, disk[junk], disk[own], disk[young])
	}
	if vals, _ := laketest.Contents(t, f.w.Table(t)); !maps.Equal(vals, f.w.Model) {
		t.Fatal("rows changed")
	}
	if s, err = f.sweep(5); err != nil || len(s.unused()) != 0 {
		t.Fatalf("a second run finds more: %v", err)
	}
	delete(f.refs, "audit")
	if s, err = f.sweep(5); err != nil {
		t.Fatal(err)
	}
	f.run(s)
	f.expect(3, 6, 7, 8)
}

func TestSweepKeepsWhatARecentCommitNames(t *testing.T) {
	f := newFakeNessie(t)
	f.fill()
	// Three days ago somebody went back to an old version for an hour.
	back := f.commits[2]
	back.at = time.Now().Add(-3 * day)
	f.commits = slices.Insert(f.commits, 8, back)
	f.refs["main"] = len(f.commits) - 1
	s, err := f.sweep(5)
	if err != nil {
		t.Fatal(err)
	}
	f.run(s)
	f.expect(2, 6, 7, 8, 9)
}

func TestSweepSeesChangesDuringTheRun(t *testing.T) {
	f := newFakeNessie(t)
	f.fill()
	s, err := f.sweep(5)
	if err != nil {
		t.Fatal(err)
	}
	s.beforeDelete = func() {
		if len(f.commits) == 9 {
			f.write(0)        // the sink goes on
			f.refs["fix"] = 0 // and somebody makes a branch from an old commit
		}
	}
	f.run(s)
	f.expect(0, 6, 7, 8, 9)
}

func TestSweepAfterACrash(t *testing.T) {
	f := newFakeNessie(t)
	f.fill()
	s, err := f.sweep(5)
	if err != nil {
		t.Fatal(err)
	}
	files := s.unused()
	if !files[len(files)-1].isMetadata() || files[0].isMetadata() {
		t.Fatal("metadata files must be last")
	}
	if err := s.delete(context.Background(), files[:len(files)/2], &removedResult{}); err != nil {
		t.Fatal(err)
	}
	for _, i := range []int{6, 7, 8} {
		if !f.reads(i) {
			t.Fatalf("version %d is broken", i)
		}
	}
	if s, err = f.sweep(5); err != nil {
		t.Fatal(err)
	}
	if rest := s.unused(); len(rest) != len(files)-len(files)/2 {
		t.Fatalf("%d files are left, the next run finds %d", len(files)-len(files)/2, len(rest))
	}
	f.run(s)
	f.expect(6, 7, 8)
	if left, err := f.sweep(5); err != nil || len(left.unused()) != 0 {
		t.Fatal("the next run did not finish the work", err)
	}
}

func TestSweepDeletesNothingWhenSomethingIsUnknown(t *testing.T) {
	for _, broken := range []string{"/entries", "/history", "/-", "audit", "head"} {
		f := newFakeNessie(t)
		f.fill()
		f.refs["audit"], f.broken = 1, broken
		if broken == "head" { // the version behind a branch has lost a file
			tbl, err := table.NewFromLocation(context.Background(), nil, f.commits[1].metadata, f.w.Table(t).Table.FS, nil)
			if err != nil {
				t.Fatal(err)
			}
			_ = os.Remove(strings.TrimPrefix(tbl.CurrentSnapshot().ManifestList, "file://"))
		}
		before := f.disk()
		if _, err := f.sweep(5); err == nil {
			t.Errorf("%s: no error", broken)
		}
		// The same when Nessie goes away between looking and deleting.
		if broken != "head" {
			f.broken = ""
			s, err := f.sweep(5)
			if err != nil {
				t.Fatal(err)
			}
			f.broken = broken
			f.refs["new"] = 2
			if broken == "audit" || broken == "/-" {
				f.broken = "new"
			}
			if err := s.delete(context.Background(), s.unused(), &removedResult{}); err == nil {
				t.Errorf("%s during the run: no error", broken)
			}
		}
		if !maps.Equal(before, f.disk()) {
			t.Errorf("%s: files were deleted", broken)
		}
	}
}

// Many tables share the commits of one server: they are read once.
func TestNessieHistoryIsReadOnce(t *testing.T) {
	f := newFakeNessie(t)
	f.fill()
	tbl := f.w.Table(t)
	tbl.Settings = lake.Settings{Catalog: "nessie", URI: f.srv.URL + "/iceberg/"}
	var history lake.NessieHistory
	calls := func() int {
		before := f.calls
		if _, err := newSweep(context.Background(), tbl, &history, settings{KeepDays: 5, KeepSnapshots: 1}); err != nil {
			t.Fatal(err)
		}
		return f.calls - before
	}
	first, second := calls(), calls()
	f.write(0)
	if third := calls(); second != first-1 || third != first {
		t.Fatalf("%d, %d and %d requests", first, second, third)
	}
}
