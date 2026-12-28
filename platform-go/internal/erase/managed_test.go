package erase

import (
	"context"
	"math/rand/v2"
	"strings"
	"testing"

	"dcraft/platform/internal/lake/laketest"
	"github.com/apache/iceberg-go/table"
)

// The catalog removes old snapshots by itself: until then the erasure must not look finished.
func TestEraseWhereTheCatalogCleans(t *testing.T) {
	ctx := context.Background()
	w, r := laketest.New(t, 3), rand.New(rand.NewPCG(8, 9))
	for range 3 {
		if err := w.Batch(r, 200, 300); err != nil {
			t.Fatal(err)
		}
	}
	job := newTask(t, w, func() {})
	job.table.Settings.Catalog = "s3tables"
	_, err := job.erase(ctx, job)
	if err == nil || !strings.Contains(err.Error(), "Start this erasure again") {
		t.Fatalf("got %v", err)
	}
	if rows, _ := laketest.Contents(t, w.Table(t)); rows[testPerson] != "" {
		t.Fatal("the row is still in the table")
	}

	// The catalog expires everything but the newest snapshot.
	tbl := w.Table(t)
	var old []int64
	for _, s := range tbl.Metadata().Snapshots() {
		if s.SnapshotID != tbl.CurrentSnapshot().SnapshotID {
			old = append(old, s.SnapshotID)
		}
	}
	if _, _, err := tbl.Catalog().CommitTable(ctx, tbl.Identifier(), nil, []table.Update{table.NewRemoveSnapshotsUpdate(old, false)}); err != nil {
		t.Fatal(err)
	}
	job = newTask(t, w, func() {})
	job.table.Settings.Catalog = "s3tables"
	out, err := job.erase(ctx, job)
	if err != nil {
		t.Fatal(err)
	}
	if res := out.(*outcome); res.FolderListed || res.FilesDeleted > 0 {
		t.Fatalf("%+v", res)
	}
}
