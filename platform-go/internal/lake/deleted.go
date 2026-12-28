package lake

import (
	"cmp"
	"context"
	"os"

	"github.com/apache/iceberg-go"
	"github.com/apache/iceberg-go/table/dv"
	"golang.org/x/sync/errgroup"
)

const filesAtOnce = 4

// Room limits what the search for deleted rows may use. With more keys than fit in memory, it sorts them into parts
// on disk and handles one part after the other. Every file is still read only once.
type Room struct {
	Keys   int64  // held in memory at a time, about 50 bytes each
	Filter int64  // bytes for the filter that keeps other rows off the disk
	Dir    string // for the parts; empty: the system's folder for temporary files
}

// DefaultRoom takes about 500 MB of memory at most, and 24 bytes of disk for every delete and 28 for every row found.
var DefaultRoom = Room{Keys: 5_000_000, Filter: 256 << 20}

// search finds out for which rows there is a newer delete with the same key.
type search interface {
	// remove notes deletes with one sequence number. Calls may overlap.
	remove(keys []keyHash, seq int64) error
	// look checks rows of one data file, after all calls of remove. Calls for different files may overlap.
	look(file int, rows []rowKey) error
	// finish returns the deleted rows per file.
	finish(ctx context.Context) ([]*dv.RoaringPositionBitmap, error)
	close()
}

type rowKey struct {
	keyHash
	pos int64
}

const keyBatch = 16 << 10

// DeletedRows returns the rows that the given equality deletes remove from the given data files. A delete removes rows
// that were written before it: its sequence number must be higher. Files without such rows are not in the result.
//
// Memory stays within room, whatever the number of deletes, plus at most one bit for every row of the table.
func (t *Table) DeletedRows(ctx context.Context, files, deletes []iceberg.ManifestEntry, room Room) (map[string]*dv.RoaringPositionBitmap, error) {
	out := map[string]*dv.RoaringPositionBitmap{}
	if len(files) == 0 || len(deletes) == 0 {
		return out, nil
	}
	written := make([]int64, len(files))
	for i, e := range files {
		written[i] = e.DataSequenceNumber()
	}
	var count int64
	for _, e := range deletes {
		count += e.DataFile().Count()
	}
	var s search = newMemorySearch(written, count)
	if count > room.Keys {
		var err error
		if s, err = newDiskSearch(written, count, Room{Keys: max(room.Keys, 1), Filter: room.Filter, Dir: cmp.Or(room.Dir, os.TempDir())}); err != nil {
			return nil, err
		}
	}
	defer s.close()

	r := newKeyReader(t)
	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(filesAtOnce)
	for _, e := range deletes {
		group, scope, err := r.deletes(e.DataFile())
		if err != nil {
			_ = g.Wait()
			return nil, err
		}
		g.Go(func() error {
			batch := make([]keyHash, 0, min(keyBatch, e.DataFile().Count()))
			var failed error
			flush := func() {
				if failed == nil {
					failed = s.remove(batch, e.DataSequenceNumber())
				}
				batch = batch[:0]
			}
			err := r.eachKey(gctx, e.DataFile(), group.names, scope, func(_ int64, k keyHash) {
				if batch = append(batch, k); len(batch) == keyBatch {
					flush()
				}
			})
			flush()
			return cmp.Or(err, failed)
		})
	}
	if err := g.Wait(); err != nil {
		return nil, err
	}

	g, gctx = errgroup.WithContext(ctx)
	g.SetLimit(filesAtOnce)
	for i, e := range files {
		g.Go(func() error { return r.lookIn(gctx, s, i, e.DataFile()) })
	}
	if err := g.Wait(); err != nil {
		return nil, err
	}
	found, err := s.finish(ctx)
	if err != nil {
		return nil, err
	}
	for i, rows := range found {
		if rows != nil && !rows.IsEmpty() {
			out[files[i].DataFile().FilePath()] = rows
		}
	}
	return out, nil
}

// lookIn reads the keys of one data file, once for every scope that deletes may have for it.
func (r *keyReader) lookIn(ctx context.Context, s search, at int, df iceberg.DataFile) error {
	for _, g := range r.groups {
		for _, name := range []string{"", PartitionKey(df)} {
			scope := g.scopes[name]
			if scope == nil {
				continue
			}
			batch := make([]rowKey, 0, min(keyBatch, df.Count()))
			var failed error
			flush := func() {
				if failed == nil {
					failed = s.look(at, batch)
				}
				batch = batch[:0]
			}
			err := r.eachKey(ctx, df, g.names, scope, func(pos int64, k keyHash) {
				if batch = append(batch, rowKey{k, pos}); len(batch) == keyBatch {
					flush()
				}
			})
			flush()
			if err = cmp.Or(err, failed); err != nil {
				return err
			}
		}
	}
	return nil
}
