package main

import (
	"context"
	"encoding/binary"
	"fmt"
	"hash/maphash"
	"slices"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/iceberg-go"
	"github.com/apache/iceberg-go/table"
)

// keyHash stands for one key. 128 bits with random seeds: two different keys never meet in practice, which matters
// because a wrong match would delete somebody else's row.
type keyHash struct{ a, b uint64 }

var keySeedA, keySeedB = maphash.MakeSeed(), maphash.MakeSeed()

// hashKeys adds one hash per row. The same key gives the same hash whether it comes from an event or from a file.
func hashKeys(dst []keyHash, cols []arrow.Array, rows int) []keyHash {
	var buf []byte
	for i := range rows {
		buf = buf[:0]
		for _, c := range cols {
			buf = appendKeyValue(buf, c, i)
		}
		dst = append(dst, keyHash{maphash.Bytes(keySeedA, buf), maphash.Bytes(keySeedB, buf)})
	}
	return dst
}

// appendKeyValue adds one value so that different values never give the same bytes. An int column that became a long
// still matches its older files.
func appendKeyValue(dst []byte, a arrow.Array, i int) []byte {
	if a.IsNull(i) {
		return append(dst, 0)
	}
	dst = append(dst, 1)
	switch a := a.(type) {
	case *array.Int64:
		return binary.LittleEndian.AppendUint64(dst, uint64(a.Value(i)))
	case *array.Int32:
		return binary.LittleEndian.AppendUint64(dst, uint64(int64(a.Value(i))))
	case *array.String:
		return appendKeyText(dst, a.Value(i))
	case *array.LargeString:
		return appendKeyText(dst, a.Value(i))
	case *array.FixedSizeBinary:
		return appendKeyText(dst, a.Value(i))
	case *array.Binary:
		return appendKeyText(dst, a.Value(i))
	case *array.LargeBinary:
		return appendKeyText(dst, a.Value(i))
	}
	return appendKeyText(dst, a.ValueStr(i))
}

func appendKeyText[T string | []byte](dst []byte, v T) []byte {
	return append(binary.LittleEndian.AppendUint32(dst, uint32(len(v))), v...)
}

func namedColumns(rec arrow.RecordBatch, names []string) ([]arrow.Array, error) {
	out := make([]arrow.Array, len(names))
	for i, n := range names {
		at := rec.Schema().FieldIndices(n)
		if len(at) != 1 {
			return nil, fmt.Errorf("column %q was not read", n)
		}
		out[i] = rec.Column(at[0])
	}
	return out, nil
}

// readKeys returns the key of every row of a data file. The place in the list is the row's position in the file.
func readKeys(ctx context.Context, t *table.Table, df iceberg.DataFile, names []string) ([]keyHash, error) {
	scan := t.Scan(table.WithSelectedFields(names...), table.WithMaxConcurrency(1))
	defer scan.Close()
	// No deletes are attached to the task, so no row is left out.
	_, records, err := scan.ReadTasks(ctx, []table.FileScanTask{{File: df, Length: df.FileSizeBytes()}})
	if err != nil {
		return nil, fmt.Errorf("read keys of %s: %w", df.FilePath(), err)
	}
	keys := make([]keyHash, 0, df.Count())
	for rec, err := range records {
		if err != nil {
			return nil, fmt.Errorf("read keys of %s: %w", df.FilePath(), err)
		}
		cols, err := namedColumns(rec, names)
		if err == nil {
			keys = hashKeys(keys, cols, int(rec.NumRows()))
		}
		rec.Release()
		if err != nil {
			return nil, fmt.Errorf("read keys of %s: %w", df.FilePath(), err)
		}
	}
	if int64(len(keys)) != df.Count() {
		return nil, fmt.Errorf("read %d rows of %s, its manifest says %d", len(keys), df.FilePath(), df.Count())
	}
	return keys, nil
}

// keySpan is the first key column of a batch, sorted. It tells which files cannot hold any of the keys. Other types
// than whole numbers and text are not compared: every file may then hold them.
type keySpan struct {
	id    int
	ints  []int64
	texts []string
	any   bool
}

func (s *keySpan) add(col arrow.Array) {
	for i := range col.Len() {
		if col.IsNull(i) {
			s.any = true
			return
		}
		switch c := col.(type) {
		case *array.Int64:
			s.ints = append(s.ints, c.Value(i))
		case *array.Int32:
			s.ints = append(s.ints, int64(c.Value(i)))
		case *array.String:
			s.texts = append(s.texts, c.Value(i))
		default:
			s.any = true
			return
		}
	}
}

func (s *keySpan) sort() {
	slices.Sort(s.ints)
	slices.Sort(s.texts)
}

// mayMeet reports whether a file can hold one of the keys, from the lowest and highest value in its manifest entry.
func (s *keySpan) mayMeet(df iceberg.DataFile) bool {
	low, high := df.LowerBoundValues()[s.id], df.UpperBoundValues()[s.id]
	if s.any || len(low) == 0 || len(high) == 0 {
		return true
	}
	if len(s.texts) > 0 {
		i, _ := slices.BinarySearch(s.texts, string(low))
		return i < len(s.texts) && s.texts[i] <= string(high)
	}
	from, ok1 := wholeNumber(low)
	to, ok2 := wholeNumber(high)
	if !ok1 || !ok2 {
		return true
	}
	i, _ := slices.BinarySearch(s.ints, from)
	return i < len(s.ints) && s.ints[i] <= to
}

func wholeNumber(b []byte) (int64, bool) {
	switch len(b) {
	case 4:
		return int64(int32(binary.LittleEndian.Uint32(b))), true
	case 8:
		return int64(binary.LittleEndian.Uint64(b)), true
	}
	return 0, false
}
