package upkeep

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"dcraft/platform/internal/lake"
	"dcraft/platform/internal/lake/laketest"
	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/arrow-go/v18/arrow/memory"
	"github.com/apache/iceberg-go"
	"github.com/apache/iceberg-go/table"
)

// classy is the small S3 with storage classes and uploads.
type classy struct {
	sync.Mutex
	bucket
	class map[string]string
}

func (c *classy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	c.Lock()
	defer c.Unlock()
	key := strings.TrimPrefix(strings.TrimPrefix(r.URL.Path, "/b"), "/")
	switch {
	case r.URL.Query().Has("versioning"):
		_, _ = io.WriteString(w, "<VersioningConfiguration/>")
	case r.Method == http.MethodPut && r.Header.Get("x-amz-copy-source") != "":
		from, _ := url.PathUnescape(r.Header.Get("x-amz-copy-source"))
		from = strings.TrimPrefix(strings.TrimPrefix(from, "/"), "b/")
		c.files[key], c.age[key] = c.files[from], 0
		if class := r.Header.Get("x-amz-storage-class"); class != "" {
			c.class[key] = class
		}
		_, _ = io.WriteString(w, "<CopyObjectResult><ETag>x</ETag></CopyObjectResult>")
	case r.Method == http.MethodPut:
		c.files[key], _ = io.ReadAll(r.Body)
	case r.Method == http.MethodGet && key != "" && c.files[key] != nil:
		http.ServeContent(w, r, key, c.at(key), bytes.NewReader(c.files[key]))
	case r.Method == http.MethodGet && key == "":
		rec := httptest.NewRecorder()
		c.bucket.ServeHTTP(rec, r)
		out := rec.Body.String()
		for name, class := range c.class {
			out = strings.ReplaceAll(out, "<Key>"+name+"</Key>", "<Key>"+name+"</Key><StorageClass>"+class+"</StorageClass>")
		}
		_, _ = io.WriteString(w, out)
	default:
		c.bucket.ServeHTTP(w, r)
	}
}

func onClassy(t *testing.T) *classy {
	t.Helper()
	store := &classy{bucket: bucket{files: map[string][]byte{}, age: map[string]time.Duration{}}, class: map[string]string{}}
	srv := httptest.NewServer(store)
	t.Cleanup(srv.Close)
	props, _ := json.Marshal(map[string]string{"warehouse": "s3://b/lake", "s3.endpoint": srv.URL, "s3.access-key-id": "k",
		"s3.secret-access-key": "s", "s3.region": "us-east-1", "s3.force-virtual-addressing": "false"})
	t.Setenv("LAKE_TEST_S3", string(props))
	return store
}

func TestOldFilesMoveToACheaperClass(t *testing.T) {
	ctx, rnd := context.Background(), rand.New(rand.NewPCG(3, 3))
	store := onClassy(t)
	w := laketest.New(t, 2)
	for range 6 {
		if err := w.Batch(rnd, 60_000, 10_000_000); err != nil {
			t.Fatal(err)
		}
	}
	tbl := w.Table(t)
	files, _, err := tbl.Files(ctx)
	if err != nil {
		t.Fatal(err)
	}
	key := func(path string) string { return strings.TrimPrefix(path, "s3://b/") }
	for i, path := range files.Order {
		if files.Data[path].DataFile().FileSizeBytes() < 128<<10 {
			t.Fatalf("the test needs larger files, this one has %d bytes", files.Data[path].DataFile().FileSizeBytes())
		}
		store.age[key(path)] = []time.Duration{100, 100, 100, 40, 2, 100}[i%6] * day
	}
	store.class[key(files.Order[5])] = "GLACIER"

	rule := coldRule{Days: 90, Class: "STANDARD_IA"}
	mover, old, res, err := oldFiles(ctx, tbl, nil, testSettings(), rule)
	if err != nil {
		t.Fatal(err)
	}
	if len(old) != 3 || res.Files != 3 || res.Bytes < 3*128<<10 || res.Other != 1 || res.KeepsCopies == nil || *res.KeepsCopies || res.OldVersions {
		t.Fatalf("%+v", res)
	}
	seen, err := wasteOf(ctx, tbl, nil, testSettings())
	if err != nil {
		t.Fatal(err)
	}
	if s := seen.Storage; s == nil || s.Provider != "s3" || s.Offline != 1 || s.Old[90].Files != 3 || s.Old[30].Files != 4 || s.Old[180].Files != 0 ||
		s.Current["GLACIER"].Files != 1 || s.Current["STANDARD"].Bytes == 0 {
		raw, _ := json.Marshal(seen)
		t.Fatalf("%s", raw)
	}

	no := errors.New("no")
	if err := moveAll(ctx, mover, old, res, func(context.Context) error { return no }); !errors.Is(err, no) || len(store.class) != 1 {
		t.Fatalf("moved without being allowed: %v, %v", err, store.class)
	}
	model, _ := laketest.Contents(t, tbl)
	if err := moveAll(ctx, mover, old, res, func(context.Context) error { return nil }); err != nil || res.Files != 3 || res.More {
		t.Fatalf("%+v, %v", res, err)
	}
	if again, _ := laketest.Contents(t, w.Table(t)); fmt.Sprint(again) != fmt.Sprint(model) {
		t.Error("the rows changed")
	}
	if _, old, res, err = oldFiles(ctx, w.Table(t), nil, testSettings(), rule); err != nil || len(old) != 0 {
		t.Errorf("moved files move again: %+v, %v", res, err)
	}

	// Merging leaves them alone and says so.
	cfg := testSettings()
	if cfg.frozen, err = frozenFiles(ctx, tbl); err != nil || len(cfg.frozen) != 4 {
		t.Fatalf("%v, %v", cfg.frozen, err)
	}
	done := &compactResult{}
	if err := countFrozen(ctx, tbl, cfg, done); err != nil || done.FrozenFiles != 4 {
		t.Errorf("%+v, %v", done, err)
	}
	groups, _, err := groupsToMerge(tbl, files, cfg)
	if err != nil {
		t.Fatal(err)
	}
	for _, g := range groups {
		for _, task := range g.Tasks {
			if cfg.frozen[lake.Place(task.File.FilePath())] {
				t.Errorf("%s would be rewritten", task.File.FilePath())
			}
		}
	}
	for _, class := range []string{"STANDARD", "DEEP_ARCHIVE"} {
		if _, _, _, err := oldFiles(ctx, tbl, nil, cfg, coldRule{Days: 90, Class: class}); err == nil {
			t.Errorf("%s was accepted", class)
		}
	}
}

func TestPeriodEnd(t *testing.T) {
	for text, want := range map[string]string{"2026": "2027-01-01T00", "2026-12": "2027-01-01T00", "2026-02-28": "2026-03-01T00",
		"2026-12-31-23": "2027-01-01T00", "x": "0001-01-01T00"} {
		if got := periodEnd(text).Format("2006-01-02T15"); got != want {
			t.Errorf("%s ends %s, want %s", text, got, want)
		}
	}
}

func TestAgeComesFromThePartition(t *testing.T) {
	ctx := context.Background()
	w := laketest.New(t, 2, dated(iceberg.PrimitiveTypes.Date))
	_, err := w.Table(t).Commit(ctx, func(_ context.Context, _ *lake.Table, tx *table.Transaction) error {
		return tx.UpdateSpec(true).AddField("made_at", iceberg.MonthTransform{}, "made_month").Commit()
	})
	if err != nil {
		t.Fatal(err)
	}
	schema := arrow.NewSchema([]arrow.Field{{Name: "id", Type: arrow.PrimitiveTypes.Int64}, {Name: "made_at", Type: arrow.FixedWidthTypes.Date32, Nullable: true}}, nil)
	rows, _, err := array.RecordFromJSON(memory.DefaultAllocator, schema, strings.NewReader(`[{"id":1,"made_at":"2020-01-09"},{"id":2,"made_at":"2020-02-29"}]`))
	if err != nil {
		t.Fatal(err)
	}
	reader, err := array.NewRecordReader(schema, []arrow.RecordBatch{rows})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = w.Table(t).Append(ctx, reader, nil); err != nil {
		t.Fatal(err)
	}
	tbl := w.Table(t)
	files, _, err := tbl.Files(ctx)
	if err != nil {
		t.Fatal(err)
	}
	a, ends := newAges(tbl, files), map[string]bool{}
	for path := range files.Data {
		at, ok := a.of(stored{path: path, at: time.Now()})
		if !ok {
			t.Errorf("%s is a data file", path)
		}
		ends[at.Format("2006-01-02")] = true
	}
	if a.column != "made_at" || len(ends) != 2 || !ends["2020-02-01"] || !ends["2020-03-01"] {
		t.Errorf("%s %v", a.column, ends)
	}
	if _, ok := a.of(stored{path: "s3://b/else.parquet"}); ok {
		t.Error("a foreign file counts as data")
	}
}
