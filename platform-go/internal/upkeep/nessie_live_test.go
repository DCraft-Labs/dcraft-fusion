package upkeep

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"dcraft/platform/internal/cp"
	"dcraft/platform/internal/lake"
	"dcraft/platform/internal/lake/laketest"
	"github.com/apache/iceberg-go/table"
	"golang.org/x/sync/errgroup"
)

// TestNessieLive runs the clean-up against a real server. LAKE_TEST_NESSIE holds the
// destination as the control plane gives it out. Without storage keys it uses S3_* and CATALOG_URI, as in the product.
func TestNessieLive(t *testing.T) {
	raw := os.Getenv("LAKE_TEST_NESSIE")
	if raw == "" {
		t.Skip("LAKE_TEST_NESSIE is not set")
	}
	ctx := context.Background()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, raw) }))
	defer srv.Close()
	cat, s, err := lake.New(cp.New(srv.URL, "x")).Catalog(ctx, "d")
	if err != nil {
		t.Fatal(err)
	}
	ns := fmt.Sprintf("sweep%d", time.Now().UnixNano())
	w, r := laketest.On(t, cat, ns, 2), rand.New(rand.NewPCG(1, 2))
	api := s.URI[:strings.Index(s.URI, "/iceberg/")] + "/api/v2/trees"
	call := func(method, path string, body, out any) {
		t.Helper()
		b, _ := json.Marshal(body)
		req, _ := http.NewRequest(method, api+path, bytes.NewReader(b))
		req.Header.Set("Content-Type", "application/json")
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		answer, _ := io.ReadAll(res.Body)
		if res.StatusCode/100 != 2 {
			t.Fatalf("%s %s: %s %s", method, path, res.Status, answer)
		}
		if out != nil {
			_ = json.Unmarshal(answer, out)
		}
	}
	head := func() (h struct {
		Reference struct {
			Type, Name, Hash string
		}
	}) {
		call("GET", "/main", nil, &h)
		return h
	}
	mark := func(kind, name, hash string) {
		call("POST", "?name="+name+"&type="+kind, map[string]string{"type": "BRANCH", "name": "main", "hash": hash}, nil)
	}
	type version struct{ hash, metadata string }
	var made []version
	batch := func() {
		t.Helper()
		if err := w.Batch(r, 40, 80); err != nil {
			t.Fatal(err)
		}
		made = append(made, version{head().Reference.Hash, w.Table(t).MetadataLocation()})
	}
	for range 6 {
		batch()
	}
	compactOn := func() {
		tbl := w.Table(t)
		res := &compactResult{}
		if tbl, err = convertDeletes(ctx, testJob, tbl, 1000, res); err == nil {
			_, err = mergeFiles(ctx, testJob, tbl, testSettings(), res)
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	compactOn()
	batch()
	mark("BRANCH", ns+"-audit", made[1].hash)
	mark("TAG", ns+"-v1", made[3].hash)
	time.Sleep(1100 * time.Millisecond)

	open := func(history *lake.NessieHistory) *sweep {
		t.Helper()
		tbl := w.Table(t)
		tbl.Settings = s
		sw, err := newSweep(ctx, tbl, history, settings{KeepDays: 0, KeepSnapshots: 1, TargetFileMB: 1})
		if err != nil {
			t.Fatal(err)
		}
		sw.age = 0
		return sw
	}
	readable := func(v version) bool {
		tbl, err := table.NewFromLocation(ctx, table.Identifier{ns, "t"}, v.metadata, w.Table(t).Table.FS, nil)
		if err != nil {
			return false
		}
		_, recs, err := tbl.Scan().ToArrowRecords(ctx)
		if err != nil {
			return false
		}
		for rec, err := range recs {
			if err != nil {
				return false
			}
			rec.Release()
		}
		return true
	}
	history := lake.NessieHistory{Slack: time.Millisecond}
	sw := open(&history)
	sw.beforeDelete = func() {
		if len(made) == 7 {
			batch()                                 // the sink goes on
			mark("BRANCH", ns+"-fix", made[0].hash) // and somebody makes a branch from an old commit
		}
	}
	res := &removedResult{}
	all := len(sw.files)
	if err := sw.delete(ctx, sw.unused(), res); err != nil {
		t.Fatal(err)
	}
	t.Logf("%d files, %d removed, %d old versions", all, res.Files, res.Snapshots)
	for i, v := range made {
		if want := i != 2 && i != 4 && i != 5; readable(v) != want { // 6 was current when the time began
			t.Errorf("version %d: readable is %v, want %v", i, !want, want)
		}
	}
	if vals, _ := laketest.Contents(t, w.Table(t)); !maps.Equal(vals, w.Model) {
		t.Fatal("rows changed")
	}

	// How long the commits of a busy server take.
	var g errgroup.Group
	g.SetLimit(16)
	start := time.Now()
	for i := range 16 {
		g.Go(func() error {
			name := fmt.Sprintf("%s-busy%d", ns, i)
			at := head().Reference.Hash
			mark("BRANCH", name, at)
			for j := range 500 {
				body := map[string]any{"commitMeta": map[string]string{"message": "x"}, "operations": []any{map[string]any{"type": "PUT",
					"key":     map[string]any{"elements": []string{"busy" + fmt.Sprint(j)}},
					"content": map[string]any{"type": "ICEBERG_TABLE", "metadataLocation": fmt.Sprintf("s3://x/%d/%d.metadata.json", i, j), "snapshotId": 1, "schemaId": 0, "specId": 0, "sortOrderId": 0}}}}
				var done struct{ TargetBranch struct{ Hash string } }
				call("POST", "/"+name+"@"+at+"/history/commit", body, &done)
				at = done.TargetBranch.Hash
			}
			return nil
		})
	}
	_ = g.Wait()
	wrote := time.Since(start)
	n, _ := s.Nessie()
	refs, err := n.Refs(ctx)
	if err != nil {
		t.Fatal(err)
	}
	start = time.Now()
	named, err := new(lake.NessieHistory).Named(ctx, n, refs, time.Now().Add(-time.Hour))
	if err != nil || !named("x/3/7.metadata.json") || named("x/3/no.metadata.json") {
		t.Fatal("the commits are not all read", err)
	}
	t.Logf("wrote 8000 commits in %s, read them in %s", wrote, time.Since(start))
}
