package upkeep

import (
	"context"
	"errors"
	"fmt"
	"time"

	"dcraft/platform/internal/contract"
	"dcraft/platform/internal/lake"
	"github.com/apache/iceberg-go"
	iceio "github.com/apache/iceberg-go/io"
	"github.com/apache/iceberg-go/table/maintenance"
)

// orphanAge protects files that are uploaded but not committed yet. The sink uploads first and
// commits after, and it holds files for as long as a commit fails, for example while the catalog
// is down. Compaction does the same for minutes. It is not configurable on purpose.
const orphanAge = 3 * 24 * time.Hour

// removeOrphans deletes files under the table's data folder that no snapshot uses, such as uploads
// of a sink that died before its commit.
//
// maintenance.DeleteOrphanFiles refuses to delete when anybody committed since it planned, which on
// a table the sink writes to is always. So only its plan is used, and what was committed since is
// checked here.
func (h *handlers) removeOrphans(ctx context.Context, job *contract.Job) (any, error) {
	cfg, t, err := h.open(ctx, job)
	if err != nil {
		return nil, err
	}
	if err := mayMaintain(t); err != nil {
		return nil, err
	}
	if t.Settings.Catalog == "nessie" {
		return h.sweepNessie(ctx, job, cfg, t)
	}
	store, err := t.Table.FS(ctx)
	if err != nil {
		return nil, err
	}
	files, err := filesOf(ctx, store, t.Metadata().Location())
	if err != nil {
		return nil, err
	}
	if err := ownFolder(ctx, store, t, files); err != nil {
		return nil, err
	}
	found, err := maintenance.PlanOrphanFiles(ctx, t.Table, maintenance.WithCleanupFilesOlderThan(orphanAge),
		maintenance.WithEqualSchemes(map[string]string{"s3,s3a,s3n": "s3"}))
	if err != nil {
		return nil, fmt.Errorf("look for unused files: %w", err)
	}
	orphans := make(map[string]int64, len(found.OrphanFiles()))
	for _, f := range found.OrphanFiles() {
		orphans[f.Path] = f.SizeBytes
	}
	res := &removedResult{}
	now := t
	if len(orphans) > 0 {
		if now, err = t.Reload(ctx); err != nil {
			return nil, err
		}
		if err := dropUsedSince(ctx, t, now, orphans); err != nil {
			return nil, err
		}
		if err := deleteAll(ctx, now, orphans, res); err != nil {
			return res, err
		}
	}
	return res, h.saveStats(ctx, job, now, cfg)
}

// dropUsedSince takes files out of the list that a snapshot newer than before has started to use.
func dropUsedSince(ctx context.Context, before, now *lake.Table, orphans map[string]int64) error {
	store, err := now.MetaIO(ctx)
	if err != nil {
		return err
	}
	for _, snap := range now.Metadata().Snapshots() {
		if before.SnapshotByID(snap.SnapshotID) != nil {
			continue
		}
		manifests, err := snap.Manifests(ctx, store)
		if err != nil {
			return err
		}
		for _, m := range manifests {
			if m.SnapshotID() != snap.SnapshotID {
				continue
			}
			for e, err := range m.Entries(ctx, store, false) {
				if err != nil {
					return err
				}
				if e.Status() != iceberg.EntryStatusDELETED {
					delete(orphans, e.DataFile().FilePath())
				}
			}
		}
	}
	return nil
}

// deleteAll deletes files of the table's folder. One name outside of it stops everything.
func deleteAll(ctx context.Context, t *lake.Table, files map[string]int64, res *removedResult) error {
	store, err := t.Table.FS(ctx)
	if err != nil {
		return err
	}
	names := make([]string, 0, len(files))
	for f := range files {
		if !lake.Within(t.Metadata().Location(), f) {
			return permanentf("a file to delete is not in the table's folder. Nothing is deleted")
		}
		names = append(names, f)
	}
	var failed error
	done := names
	if bulk, ok := store.(iceio.BulkRemovableIO); ok {
		done, failed = bulk.DeleteFiles(ctx, names)
	} else {
		done = done[:0:0]
		for _, f := range names {
			if err := store.Remove(ctx, f); err != nil {
				failed = errors.Join(failed, err)
				continue
			}
			done = append(done, f)
		}
	}
	for _, f := range done {
		res.Files++
		res.Bytes += files[f]
	}
	return failed
}
