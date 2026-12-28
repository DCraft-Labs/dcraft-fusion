package upkeep

import (
	"context"
	"errors"
	"fmt"
	"strconv"

	"dcraft/platform/internal/contract"
	"dcraft/platform/internal/lake"
	"github.com/apache/iceberg-go/table"
)

const (
	defaultMaxKeys = 5_000_000 // about 250 MB of memory
	manyManifests  = 50
)

type compactResult struct {
	ConvertedDeletes int      `json:"converted_delete_files"` // equality and position delete files replaced
	WrittenDeletes   int      `json:"written_delete_files"`   // position delete files or deletion vectors written
	DroppedDeletes   int      `json:"dropped_delete_files"`   // deletes no remaining row needs
	MovedDeletes     int      `json:"moved_delete_files"`     // deletion vectors that arrived for merged files and followed the rows
	FilesBefore      int      `json:"merged_files"`
	FilesAfter       int      `json:"into_files"`
	BytesBefore      int64    `json:"merged_bytes"`
	BytesAfter       int64    `json:"into_bytes"`
	SkippedGroups    int      `json:"skipped_groups"` // changed by another writer meanwhile
	FrozenFiles      int      `json:"frozen_files"`   // would be merged, but are in a storage class where that costs extra
	FrozenBytes      int64    `json:"frozen_bytes"`
	MergedManifests  int      `json:"merged_manifests"`
	SortedFiles      int      `json:"sorted_files"`
	More             bool     `json:"more"`        // the limit per job was reached: run again
	SnapshotID       string   `json:"snapshot_id"` // the scheduler skips a table that is still at this snapshot
	Notes            []string `json:"notes,omitempty"`

	skipped []int // of the last commit
}

// compact makes a table fast to read again: equality deletes become file-level deletes, small and
// mostly deleted files are merged, and leftover deletes and manifests are cleaned up. Each part is
// committed on its own, so a job that dies keeps what it finished.
//
// It frees no storage by itself: older snapshots still use the replaced files until they expire.
func (h *handlers) compact(ctx context.Context, job *contract.Job) (any, error) {
	cfg, t, err := h.open(ctx, job)
	if err != nil {
		return nil, err
	}
	if err := mayMaintain(t); err != nil {
		return nil, err
	}
	res := &compactResult{}
	if t.CurrentSnapshot() == nil {
		res.Notes = append(res.Notes, "the table is empty")
		return res, h.saveStats(ctx, job, t, cfg)
	}
	// Every commit below reads all manifests of the newest state again. With few of them it is done before the sink commits.
	if t, err = mergeManifests(ctx, t, res); err != nil {
		return res, fmt.Errorf("merge manifests: %w", err)
	}
	if t, err = convertPositions(ctx, job, t, res); err != nil {
		return res, err
	}
	switch next, err := convertDeletes(ctx, job, t, cfg.MaxKeys, res); {
	case errors.Is(err, lake.ErrKeyGone):
		res.Notes = append(res.Notes, "equality deletes were kept: "+lake.ErrKeyGone.Error())
	case err != nil:
		return res, fmt.Errorf("replace equality deletes: %w", err)
	default:
		t = next
	}
	if _, open := t.ReloadMark(); open {
		res.Notes = append(res.Notes, "a reload is not finished: files from before it are not merged")
	}
	if cfg.LookAtClasses {
		if cfg.frozen, err = frozenFiles(ctx, t); err != nil {
			return res, err
		}
		if err := countFrozen(ctx, t, cfg, res); err != nil {
			return res, err
		}
	}
	if t, err = arrange(ctx, job, t, cfg, res); err != nil {
		return res, fmt.Errorf("merge files: %w", err)
	}
	if t, err = mergeManifests(ctx, t, res); err != nil {
		return res, fmt.Errorf("merge manifests: %w", err)
	}
	res.SnapshotID = strconv.FormatInt(t.CurrentSnapshot().SnapshotID, 10)
	return res, h.saveStats(ctx, job, t, cfg)
}

// arrange merges files, and puts them in the chosen order.
func arrange(ctx context.Context, job *contract.Job, t *lake.Table, cfg settings, res *compactResult) (_ *lake.Table, err error) {
	if len(cfg.SortBy) == 0 {
		return mergeFiles(ctx, job, t, cfg, res)
	}
	if t, cfg.order, err = sortOrder(ctx, t, cfg.SortBy); err != nil {
		res.Notes = append(res.Notes, "files were merged but not sorted: "+err.Error())
		return mergeFiles(ctx, job, t, cfg, res)
	}
	files, _, err := t.Files(ctx)
	if err != nil {
		return nil, err
	}
	cfg.cold = coldPartitions(files.Tasks(), cfg.ColdBefore)
	for range coldPasses {
		before := res.FilesBefore
		if t, err = mergeFiles(ctx, job, t, cfg, res); err != nil || res.FilesBefore == before || res.More {
			return t, err
		}
	}
	return t, nil
}

// mergeManifests joins the small manifests that every sink commit leaves behind.
func mergeManifests(ctx context.Context, t *lake.Table, res *compactResult) (*lake.Table, error) {
	merged := 0
	done, err := t.Commit(ctx, func(ctx context.Context, now *lake.Table, tx *table.Transaction) error {
		merged = 0
		if _, open := now.ReloadMark(); open {
			return lake.ErrNothingToCommit // this snapshot cannot be marked (lake.Stamp), and the sink would then keep old rows
		}
		s, _, err := now.Files(ctx)
		if err != nil {
			return err
		}
		if s.Manifests < manyManifests {
			return lake.ErrNothingToCommit
		}
		out, err := tx.RewriteManifests(ctx)
		if err != nil {
			return err
		}
		if out.IsNoOp() {
			return lake.ErrNothingToCommit
		}
		merged = len(out.RewrittenManifests)
		// iceberg-go takes no summary here, and a catalog such as Nessie shows only the newest one.
		if at := now.Position(); !contains(now.Properties(), at) {
			return tx.SetProperties(at)
		}
		return nil
	})
	res.MergedManifests += merged
	return done, err
}
