package upkeep

import (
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

	"dcraft/platform/internal/contract"
	"dcraft/platform/internal/cp"
	"dcraft/platform/internal/lake"
	"dcraft/platform/internal/lake/laketest"
	"github.com/apache/iceberg-go"
	"github.com/apache/iceberg-go/table"
)

// TestJobsLive runs the jobs of a table's life against a real catalog and storage. LAKE_TEST_JOBS holds the
// destination as the control plane gives it out (settings_from), as JSON.
func TestJobsLive(t *testing.T) {
	raw := os.Getenv("LAKE_TEST_JOBS")
	if raw == "" {
		t.Skip("LAKE_TEST_JOBS is not set")
	}
	small(t, 16<<10)
	ctx, rnd := context.Background(), rand.New(rand.NewPCG(5, 6))
	told := map[string]json.RawMessage{}
	allowed := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			told[r.URL.Path[strings.LastIndex(r.URL.Path, "/lake/"):]], _ = io.ReadAll(r.Body)
		}
		switch {
		case strings.Contains(r.URL.Path, "/lake/destinations/"):
			_, _ = io.WriteString(w, raw)
		case strings.HasSuffix(r.URL.Path, "/retention/allowed"):
			fmt.Fprintf(w, `{"allowed":%v,"reason":"a legal hold"}`, allowed)
		default:
			_, _ = io.WriteString(w, "{}")
		}
	}))
	defer srv.Close()
	client := cp.New(srv.URL, "x")
	h := &handlers{cp: client, lake: lake.New(client), history: lake.NessieHistory{Slack: time.Millisecond}}
	cat, s, err := h.lake.Catalog(ctx, "d")
	if err != nil {
		t.Fatal(err)
	}
	ns := fmt.Sprintf("jobs%d", time.Now().UnixNano())
	w := laketest.On(t, cat, ns, 2, iceberg.NestedField{ID: 3, Name: "made_at", Type: iceberg.PrimitiveTypes.TimestampTz})
	for range 8 {
		if err := w.Batch(rnd, 900, 5000); err != nil {
			t.Fatal(err)
		}
	}
	run := func(kind string, f func(context.Context, *contract.Job) (any, error), payload map[string]any) (string, error) {
		t.Helper()
		ref, dest := ns+".t", "d"
		body, _ := json.Marshal(payload)
		start := time.Now()
		out, err := f(ctx, &contract.Job{ID: "live", Kind: kind, TableRef: &ref, DestinationID: &dest, Payload: body})
		b, _ := json.Marshal(out)
		t.Logf("%s in %s: %s %v", kind, time.Since(start).Round(time.Millisecond), b, err)
		return string(b), err
	}
	must := func(kind string, f func(context.Context, *contract.Job) (any, error), payload map[string]any) string {
		t.Helper()
		out, err := run(kind, f, payload)
		if err != nil {
			t.Fatal(kind, err)
		}
		if got, _ := laketest.Contents(t, w.Table(t)); !maps.Equal(got, w.Model) {
			t.Fatalf("after %s: %d rows, want %d", kind, len(got), len(w.Model))
		}
		return out
	}
	must("measure", h.measure, nil)
	must("compact", h.compact, map[string]any{"sort_by": []string{"id"}, "cold_before_seq": w.Table(t).Metadata().LastSequenceNumber()})
	files, sorted, most := overlapOf(t, w.Table(t))
	if files == 0 || sorted != files || most > 2 {
		t.Fatalf("%d files, %d sorted, %d overlap", files, sorted, most)
	}

	limit := map[string]any{"time_column": "made_at", "before": laketest.Day(2000), "days": 30}
	must("retention_preview", h.retentionPreview, limit)
	left, gone := expired(w.Model, 2000)
	if got := string(told["/lake/retention/preview"]); !strings.Contains(got, fmt.Sprintf(`"rows":%d,`, gone)) {
		t.Fatalf("%d rows are too old, the preview says %s", gone, got)
	}
	if _, err := run("retention", h.retain, limit); err == nil || !strings.Contains(err.Error(), "legal hold") {
		t.Fatal("the hold was not respected", err)
	}
	allowed, w.Model = true, left
	must("retention", h.retain, limit)

	must("waste", h.waste, nil)
	var before, after waste
	_ = json.Unmarshal(told["/lake/waste"], &before)
	time.Sleep(1100 * time.Millisecond) // Nessie's times are in seconds
	must("expire", h.expire, map[string]any{"keep_days": 0, "keep_snapshots": 1})
	must("waste", h.waste, nil)
	_ = json.Unmarshal(told["/lake/waste"], &after)
	if before.Old == 0 || before.Current == 0 || (s.Catalog != "nessie" && after.Old >= before.Old) {
		t.Fatalf("%+v, then %+v", before, after)
	}
	if err := w.Batch(rnd, 100, 5000); err != nil { // the sink goes on
		t.Fatal(err)
	}
	must("measure", h.measure, nil)

	tbl := w.Table(t)
	if s.Encryption.Type != "" {
		checkEncryption(t, tbl)
	}
	t.Logf("table %s %s %d rows", ns, tbl.MetadataLocation(), len(w.Model))
}

// checkEncryption asks the storage about every kind of file.
func checkEncryption(t *testing.T, tbl *lake.Table) {
	t.Helper()
	ctx := context.Background()
	store, err := tbl.Table.FS(ctx)
	if err != nil {
		t.Fatal(err)
	}
	r := newReach(store)
	r.add(tbl.MetadataLocation())
	if err := r.metadata(ctx, tbl.Metadata(), []table.Snapshot{*tbl.CurrentSnapshot()}); err != nil {
		t.Fatal(err)
	}
	files, err := filesOf(ctx, store, tbl.Location())
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]int{}
	for _, f := range files {
		if !r.has(f.path) {
			continue
		}
		got, err := lake.EncryptionOf(ctx, store, f.path)
		if err != nil || got == "" || !tbl.Settings.Encryption.Confirms(got) {
			t.Fatalf("%s has %q, %v", f.path, got, err)
		}
		seen[f.path[strings.LastIndex(f.path, "."):]+" "+got]++
	}
	t.Log(seen)
}
