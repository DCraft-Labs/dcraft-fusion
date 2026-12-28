package lake

import (
	"bytes"
	"cmp"
	"context"
	"encoding/binary"
	"fmt"
	"slices"

	"github.com/apache/iceberg-go"
	iceio "github.com/apache/iceberg-go/io"
	"github.com/apache/iceberg-go/table"
)

// Files is every live file of one snapshot, from its manifests.
type Files struct {
	Seq       int64 // sequence number of the snapshot
	Data      map[string]iceberg.ManifestEntry
	Order     []string // the paths in Data, as the manifests list them
	Equality  []iceberg.ManifestEntry
	PerFile   map[string][]iceberg.DataFile // deletes that name one data file, by that file's path
	Loose     []iceberg.ManifestEntry       // position deletes that may cover several data files
	Manifests int                           // data manifests
}

// Files lists the files of the current snapshot.
func (t *Table) Files(ctx context.Context) (*Files, iceio.IO, error) {
	store, err := t.MetaIO(ctx)
	if err != nil {
		return nil, nil, err
	}
	f := &Files{Data: map[string]iceberg.ManifestEntry{}, PerFile: map[string][]iceberg.DataFile{}}
	snap := t.CurrentSnapshot()
	if snap == nil {
		return f, store, nil
	}
	f.Seq = snap.SequenceNumber
	manifests, err := snap.Manifests(ctx, store)
	if err != nil {
		return nil, nil, err
	}
	var positions []iceberg.ManifestEntry
	for _, m := range manifests {
		if m.ManifestContent() == iceberg.ManifestContentData {
			f.Manifests++
		}
		for e, err := range m.Entries(ctx, store, true) {
			if err != nil {
				return nil, nil, fmt.Errorf("manifest %s: %w", m.FilePath(), err)
			}
			switch e.DataFile().ContentType() {
			case iceberg.EntryContentData:
				path := e.DataFile().FilePath()
				if _, twice := f.Data[path]; !twice {
					f.Order = append(f.Order, path)
				}
				f.Data[path] = e
			case iceberg.EntryContentEqDeletes:
				f.Equality = append(f.Equality, e)
			default:
				positions = append(positions, e)
			}
		}
	}
	for _, e := range positions {
		if target := f.targetOf(e.DataFile()); target != "" {
			f.PerFile[target] = append(f.PerFile[target], e.DataFile())
		} else {
			f.Loose = append(f.Loose, e)
		}
	}
	return f, store, nil
}

// targetOf returns the one data file a position delete is about, or "". Equal path bounds count
// only when they are a whole path: some writers shorten bounds, and then two paths look the same.
func (f *Files) targetOf(df iceberg.DataFile) string {
	if ref := df.ReferencedDataFile(); ref != nil && *ref != "" {
		return *ref
	}
	low, high := df.LowerBoundValues()[iceberg.DeleteFilePathFieldID], df.UpperBoundValues()[iceberg.DeleteFilePathFieldID]
	if len(low) == 0 || !bytes.Equal(low, high) {
		return ""
	}
	if _, whole := f.Data[string(low)]; !whole {
		return ""
	}
	return string(low)
}

// SameDeletes reports whether exactly these files hold the position deletes of a data file.
func (f *Files) SameDeletes(path string, want []iceberg.DataFile) bool {
	have := f.PerFile[path]
	return len(have) == len(want) && !slices.ContainsFunc(have, func(f iceberg.DataFile) bool {
		return !slices.ContainsFunc(want, func(w iceberg.DataFile) bool { return SameDelete(f, w) })
	})
}

// NewLoose reports whether another writer added a position delete that names no single file after seq.
func (f *Files) NewLoose(seq int64) bool {
	for _, e := range f.Loose {
		if e.DataSequenceNumber() > seq {
			return true
		}
	}
	return false
}

// AllLive reports whether the files are still in the table.
func (f *Files) AllLive(files []iceberg.DataFile) bool {
	return !slices.ContainsFunc(files, func(df iceberg.DataFile) bool {
		_, live := f.Data[df.FilePath()]
		return !live
	})
}

// Settled is the newest sequence number whose files no equality delete can still change.
func (f *Files) Settled() int64 {
	seq := f.Seq
	for _, e := range f.Equality {
		seq = min(seq, e.DataSequenceNumber()-1)
	}
	return seq
}

// Tasks describes every data file, whole, with its position deletes. Equality deletes are left out: a list of them for
// every file takes files times deletes of memory, and iceberg-go holds all their keys while it reads. See Rows.
func (f *Files) Tasks() []table.FileScanTask {
	out := make([]table.FileScanTask, 0, len(f.Order))
	for _, path := range f.Order {
		e := f.Data[path]
		df, seq := e.DataFile(), e.DataSequenceNumber()
		task := table.FileScanTask{File: df, Length: df.FileSizeBytes(), FirstRowID: df.FirstRowID(), DataSequenceNumber: &seq}
		for _, d := range f.PerFile[path] {
			if IsVector(d) {
				task.DeletionVectorFiles = append(task.DeletionVectorFiles, d)
			} else {
				task.DeleteFiles = append(task.DeleteFiles, d)
			}
		}
		for _, d := range f.Loose {
			if d.DataSequenceNumber() >= seq && samePlace(d.DataFile(), df) {
				task.DeleteFiles = append(task.DeleteFiles, d.DataFile())
			}
		}
		if len(task.DeletionVectorFiles) > 0 {
			task.DeleteFiles = nil // the vector holds those too
		}
		out = append(out, task)
	}
	return out
}

// samePlace reports whether a delete file may be about a data file, going by their partitions.
func samePlace(del, df iceberg.DataFile) bool {
	return len(del.Partition()) == 0 || PartitionKey(del) == PartitionKey(df)
}

// PartitionKey identifies a partition within its spec. fmt prints maps in key order.
func PartitionKey(df iceberg.DataFile) string {
	return fmt.Sprintf("%d:%v", df.SpecID(), df.Partition())
}

// scopeOf is where an equality delete applies: "" for the whole table, else one partition.
func scopeOf(t *Table, df iceberg.DataFile) (string, error) {
	spec := t.Metadata().PartitionSpecByID(int(df.SpecID()))
	if spec == nil {
		return "", fmt.Errorf("partition spec %d of %s is not in the table", df.SpecID(), df.FilePath())
	}
	if spec.IsUnpartitioned() {
		return "", nil
	}
	return PartitionKey(df), nil
}

// IsVector reports whether a delete file is a deletion vector.
func IsVector(df iceberg.DataFile) bool { return table.IsDeletionVector(df) }

// Touched returns the data files in which the given equality deletes may remove rows: older ones in the same
// partition whose keys lie in the same range.
func (f *Files) Touched(t *Table, deletes []iceberg.ManifestEntry) ([]iceberg.ManifestEntry, error) {
	byScope := map[string][]iceberg.ManifestEntry{}
	for _, e := range deletes {
		scope, err := scopeOf(t, e.DataFile())
		if err != nil {
			return nil, err
		}
		byScope[scope] = append(byScope[scope], e)
	}
	for _, list := range byScope { // newest first: those apply to the most files
		slices.SortFunc(list, func(a, b iceberg.ManifestEntry) int {
			return cmp.Compare(b.DataSequenceNumber(), a.DataSequenceNumber())
		})
	}
	var out []iceberg.ManifestEntry
	for _, path := range f.Order {
		e := f.Data[path]
		mayHit := func(list []iceberg.ManifestEntry) bool {
			for _, d := range list {
				if d.DataSequenceNumber() <= e.DataSequenceNumber() {
					return false
				}
				if keysMeet(t.Schema(), d.DataFile(), e.DataFile()) {
					return true
				}
			}
			return false
		}
		if mayHit(byScope[""]) || mayHit(byScope[PartitionKey(e.DataFile())]) {
			out = append(out, e)
		}
	}
	return out, nil
}

// keysMeet compares the ranges of the key columns. True when a range is not known.
func keysMeet(sc *iceberg.Schema, del, df iceberg.DataFile) bool {
	for _, id := range del.EqualityFieldIDs() {
		field, ok := sc.FindFieldByID(id)
		if !ok {
			return true
		}
		if nulls, known := del.NullValueCounts()[id]; !known || nulls > 0 {
			continue
		}
		if Before(field.Type, df.UpperBoundValues()[id], del.LowerBoundValues()[id]) || Before(field.Type, del.UpperBoundValues()[id], df.LowerBoundValues()[id]) {
			return false
		}
	}
	return true
}

// Before reports whether bound a lies before bound b, both as a manifest stores them. False when that is not known.
func Before(typ iceberg.Type, a, b []byte) bool {
	switch typ.(type) {
	case iceberg.Int32Type, iceberg.Int64Type, iceberg.DateType, iceberg.TimeType, iceberg.TimestampType, iceberg.TimestampTzType:
		x, ok := WholeBound(a)
		y, too := WholeBound(b)
		return ok && too && x < y
	case iceberg.StringType, iceberg.BinaryType, iceberg.UUIDType, iceberg.FixedType:
		return a != nil && b != nil && bytes.Compare(a, b) < 0
	}
	return false
}

// WholeBound reads the bound of a column that holds whole numbers, dates or times.
func WholeBound(b []byte) (int64, bool) {
	switch len(b) {
	case 4: // a column that was an int before
		return int64(int32(binary.LittleEndian.Uint32(b))), true
	case 8:
		return int64(binary.LittleEndian.Uint64(b)), true
	}
	return 0, false
}
