package lake

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"hash/maphash"
	"os"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/iceberg-go"
	"github.com/apache/iceberg-go/table"
	"github.com/apache/iceberg-go/table/dv"
)

// Key stands for the values of some columns in one row.
type Key = keyHash

func (k keyHash) Compare(o keyHash) int {
	return cmp.Or(cmp.Compare(k.a, o.a), cmp.Compare(k.b, o.b))
}

// Bits are evenly spread.
func (k keyHash) Bits() uint64 { return k.a }

// Hasher makes keys. Those of different hashers have nothing to do with each other.
type Hasher struct{ a, b maphash.Seed }

func NewHasher() Hasher { return Hasher{maphash.MakeSeed(), maphash.MakeSeed()} }

// Row hashes the values of one row. buf is used again by the next call.
func (h Hasher) Row(buf *[]byte, cols []arrow.Array, i int) Key {
	b := (*buf)[:0]
	for _, c := range cols {
		b = appendValue(b, c, i)
	}
	*buf = b
	return Key{maphash.Bytes(h.a, b), maphash.Bytes(h.b, b)}
}

// Seen finds the rows whose key is in a set, which may be larger than memory. First come all calls of Add, then those of Look.
type Seen struct{ s search }

func NewSeen(files int, keys int64, room Room) (*Seen, error) {
	written := make([]int64, files)
	if keys <= room.Keys {
		return &Seen{newMemorySearch(written, keys)}, nil
	}
	room.Dir = cmp.Or(room.Dir, os.TempDir())
	d, err := newDiskSearch(written, keys, room)
	if err != nil {
		return nil, err
	}
	return &Seen{d}, nil
}

// Add may be called from several goroutines.
func (s *Seen) Add(keys []Key) error { return s.s.remove(keys, 1) }

// Look checks rows of one file. Calls for different files may overlap.
func (s *Seen) Look(file int, keys []Key, first int64) error {
	rows := make([]rowKey, len(keys))
	for i, k := range keys {
		rows[i] = rowKey{k, first + int64(i)}
	}
	return s.s.look(file, rows)
}

// Finish returns the rows that were found, by file. Nil: none.
func (s *Seen) Finish(ctx context.Context) ([]*dv.RoaringPositionBitmap, error) {
	return s.s.finish(ctx)
}
func (s *Seen) Close() { s.s.close() }

// Raw reads a data file as it is, with its deleted rows. fn gets each batch and the position of its first row in the file.
func (t *Table) Raw(ctx context.Context, df iceberg.DataFile, names []string, fn func(rec arrow.RecordBatch, first int64) error) error {
	opts := []table.ScanOption{table.WithMaxConcurrency(1)}
	if names != nil {
		opts = append(opts, table.WithSelectedFields(names...))
	}
	scan := t.Scan(opts...)
	defer scan.Close()
	_, records, err := scan.ReadTasks(ctx, []table.FileScanTask{{File: df, Length: df.FileSizeBytes()}})
	if err != nil {
		return fmt.Errorf("read %s: %w", df.FilePath(), err)
	}
	var pos int64
	for rec, err := range records {
		if err != nil {
			return fmt.Errorf("read %s: %w", df.FilePath(), err)
		}
		err = fn(rec, pos)
		pos += rec.NumRows()
		rec.Release()
		if err != nil {
			return err
		}
	}
	if pos != df.Count() {
		return fmt.Errorf("read %d rows of %s, its manifest says %d", pos, df.FilePath(), df.Count())
	}
	return nil
}

// Snapshot is what is needed to read an old snapshot that the catalog no longer lists.
type Snapshot struct {
	ID        int64  `json:"snapshot,omitempty"`
	Sequence  int64  `json:"sequence,omitempty"`
	Manifests string `json:"manifests,omitempty"`
}

// At returns the table as it was in a snapshot, for reading, with the columns it has now.
func (t *Table) At(s Snapshot) (*Table, error) {
	raw, err := json.Marshal(t.Metadata())
	if err != nil {
		return nil, err
	}
	var m map[string]json.RawMessage
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, err
	}
	put := func(key string, v any) {
		if err == nil {
			m[key], err = json.Marshal(v)
		}
	}
	at := t.Metadata().LastUpdatedMillis()
	put("snapshots", []map[string]any{{"snapshot-id": s.ID, "sequence-number": s.Sequence, "timestamp-ms": at, "manifest-list": s.Manifests,
		"summary": map[string]string{"operation": "append"}, "schema-id": t.Schema().ID, "first-row-id": 0, "added-rows": 0}})
	put("current-snapshot-id", s.ID)
	put("last-sequence-number", max(s.Sequence, t.Metadata().LastSequenceNumber()))
	put("refs", map[string]any{table.MainBranch: map[string]any{"snapshot-id": s.ID, "type": "branch"}})
	for _, key := range []string{"snapshot-log", "metadata-log", "statistics", "partition-statistics"} {
		delete(m, key)
	}
	if t.Metadata().FormatVersion() < 3 {
		delete(m, "next-row-id")
	}
	if err != nil {
		return nil, err
	}
	if raw, err = json.Marshal(m); err != nil {
		return nil, err
	}
	meta, err := table.ParseMetadataBytes(raw)
	if err != nil {
		return nil, fmt.Errorf("describe snapshot %d: %w", s.ID, err)
	}
	out := *t
	out.Table = table.New(t.Identifier(), meta, t.MetadataLocation(), t.FS, t.cat)
	return &out, nil
}
