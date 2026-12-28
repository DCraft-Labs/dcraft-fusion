package upkeep

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"strings"
	"sync"
	"time"

	"dcraft/platform/internal/lake"
	"github.com/apache/iceberg-go"
	iceio "github.com/apache/iceberg-go/io"
	"github.com/apache/iceberg-go/table"
	"golang.org/x/sync/errgroup"
)

const reachReads = 32 // files read side by side

// stored is a file in the table's folder.
type stored struct {
	path string
	size int64
	at   time.Time
	// provider and class of the storage; "" when it has no classes
	provider, class string
}

func (f stored) isMetadata() bool {
	return strings.HasSuffix(f.path, ".metadata.json") || strings.HasSuffix(f.path, ".metadata.json.gz")
}

// filesOf lists everything in the table's folder.
func filesOf(ctx context.Context, store iceio.IO, folder string) ([]stored, error) {
	lister, ok := store.(iceio.ListableIO)
	if !ok {
		return nil, permanentf("the storage of this table cannot list its files")
	}
	var out []stored
	err := lister.WalkDir(ctx, folder, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		if info.ModTime().IsZero() {
			return fmt.Errorf("the storage does not say how old %s is", path)
		}
		f := stored{path: path, size: info.Size(), at: info.ModTime()}
		f.provider, f.class = lake.ClassOf(info)
		out = append(out, f)
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("list the table's files (the destination needs storage keys that may list its bucket): %w", err)
	}
	return out, nil
}

// reach collects the files that some versions of a table use.
type reach struct {
	store iceio.IO
	mu    sync.Mutex
	used  map[string]struct{}
	gone  int // versions that could not be read because files are missing
}

func newReach(store iceio.IO) *reach { return &reach{store: store, used: map[string]struct{}{}} }

func (r *reach) has(path string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	_, ok := r.used[lake.Place(path)]
	return ok
}

// add marks a file and tells whether it is new.
func (r *reach) add(path string) bool {
	at := lake.Place(path)
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, ok := r.used[at]; ok {
		return false
	}
	r.used[at] = struct{}{}
	return true
}

func (r *reach) forget(path string) {
	r.mu.Lock()
	delete(r.used, lake.Place(path))
	r.mu.Unlock()
}

// versions marks what the versions behind these metadata files use. Old versions may have lost files
// already, by erasure or a clean-up that was cut off: nobody can read them, so they protect nothing more.
// A version that must be whole and is not is an error.
func (r *reach) versions(ctx context.Context, metadata []string, mustBeWhole bool) error {
	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(reachReads)
	for _, path := range metadata {
		g.Go(func() error {
			err := r.version(gctx, path)
			if !mustBeWhole && errors.Is(err, fs.ErrNotExist) {
				r.mu.Lock()
				r.gone++
				r.mu.Unlock()
				return nil
			}
			return err
		})
	}
	return g.Wait()
}

func (r *reach) version(ctx context.Context, path string) error {
	r.add(path)
	t, err := table.NewFromLocation(ctx, nil, path, func(context.Context) (iceio.IO, error) { return r.store, nil }, nil)
	if err != nil {
		return fmt.Errorf("read table version %s: %w", path, err)
	}
	return r.metadata(ctx, t.Metadata(), t.Metadata().Snapshots())
}

// metadata marks what these snapshots of a version use.
func (r *reach) metadata(ctx context.Context, meta table.Metadata, snaps []table.Snapshot) error {
	mine := make(map[int64]bool, len(snaps))
	for _, s := range snaps {
		mine[s.SnapshotID] = true
	}
	for s := range meta.Statistics() {
		if mine[s.SnapshotID] {
			r.add(s.StatisticsPath)
		}
	}
	for s := range meta.PartitionStatistics() {
		if mine[s.SnapshotID] {
			r.add(s.StatisticsPath)
		}
	}
	return r.snapshots(ctx, snaps)
}

func (r *reach) snapshots(ctx context.Context, snaps []table.Snapshot) error {
	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(4)
	for _, s := range snaps {
		if s.ManifestList != "" && !r.add(s.ManifestList) {
			continue
		}
		g.Go(func() error {
			err := r.snapshot(gctx, s)
			if err != nil {
				r.forget(s.ManifestList) // so that a version that needs it reads it again, and fails loudly
			}
			return err
		})
	}
	return g.Wait()
}

func (r *reach) snapshot(ctx context.Context, s table.Snapshot) error {
	manifests, err := s.Manifests(ctx, r.store)
	if err != nil {
		return fmt.Errorf("read snapshot %d: %w", s.SnapshotID, err)
	}
	for _, m := range manifests {
		if !r.add(m.FilePath()) {
			continue
		}
		// Everything but files that this manifest itself took out.
		for e, err := range m.Entries(ctx, r.store, false) {
			if err != nil {
				r.forget(m.FilePath())
				return fmt.Errorf("read manifest %s: %w", m.FilePath(), err)
			}
			if e.Status() != iceberg.EntryStatusDELETED {
				r.add(e.DataFile().FilePath())
			}
		}
	}
	return nil
}
