package lake

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/maphash"
	"slices"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/iceberg-go"
)

// ErrKeyGone means that a delete cannot be applied by anybody any more.
var ErrKeyGone = errors.New("a delete uses a key column the table no longer has")

// keyHash stands for one key in one scope. 128 bits with random seeds: two different keys never meet in practice.
type keyHash struct{ a, b uint64 }

// keyReader reads and hashes the key columns of data files and equality delete files.
type keyReader struct {
	t            *Table
	seedA, seedB maphash.Seed
	groups       []*keyGroup // one per set of key columns, normally just one
}

type keyGroup struct {
	ids    []int
	names  []string
	scopes map[string][]byte // where deletes with this key apply, and what stands for that in a hash
}

func newKeyReader(t *Table) *keyReader {
	return &keyReader{t: t, seedA: maphash.MakeSeed(), seedB: maphash.MakeSeed()}
}

// deletes finds or makes the group of an equality delete file, and its scope.
func (r *keyReader) deletes(df iceberg.DataFile) (*keyGroup, []byte, error) {
	ids := slices.Sorted(slices.Values(df.EqualityFieldIDs()))
	at := slices.IndexFunc(r.groups, func(g *keyGroup) bool { return slices.Equal(g.ids, ids) })
	if at < 0 {
		g := &keyGroup{ids: ids, scopes: map[string][]byte{}}
		for _, id := range ids {
			name := ""
			for _, f := range r.t.Schema().Fields() {
				if f.ID == id {
					name = f.Name
				}
			}
			if name == "" {
				return nil, nil, ErrKeyGone
			}
			g.names = append(g.names, name)
		}
		at, r.groups = len(r.groups), append(r.groups, g)
	}
	g := r.groups[at]
	scope, err := scopeOf(r.t, df)
	if err != nil {
		return nil, nil, err
	}
	if g.scopes[scope] == nil {
		g.scopes[scope] = appendText([]byte{byte(at), byte(at >> 8)}, scope)
	}
	return g, g.scopes[scope], nil
}

// eachKey reads the key columns of one file in row order. The file may be a data file or an
// equality delete file: both are Parquet with the table's column ids. The key is hashed as one of the given scope.
func (r *keyReader) eachKey(ctx context.Context, df iceberg.DataFile, names []string, scope []byte, fn func(pos int64, k keyHash)) error {
	if df.ContentType() != iceberg.EntryContentData {
		var err error
		if df, err = asData(df); err != nil {
			return err
		}
	}
	var buf []byte
	// Without its deletes, so the row number is the position in the file.
	return r.t.Raw(ctx, df, names, func(rec arrow.RecordBatch, pos int64) error {
		cols, err := Columns(rec, names)
		if err != nil {
			return fmt.Errorf("read keys of %s: %w", df.FilePath(), err)
		}
		for i := range int(rec.NumRows()) {
			buf = append(buf[:0], scope...)
			for _, c := range cols {
				buf = appendValue(buf, c, i)
			}
			fn(pos+int64(i), keyHash{maphash.Bytes(r.seedA, buf), maphash.Bytes(r.seedB, buf)})
		}
		return nil
	})
}

// asData describes a delete file as a data file, so the normal reader can read its columns.
func asData(df iceberg.DataFile) (iceberg.DataFile, error) {
	b, err := iceberg.NewDataFileBuilder(*iceberg.UnpartitionedSpec, iceberg.EntryContentData, df.FilePath(), df.FileFormat(),
		nil, nil, nil, df.Count(), df.FileSizeBytes())
	if err != nil {
		return nil, err
	}
	return b.Build(), nil
}

// Columns finds top-level columns by name.
func Columns(rec arrow.RecordBatch, names []string) ([]arrow.Array, error) {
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

// appendValue adds one value so that different values never give the same bytes.
func appendValue(dst []byte, a arrow.Array, i int) []byte {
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
		return appendText(dst, a.Value(i))
	case *array.LargeString:
		return appendText(dst, a.Value(i))
	case *array.FixedSizeBinary:
		return appendText(dst, a.Value(i))
	case *array.Binary:
		return appendText(dst, a.Value(i))
	}
	return appendText(dst, a.ValueStr(i))
}

func appendText[T string | []byte](dst []byte, v T) []byte {
	return append(binary.LittleEndian.AppendUint32(dst, uint32(len(v))), v...)
}
