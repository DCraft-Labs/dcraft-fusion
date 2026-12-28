package lake

import (
	"context"
	"fmt"

	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/arrow-go/v18/arrow/memory"
	"github.com/apache/arrow-go/v18/parquet/file"
	"github.com/apache/arrow-go/v18/parquet/pqarrow"
	"github.com/apache/iceberg-go"
	iceio "github.com/apache/iceberg-go/io"
	"github.com/apache/iceberg-go/table/dv"
)

// ReadDeletes returns the rows that existing position deletes and deletion vectors remove from the wanted data files.
func ReadDeletes(ctx context.Context, store iceio.IO, files []iceberg.DataFile, wanted map[string]bool) (map[string]*dv.RoaringPositionBitmap, error) {
	out := map[string]*dv.RoaringPositionBitmap{}
	of := func(path string) *dv.RoaringPositionBitmap {
		if out[path] == nil {
			out[path] = dv.NewRoaringPositionBitmap()
		}
		return out[path]
	}
	for _, f := range files {
		if IsVector(f) {
			rows, err := dv.ReadDV(ctx, store, f)
			if err != nil {
				return nil, fmt.Errorf("read deletion vector %s: %w", f.FilePath(), err)
			}
			of(*f.ReferencedDataFile()).Or(rows)
			continue
		}
		if f.FileFormat() != iceberg.ParquetFile {
			return nil, fmt.Errorf("position deletes in %s format are not supported: %s", f.FileFormat(), f.FilePath())
		}
		err := eachPosition(ctx, store, f.FilePath(), func(path string, pos int64) {
			if wanted[path] {
				of(path).Set(uint64(pos))
			}
		})
		if err != nil {
			return nil, fmt.Errorf("read position deletes %s: %w", f.FilePath(), err)
		}
	}
	return out, nil
}

func eachPosition(ctx context.Context, store iceio.IO, name string, fn func(path string, pos int64)) error {
	in, err := store.Open(ctx, name)
	if err != nil {
		return err
	}
	defer in.Close()
	pf, err := file.NewParquetReader(in)
	if err != nil {
		return err
	}
	defer pf.Close()
	r, err := pqarrow.NewFileReader(pf, pqarrow.ArrowReadProperties{BatchSize: 64 << 10}, memory.DefaultAllocator)
	if err != nil {
		return err
	}
	records, err := r.GetRecordReader(ctx, nil, nil)
	if err != nil {
		return err
	}
	defer records.Release()
	for records.Next() {
		cols, err := Columns(records.RecordBatch(), []string{"file_path", "pos"})
		if err != nil {
			return err
		}
		pos, ok := cols[1].(*array.Int64)
		if !ok {
			return fmt.Errorf("column pos is %s, not int64", cols[1].DataType())
		}
		for i := range pos.Len() {
			fn(cols[0].ValueStr(i), pos.Value(i))
		}
	}
	return records.Err()
}
