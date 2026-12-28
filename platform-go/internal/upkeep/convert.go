package upkeep

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"

	"dcraft/platform/internal/contract"
	"dcraft/platform/internal/lake"
	"github.com/apache/iceberg-go"
	iceio "github.com/apache/iceberg-go/io"
	"github.com/apache/iceberg-go/table"
	"github.com/apache/iceberg-go/table/dv"
	"github.com/google/uuid"
)

// errDeletesMoved means another engine changed the deletes of a file we were working on. The next run starts over.
var errDeletesMoved = errors.New("another writer changed the deletes of the same files")

// keysOnDisk times the keys that fit in memory are handled in one pass over the data files. By default that is 150
// million deletes, for which the parts on disk take up to 8 GB.
const keysOnDisk = 30

// convertDeletes replaces the sink's equality deletes ("remove the row with key 7, wherever it is")
// by deletes that name a file and a row: position delete files on v2 tables, deletion vectors on
// v3. DuckDB and PyIceberg read those and not the former, and every other engine reads them faster.
//
// Why this is safe while the sink keeps writing. A delete applies only to rows with a lower
// sequence number than its own. The deletes handled here are live in snapshot S, so every row they
// can ever remove is already in S: rows committed later have a higher number. We resolve them
// against the files of S and swap them for the result in one commit. Deletes that arrive in the
// meantime are not in our list, stay as they are, and are handled by the next run.
//
// iceberg-go has ConvertEqualityDeletesToDeletionVectors, but it is v3 only, holds all keys in
// memory, and starts over whenever anybody else commits, which the sink does all the time.
func convertDeletes(ctx context.Context, job *contract.Job, t *lake.Table, maxKeys int64, res *compactResult) (*lake.Table, error) {
	// Later passes must not chase deletes the sink adds meanwhile, or this would never end.
	var until int64
	room := lake.DefaultRoom
	room.Keys = maxKeys
	for {
		s, store, err := t.Files(ctx)
		if err != nil {
			return nil, err
		}
		if until == 0 {
			until = s.Seq
		}
		batch, more := oldestDeletes(s.Equality, until, maxKeys*keysOnDisk)
		if len(batch) == 0 {
			return t, nil
		}
		files, err := resolve(ctx, t, s, store.(iceio.WriteFileIO), batch, room)
		if err != nil {
			return nil, err
		}
		if t, err = swapDeletes(ctx, job, t, s, batch, files, res); err != nil {
			return nil, err
		}
		if !more {
			return t, nil
		}
	}
}

// oldestDeletes picks delete files, oldest first, until their keys would take too much space.
func oldestDeletes(all []iceberg.ManifestEntry, until, maxKeys int64) (batch []iceberg.ManifestEntry, more bool) {
	slices.SortFunc(all, func(a, b iceberg.ManifestEntry) int {
		return cmp.Compare(a.DataSequenceNumber(), b.DataSequenceNumber())
	})
	var keys int64
	for _, e := range all {
		if e.DataSequenceNumber() > until {
			return batch, false
		}
		if keys += e.DataFile().Count(); keys > maxKeys && len(batch) > 0 {
			return batch, true
		}
		batch = append(batch, e)
	}
	return batch, false
}

// resolved is a data file that lost rows: its new delete file, and the ones that file replaces.
type resolved struct {
	target iceberg.DataFile
	rows   *dv.RoaringPositionBitmap
	add    iceberg.DataFile
	old    []iceberg.DataFile
}

// resolve finds the rows the batch removes and writes one delete file per data file. The new file
// also takes over the deletes the data file already had, so there is never more than one to read.
func resolve(ctx context.Context, t *lake.Table, s *lake.Files, store iceio.WriteFileIO, batch []iceberg.ManifestEntry, room lake.Room) ([]resolved, error) {
	touched, err := s.Touched(t, batch)
	if err != nil || len(touched) == 0 {
		return nil, err
	}
	hits, err := t.DeletedRows(ctx, touched, batch, room)
	if err != nil {
		return nil, err
	}

	v3 := t.Metadata().FormatVersion() >= 3
	wanted := map[string]bool{}
	var known []iceberg.DataFile
	for path := range hits {
		wanted[path] = true
		known = append(known, s.PerFile[path]...)
	}
	if len(wanted) == 0 {
		return nil, nil
	}
	if v3 {
		// Readers look at nothing but the deletion vector once a data file has one.
		for _, e := range s.Loose {
			known = append(known, e.DataFile())
		}
	}
	before, err := lake.ReadDeletes(ctx, store, known, wanted)
	if err != nil {
		return nil, err
	}

	var out []resolved
	for _, e := range touched {
		df := e.DataFile()
		rows := hits[df.FilePath()]
		if rows == nil {
			continue
		}
		if old := before[df.FilePath()]; old != nil {
			rows.Or(old)
			if rows.Cardinality() == old.Cardinality() {
				continue // these rows were gone already
			}
		}
		r := resolved{target: df, rows: rows, old: s.PerFile[df.FilePath()]}
		if !v3 {
			if r.add, err = writePositions(ctx, t, store, df, rows); err != nil {
				return nil, err
			}
		}
		out = append(out, r)
	}
	if v3 {
		return out, writeVectors(ctx, t, store, out)
	}
	return out, nil
}

// writeVectors writes one Puffin file with a deletion vector for each of the files, and fills in add.
func writeVectors(ctx context.Context, t *lake.Table, store iceio.WriteFileIO, files []resolved) error {
	if len(files) == 0 {
		return nil
	}
	out := dv.NewDVWriter(store, func(id int32) *iceberg.PartitionSpec { return t.Metadata().PartitionSpecByID(int(id)) })
	for _, f := range files {
		out.Load(f.target.FilePath(), f.rows, f.target.SpecID(), f.target.Partition())
	}
	locations, err := t.LocationProvider()
	if err != nil {
		return err
	}
	written, err := out.Flush(ctx, locations.NewDataLocation(uuid.NewString()+"-upkeep-deletes.puffin", ""))
	if err != nil {
		return fmt.Errorf("write deletion vectors: %w", err)
	}
	for i := range written { // same order as the Load calls
		files[i].add = written[i]
	}
	return nil
}

// catchUp drops files that are gone, and joins our rows with vectors that the sink has written since we
// read them. On a busy table that happens during every run.
func catchUp(ctx context.Context, t *lake.Table, s *lake.Files, store iceio.IO, files []resolved) ([]resolved, error) {
	var out, late []resolved
	for _, f := range files {
		path := f.target.FilePath()
		if _, live := s.Data[path]; !live {
			continue // the source was truncated: the rows are gone, and so is the need to delete them
		}
		if s.SameDeletes(path, f.old) {
			out = append(out, f)
			continue
		}
		now := s.PerFile[path]
		if t.Metadata().FormatVersion() < 3 || len(now) != 1 || !lake.IsVector(now[0]) || slices.ContainsFunc(f.old, func(d iceberg.DataFile) bool { return !lake.IsVector(d) }) {
			return nil, errDeletesMoved
		}
		rows, err := dv.ReadDV(ctx, store, now[0])
		if err != nil {
			return nil, fmt.Errorf("read deletion vector %s: %w", now[0].FilePath(), err)
		}
		n := rows.Cardinality()
		if rows.Or(f.rows); rows.Cardinality() > n {
			late = append(late, resolved{target: f.target, rows: rows, old: now})
		}
	}
	if err := writeVectors(ctx, t, store.(iceio.WriteFileIO), late); err != nil {
		return nil, err
	}
	return append(out, late...), nil
}

// swapDeletes commits the new delete files and the removal of what they replace, together.
func swapDeletes(ctx context.Context, job *contract.Job, t *lake.Table, read *lake.Files, batch []iceberg.ManifestEntry, files []resolved, res *compactResult) (*lake.Table, error) {
	var added, removed int
	done, err := t.Commit(ctx, func(ctx context.Context, now *lake.Table, tx *table.Transaction) error {
		s, store, err := now.Files(ctx)
		if err != nil {
			return err
		}
		// A file we did not read, but older than the deletes: another engine merged files without
		// applying them. Removing the deletes would bring those rows back.
		newest := batch[len(batch)-1].DataSequenceNumber()
		for path, e := range s.Data {
			if _, seen := read.Data[path]; !seen && e.DataSequenceNumber() < newest {
				return errDeletesMoved
			}
		}
		added, removed = 0, 0
		stamp := now.Stamp(job)
		delta, swap := tx.NewRowDelta(stamp), tx.NewRewrite(stamp)
		current, err := catchUp(ctx, now, s, store, files)
		if err != nil {
			return err
		}
		for _, f := range current {
			delta.AddDeletes(f.add)
			added++
			for _, old := range f.old {
				if lake.IsVector(old) {
					delta.RemoveDeletes(old)
				} else {
					swap.DeleteFile(old)
					removed++
				}
			}
		}
		live := make(map[string]iceberg.DataFile, len(s.Equality))
		for _, e := range s.Equality {
			live[e.DataFile().FilePath()] = e.DataFile()
		}
		for _, e := range batch {
			if df := live[e.DataFile().FilePath()]; df != nil {
				swap.DeleteFile(df)
				removed++
			}
		}
		if added > 0 {
			if err := delta.Commit(ctx); err != nil {
				return err
			}
		}
		if removed > 0 {
			return swap.Commit(ctx)
		}
		if added == 0 {
			return lake.ErrNothingToCommit
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	res.ConvertedDeletes += len(batch)
	res.WrittenDeletes += added
	return done, nil
}
