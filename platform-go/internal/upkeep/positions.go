package upkeep

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"

	"dcraft/platform/internal/contract"
	"dcraft/platform/internal/lake"
	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/arrow-go/v18/arrow/memory"
	"github.com/apache/arrow-go/v18/parquet"
	"github.com/apache/arrow-go/v18/parquet/compress"
	"github.com/apache/arrow-go/v18/parquet/pqarrow"
	"github.com/apache/iceberg-go"
	iceio "github.com/apache/iceberg-go/io"
	"github.com/apache/iceberg-go/table"
	"github.com/apache/iceberg-go/table/dv"
	"github.com/google/uuid"
)

func fieldID(id int) arrow.Metadata {
	return arrow.MetadataFrom(map[string]string{table.ArrowParquetFieldIDKey: strconv.Itoa(id)})
}

// positionSchema is fixed by the Iceberg specification.
var positionSchema = arrow.NewSchema([]arrow.Field{
	{Name: "file_path", Type: arrow.BinaryTypes.String, Metadata: fieldID(iceberg.DeleteFilePathFieldID)},
	{Name: "pos", Type: arrow.PrimitiveTypes.Int64, Metadata: fieldID(iceberg.DeleteFilePosFieldID)},
}, nil)

// writePositions writes the deletes of one data file as a v2 position delete file.
func writePositions(ctx context.Context, t *lake.Table, store iceio.WriteFileIO, target iceberg.DataFile, rows *dv.RoaringPositionBitmap) (iceberg.DataFile, error) {
	b := array.NewRecordBuilder(memory.DefaultAllocator, positionSchema)
	defer b.Release()
	paths, positions := b.Field(0).(*array.StringBuilder), b.Field(1).(*array.Int64Builder)
	for p := range rows.Positions() { // in ascending order, as the specification asks
		paths.Append(target.FilePath())
		positions.Append(int64(p))
	}
	rec := b.NewRecordBatch()
	defer rec.Release()

	var buf bytes.Buffer
	w, err := pqarrow.NewFileWriter(positionSchema, &buf,
		parquet.NewWriterProperties(parquet.WithCompression(compress.Codecs.Zstd), parquet.WithDictionaryDefault(true)),
		pqarrow.DefaultWriterProps())
	if err != nil {
		return nil, err
	}
	if err := errors.Join(w.Write(rec), w.Close()); err != nil {
		return nil, err
	}
	locations, err := t.LocationProvider()
	if err != nil {
		return nil, err
	}
	path := locations.NewDataLocation(uuid.NewString()+"-upkeep-deletes.parquet", "")
	if err := store.WriteFile(ctx, path, buf.Bytes()); err != nil {
		return nil, fmt.Errorf("write %s: %w", path, err)
	}
	spec := t.Metadata().PartitionSpecByID(int(target.SpecID()))
	if spec == nil {
		return nil, fmt.Errorf("partition spec %d is not in the table", target.SpecID())
	}
	out, err := iceberg.NewDataFileBuilder(*spec, iceberg.EntryContentPosDeletes, path, iceberg.ParquetFile,
		target.Partition(), nil, nil, rows.Cardinality(), int64(buf.Len()))
	if err != nil {
		return nil, err
	}
	bound := map[int][]byte{iceberg.DeleteFilePathFieldID: []byte(target.FilePath())}
	return out.ReferencedDataFile(target.FilePath()).LowerBoundValues(bound).UpperBoundValues(bound).Build(), nil
}

// convertPositions replaces the position delete files of format 2 by deletion vectors on a table that
// was upgraded to format 3. While they are there, the sink cannot write vectors for the same files:
// a file with a vector must have no other position deletes.
func convertPositions(ctx context.Context, job *contract.Job, t *lake.Table, res *compactResult) (*lake.Table, error) {
	if t.Metadata().FormatVersion() < 3 {
		return t, nil
	}
	var removed, written int
	done, err := t.Commit(ctx, func(ctx context.Context, now *lake.Table, tx *table.Transaction) error {
		s, store, err := now.Files(ctx)
		if err != nil {
			return err
		}
		var old []iceberg.DataFile
		listed, wanted := map[string]bool{}, map[string]bool{}
		add := func(f iceberg.DataFile) {
			if !lake.IsVector(f) && !listed[f.FilePath()] {
				listed[f.FilePath()] = true
				old = append(old, f)
			}
		}
		for path := range s.Data {
			// A vector already holds everything that position deletes said about its file.
			wanted[path] = !slices.ContainsFunc(s.PerFile[path], lake.IsVector)
		}
		for _, files := range s.PerFile {
			for _, f := range files {
				add(f)
			}
		}
		for _, e := range s.Loose {
			add(e.DataFile())
		}
		if removed, written = len(old), 0; removed == 0 {
			return lake.ErrNothingToCommit
		}
		rows, err := lake.ReadDeletes(ctx, store, old, wanted)
		if err != nil {
			return err
		}
		var files []resolved
		for path, r := range rows {
			if wanted[path] && !r.IsEmpty() {
				files = append(files, resolved{target: s.Data[path].DataFile(), rows: r})
			}
		}
		if err := writeVectors(ctx, now, store.(iceio.WriteFileIO), files); err != nil {
			return err
		}
		rewrite := tx.NewRewrite(now.Stamp(job))
		for _, f := range old {
			rewrite.DeleteFile(f)
		}
		for _, f := range files {
			rewrite.AddDeleteFile(f.add)
		}
		written = len(files)
		return rewrite.Commit(ctx)
	})
	if err != nil {
		return nil, fmt.Errorf("replace position deletes by deletion vectors: %w", err)
	}
	res.ConvertedDeletes += removed
	res.WrittenDeletes += written
	return done, nil
}
