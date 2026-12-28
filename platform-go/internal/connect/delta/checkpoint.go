package delta

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/arrow-go/v18/arrow/memory"
	"github.com/apache/arrow-go/v18/parquet/pqarrow"
	"gocloud.dev/blob"
)

func nullable(name string, t arrow.DataType) arrow.Field {
	return arrow.Field{Name: name, Type: t, Nullable: true}
}

var (
	text    = arrow.BinaryTypes.String
	long    = arrow.PrimitiveTypes.Int64
	integer = arrow.PrimitiveTypes.Int32
	yesNo   = arrow.FixedWidthTypes.Boolean
	texts   = arrow.ListOfField(nullable("element", text))
	dict    = arrow.MapOf(text, text)
	dv      = arrow.StructOf(nullable("storageType", text), nullable("pathOrInlineDv", text), nullable("offset", integer),
		nullable("sizeInBytes", integer), nullable("cardinality", long))

	checkpointSchema = arrow.NewSchema([]arrow.Field{
		nullable("txn", arrow.StructOf(nullable("appId", text), nullable("version", long), nullable("lastUpdated", long))),
		nullable("add", arrow.StructOf(nullable("path", text), nullable("partitionValues", dict), nullable("size", long), nullable("modificationTime", long),
			nullable("dataChange", yesNo), nullable("tags", dict), nullable("deletionVector", dv), nullable("stats", text))),
		nullable("remove", arrow.StructOf(nullable("path", text), nullable("deletionTimestamp", long), nullable("dataChange", yesNo),
			nullable("extendedFileMetadata", yesNo), nullable("partitionValues", dict), nullable("size", long), nullable("deletionVector", dv))),
		nullable("metaData", arrow.StructOf(nullable("id", text), nullable("name", text), nullable("description", text),
			nullable("format", arrow.StructOf(nullable("provider", text), nullable("options", dict))), nullable("schemaString", text),
			nullable("partitionColumns", texts), nullable("configuration", dict), nullable("createdTime", long))),
		nullable("protocol", arrow.StructOf(nullable("minReaderVersion", integer), nullable("minWriterVersion", integer),
			nullable("readerFeatures", texts), nullable("writerFeatures", texts))),
	}, nil)
)

// all gives the state as actions, for a checkpoint.
func (s *snapshot) all() []action {
	out := []action{{Protocol: s.protocol}, {MetaData: s.meta}}
	for _, t := range s.txns {
		out = append(out, action{Txn: t})
	}
	for _, p := range s.paths() {
		f := *s.files[p]
		f.DataChange = false
		out = append(out, action{Add: &f})
	}
	for _, r := range s.gone {
		x := *r
		x.DataChange = false
		out = append(out, action{Remove: &x})
	}
	return out
}

// lists turns the maps of an action into lists of pairs, the form Arrow reads.
func lists(v any) any {
	m, ok := v.(map[string]any)
	if !ok {
		return v
	}
	for k, x := range m {
		inner, isMap := x.(map[string]any)
		switch {
		case isMap && (k == "partitionValues" || k == "tags" || k == "options" || k == "configuration"):
			list := []map[string]any{}
			for key, value := range inner {
				list = append(list, map[string]any{"key": key, "value": value})
			}
			m[k] = list
		case isMap:
			m[k] = lists(inner)
		}
	}
	return m
}

func (s *snapshot) writeCheckpoint(ctx context.Context, b *blob.Bucket) error {
	build := array.NewRecordBuilder(memory.DefaultAllocator, checkpointSchema)
	defer build.Release()
	var out bytes.Buffer
	w, err := pqarrow.NewFileWriter(checkpointSchema, &out, writerProperties(), pqarrow.DefaultWriterProps())
	if err != nil {
		return err
	}
	flush := func() error {
		rec := build.NewRecordBatch()
		defer rec.Release()
		return w.Write(rec)
	}
	all := s.all()
	for i, a := range all {
		raw, err := json.Marshal(a)
		if err != nil {
			return err
		}
		var plain any
		dec := json.NewDecoder(bytes.NewReader(raw))
		dec.UseNumber()
		if err := dec.Decode(&plain); err != nil {
			return err
		}
		if raw, err = json.Marshal(lists(plain)); err != nil {
			return err
		}
		if err := build.UnmarshalJSON(raw); err != nil {
			return fmt.Errorf("a checkpoint row: %w", err)
		}
		if (i+1)%50_000 == 0 {
			if err := flush(); err != nil {
				return err
			}
		}
	}
	if err := errors.Join(flush(), w.Close()); err != nil {
		return err
	}
	name := fmt.Sprintf("%s%020d.checkpoint.parquet", logDir, s.version)
	if err := save(ctx, b, name, out.Bytes(), nil); err != nil {
		return storage("writing a Delta checkpoint", err)
	}
	last, _ := json.Marshal(map[string]any{"version": s.version, "size": len(all), "sizeInBytes": out.Len(), "numOfAddFiles": len(s.files)})
	if err := save(ctx, b, logDir+"_last_checkpoint", last, &blob.WriterOptions{ContentType: "application/json"}); err != nil {
		return storage("writing _last_checkpoint", err)
	}
	s.checkpoint = s.version
	return nil
}

func readCheckpoint(ctx context.Context, b *blob.Bucket, version int64, parts int) (*snapshot, error) {
	names := []string{fmt.Sprintf("%s%020d.checkpoint.parquet", logDir, version)}
	if parts > 0 {
		names = nil
		for i := 1; i <= parts; i++ {
			names = append(names, fmt.Sprintf("%s%020d.checkpoint.%010d.%010d.parquet", logDir, version, i, parts))
		}
	}
	s := empty()
	var all []action
	for _, name := range names {
		list, err := readActions(ctx, b, name)
		if err != nil {
			return nil, err
		}
		all = append(all, list...)
	}
	if err := s.apply(version, all); err != nil {
		return nil, err
	}
	if s.protocol == nil || s.meta == nil {
		return nil, errors.New("the Delta checkpoint is not complete")
	}
	s.checkpoint = version
	return s, nil
}

func readActions(ctx context.Context, b *blob.Bucket, name string) ([]action, error) {
	raw, err := b.ReadAll(ctx, name)
	if err != nil {
		return nil, err
	}
	r, err := openParquet(bytes.NewReader(raw))
	if err != nil {
		return nil, fmt.Errorf("the Delta checkpoint %s cannot be read", name)
	}
	defer r.ParquetReader().Close()
	var leaves []int
	schema := r.ParquetReader().MetaData().Schema
	for i := range schema.NumColumns() {
		p := schema.Column(i).ColumnPath()
		if slices.Contains([]string{"txn", "add", "remove", "metaData", "protocol"}, p[0]) && len(p) > 1 && !strings.HasSuffix(p[1], "_parsed") {
			leaves = append(leaves, i)
		}
	}
	rows, err := r.GetRecordReader(ctx, leaves, nil)
	if err != nil {
		return nil, fmt.Errorf("the Delta checkpoint %s cannot be read", name)
	}
	defer rows.Release()
	var out []action
	for rows.Next() {
		rec := rows.RecordBatch()
		for n := range int(rec.NumRows()) {
			row := map[string]any{}
			for i, f := range rec.Schema().Fields() {
				if c := rec.Column(i); !c.IsNull(n) {
					row[f.Name] = c.GetOneForMarshal(n)
				}
			}
			line, err := json.Marshal(row)
			var a action
			if err == nil {
				err = json.Unmarshal(line, &a)
			}
			if err != nil {
				return nil, fmt.Errorf("a row of the Delta checkpoint %s cannot be read", name)
			}
			out = append(out, a)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("the Delta checkpoint %s cannot be read", name)
	}
	return out, nil
}
