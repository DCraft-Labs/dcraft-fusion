package upkeep

import (
	"context"
	"maps"
	"slices"
	"sync"
	"time"

	"dcraft/platform/internal/contract"
	"dcraft/platform/internal/lake"
	"github.com/apache/iceberg-go"
	iceio "github.com/apache/iceberg-go/io"
	"github.com/apache/iceberg-go/table"
	"golang.org/x/sync/errgroup"
)

type removedResult struct {
	Snapshots int      `json:"snapshots_removed"`
	Files     int      `json:"files_removed"`
	Bytes     int64    `json:"bytes_freed"`
	Notes     []string `json:"notes,omitempty"`
}

// expire drops snapshots that are older than keep_days and not among the newest keep_snapshots,
// then the files that only they used. Snapshots behind a branch or tag stay.
func (h *handlers) expire(ctx context.Context, job *contract.Job) (any, error) {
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
	keep := time.Duration(cfg.KeepDays) * 24 * time.Hour
	res := &removedResult{}
	var mu sync.Mutex
	var removed []string
	t.OnRemove = func(path string) {
		mu.Lock()
		removed = append(removed, path)
		mu.Unlock()
	}
	var sizes map[string]int64
	var had, left int
	done, err := t.Commit(ctx, func(ctx context.Context, now *lake.Table, tx *table.Transaction) error {
		had = len(now.Metadata().Snapshots())
		// The snapshot that carries the source position may be among the expired ones.
		if at := now.Position(); at != nil && !contains(now.Properties(), at) {
			if err := tx.SetProperties(at); err != nil {
				return err
			}
		}
		if err := tx.ExpireSnapshotsWithContext(ctx, table.WithOlderThan(cfg.cutAt(now.Metadata().Snapshots(), keep)), table.WithRetainLast(cfg.KeepSnapshots)); err != nil {
			return err
		}
		staged, err := tx.StagedTable()
		if err != nil {
			return err
		}
		if left = len(staged.Metadata().Snapshots()); left == had {
			return lake.ErrNothingToCommit
		}
		store, err := now.MetaIO(ctx)
		if err != nil {
			return err
		}
		sizes, err = replacedFiles(ctx, store, now.Metadata().Snapshots(), staged.Metadata().Snapshots())
		return err
	})
	if err != nil {
		return nil, err
	}
	res.Snapshots = had - left
	res.Files = len(removed)
	for _, path := range removed {
		res.Bytes += sizes[path]
	}
	return res, h.saveStats(ctx, job, done, cfg)
}

// cutAt shortens the time that versions are kept when there are more of them than max_snapshots: all are in the
// table's metadata file, which every commit reads and writes, so a busy table would get slower every hour.
func (s settings) cutAt(all []table.Snapshot, keep time.Duration) time.Duration {
	most := max(s.MaxSnapshots, s.KeepSnapshots)
	if s.MaxSnapshots == 0 || len(all) <= most {
		return keep
	}
	at := make([]int64, len(all))
	for i, snap := range all {
		at[i] = snap.TimestampMs
	}
	slices.Sort(at)
	return min(keep, time.Since(time.UnixMilli(at[len(at)-most])))
}

func contains(have, want iceberg.Properties) bool {
	for k, v := range want {
		if have[k] != v {
			return false
		}
	}
	return true
}

// replacedFiles returns the sizes of the files that expiry can delete: those that some snapshot
// removed, up to the oldest one that stays. The clean-up reads the same manifests, now from memory.
func replacedFiles(ctx context.Context, store iceio.IO, all, kept []table.Snapshot) (map[string]int64, error) {
	stays := make(map[int64]bool, len(kept))
	oldest := int64(-1)
	for _, s := range kept {
		stays[s.SnapshotID] = true
		if oldest < 0 || s.SequenceNumber < oldest {
			oldest = s.SequenceNumber
		}
	}
	out := map[string]int64{}
	var mu sync.Mutex
	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(16)
	for _, s := range all {
		if stays[s.SnapshotID] && s.SequenceNumber != oldest {
			continue
		}
		g.Go(func() error {
			manifests, err := s.Manifests(gctx, store)
			if err != nil {
				return err
			}
			mine := map[string]int64{}
			for _, m := range manifests {
				if m.SnapshotID() != s.SnapshotID || m.DeletedDataFiles() == 0 {
					continue
				}
				for e, err := range m.Entries(gctx, store, false) {
					if err != nil {
						return err
					}
					if e.Status() == iceberg.EntryStatusDELETED {
						mine[e.DataFile().FilePath()] = e.DataFile().FileSizeBytes()
					}
				}
			}
			mu.Lock()
			defer mu.Unlock()
			maps.Copy(out, mine)
			return nil
		})
	}
	return out, g.Wait()
}
