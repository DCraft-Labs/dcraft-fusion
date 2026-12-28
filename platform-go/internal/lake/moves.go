package lake

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/iceberg-go"
	iceio "github.com/apache/iceberg-go/io"
	"github.com/apache/iceberg-go/table"
	"github.com/apache/iceberg-go/table/dv"
	"github.com/google/uuid"
)

// ErrCannotFollow means the rows of a replaced file cannot be found in the new files, because the
// table or the file has no row ids.
var ErrCannotFollow = errors.New("the rows have no row ids to follow")

// Moves are data files that were written again as other files, on a format 3 table.
//
// The sink deletes a row by a deletion vector, which names a file and a row number. When that
// happens while the file is being written again, the vector points at a file that is about to go,
// and the deleted row is in the new file. Every row on format 3 has a _row_id that a rewrite keeps,
// so the row can be found there: Follow turns new vectors of the old files into vectors of the new ones.
type Moves struct {
	Old []OldFile
	New []iceberg.DataFile

	olds map[string][]idRun // rows of an old file, by position
	news []idRun            // rows of all new files, by id
}

// OldFile is a replaced file with the deletes that were left out while it was read.
type OldFile struct {
	File       iceberg.DataFile
	FirstRowID *int64
	Applied    []iceberg.DataFile // deletion vectors
}

// idRun is n rows that follow each other in one file and have ids that follow each other.
type idRun struct {
	id, pos, n int64
	file       int
}

// Follow takes the deletion vectors that the old files have now. It returns vectors for the new
// files, and the vectors of old files they were made from, which the same commit must remove.
// Rows that are not in the new files were left out on purpose and need no delete.
// It may be called again when a commit failed: the row ids are read only once.
func (m *Moves) Follow(ctx context.Context, t *Table, store iceio.IO, now func(path string) []iceberg.DataFile) (add, replaced []iceberg.DataFile, err error) {
	hits := make([]*dv.RoaringPositionBitmap, len(m.New))
	for _, old := range m.Old {
		path := old.File.FilePath()
		vectors := now(path)
		if sameFiles(vectors, old.Applied) {
			continue
		}
		if t.Metadata().FormatVersion() < 3 || old.FirstRowID == nil || slices.ContainsFunc(vectors, notVector) || slices.ContainsFunc(old.Applied, notVector) {
			return nil, nil, ErrCannotFollow
		}
		gone, err := dv.ReadDVs(ctx, store, vectors)
		if err != nil {
			return nil, nil, fmt.Errorf("read the deletion vector of %s: %w", path, err)
		}
		known, err := dv.ReadDVs(ctx, store, old.Applied)
		if err != nil {
			return nil, nil, fmt.Errorf("read the deletion vector of %s: %w", path, err)
		}
		if err := m.load(ctx, t, old); err != nil {
			return nil, nil, err
		}
		for _, rows := range gone {
			for pos := range rows.Positions() {
				if slices.ContainsFunc(known, func(k *dv.RoaringPositionBitmap) bool { return k.Contains(pos) }) {
					continue
				}
				id, ok := idAt(m.olds[path], int64(pos))
				if !ok {
					return nil, nil, fmt.Errorf("the deletion vector of %s names row %d, which the file does not have", path, pos)
				}
				if file, at, ok := m.find(id); ok {
					if hits[file] == nil {
						hits[file] = dv.NewRoaringPositionBitmap()
					}
					hits[file].Set(uint64(at))
				}
			}
		}
		replaced = append(replaced, vectors...)
	}
	out := dv.NewDVWriter(store.(iceio.WriteFileIO), func(id int32) *iceberg.PartitionSpec { return t.Metadata().PartitionSpecByID(int(id)) })
	any := false
	for i, rows := range hits {
		if rows != nil {
			out.Load(m.New[i].FilePath(), rows, m.New[i].SpecID(), m.New[i].Partition())
			any = true
		}
	}
	if !any {
		return nil, nil, nil
	}
	locations, err := t.LocationProvider()
	if err != nil {
		return nil, nil, err
	}
	if add, err = out.Flush(ctx, locations.NewDataLocation(uuid.NewString()+"-moved-deletes.puffin", "")); err != nil {
		return nil, nil, fmt.Errorf("write deletion vectors: %w", err)
	}
	return add, replaced, nil
}

func (m *Moves) load(ctx context.Context, t *Table, old OldFile) error {
	if m.olds == nil {
		var news []idRun
		for i, df := range m.New {
			runs, err := rowIDs(ctx, t, df, nil, i)
			if err != nil {
				return err
			}
			news = append(news, runs...)
		}
		slices.SortFunc(news, func(a, b idRun) int { return cmp.Compare(a.id, b.id) })
		for i := 1; i < len(news); i++ {
			if news[i-1].id+news[i-1].n > news[i].id {
				return fmt.Errorf("row id %d is in the new files twice", news[i].id)
			}
		}
		m.news, m.olds = news, map[string][]idRun{}
	}
	path := old.File.FilePath()
	if _, ok := m.olds[path]; ok {
		return nil
	}
	runs, err := rowIDs(ctx, t, old.File, old.FirstRowID, 0)
	if err != nil {
		return err
	}
	m.olds[path] = runs
	return nil
}

func idAt(runs []idRun, pos int64) (int64, bool) {
	i, found := slices.BinarySearchFunc(runs, pos, func(r idRun, pos int64) int { return cmp.Compare(r.pos, pos) })
	if !found {
		i--
	}
	if i < 0 || pos >= runs[i].pos+runs[i].n {
		return 0, false
	}
	return runs[i].id + pos - runs[i].pos, true
}

func (m *Moves) find(id int64) (file int, pos int64, ok bool) {
	i, found := slices.BinarySearchFunc(m.news, id, func(r idRun, id int64) int { return cmp.Compare(r.id, id) })
	if !found {
		i--
	}
	if i < 0 || id >= m.news[i].id+m.news[i].n {
		return 0, 0, false
	}
	return m.news[i].file, m.news[i].pos + id - m.news[i].id, true
}

// rowIDs returns the _row_id of every row in a file: the stored one, else first plus the row's position.
func rowIDs(ctx context.Context, t *Table, df iceberg.DataFile, first *int64, file int) ([]idRun, error) {
	scan := t.Scan(table.WithSelectedFields(iceberg.RowIDColumnName), table.WithMaxConcurrency(1))
	defer scan.Close()
	// No deletes are attached to the task, so no row is left out.
	_, records, err := scan.ReadTasks(ctx, []table.FileScanTask{{File: df, Length: df.FileSizeBytes(), FirstRowID: first}})
	if err != nil {
		return nil, fmt.Errorf("read row ids of %s: %w", df.FilePath(), err)
	}
	var runs []idRun
	var pos int64
	for rec, err := range records {
		if err != nil {
			return nil, fmt.Errorf("read row ids of %s: %w", df.FilePath(), err)
		}
		at := rec.Schema().FieldIndices(iceberg.RowIDColumnName)
		var ids *array.Int64
		if len(at) == 1 {
			ids, _ = rec.Column(at[0]).(*array.Int64)
		}
		if ids == nil || ids.NullN() > 0 {
			rec.Release()
			return nil, ErrCannotFollow
		}
		for _, id := range ids.Int64Values() {
			if last := len(runs) - 1; last >= 0 && runs[last].id+runs[last].n == id {
				runs[last].n++
			} else {
				runs = append(runs, idRun{id: id, pos: pos, n: 1, file: file})
			}
			pos++
		}
		rec.Release()
	}
	if pos != df.Count() {
		return nil, fmt.Errorf("read %d row ids of %s, its manifest says %d rows", pos, df.FilePath(), df.Count())
	}
	return runs, nil
}

func notVector(df iceberg.DataFile) bool { return !table.IsDeletionVector(df) }

// sameFiles compares vectors by blob: one Puffin file holds many.
func sameFiles(a, b []iceberg.DataFile) bool {
	if len(a) != len(b) {
		return false
	}
	return !slices.ContainsFunc(a, func(x iceberg.DataFile) bool {
		return !slices.ContainsFunc(b, func(y iceberg.DataFile) bool { return SameDelete(x, y) })
	})
}

// SameDelete reports whether two entries are the same delete file, or the same vector in a Puffin file.
func SameDelete(a, b iceberg.DataFile) bool {
	x, y := a.ContentOffset(), b.ContentOffset()
	return a.FilePath() == b.FilePath() && (x == nil) == (y == nil) && (x == nil || *x == *y)
}
