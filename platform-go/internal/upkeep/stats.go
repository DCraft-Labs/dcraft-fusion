package upkeep

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"time"

	"dcraft/platform/internal/contract"
	"dcraft/platform/internal/lake"
	"github.com/apache/iceberg-go"
)

// stats is what the control plane keeps per table (lake_table_stats). It decides the health itself.
type stats struct {
	DestinationID    string           `json:"destination_id"`
	BankID           *string          `json:"bank_id"`
	TableRef         string           `json:"table_ref"`
	FormatVersion    int              `json:"format_version"`
	SnapshotID       *int64           `json:"snapshot_id"`
	Rows             int64            `json:"row_count"` // equality deletes that are not resolved yet are not subtracted
	Bytes            int64            `json:"total_bytes"`
	DataFiles        int              `json:"data_files"`
	SmallFiles       int              `json:"small_files"` // only where there are enough of them to merge
	DeleteFiles      int              `json:"delete_files"`
	EqualityDeletes  int              `json:"-"`
	Snapshots        int              `json:"snapshots"`
	Sequence         int64            `json:"sequence_number"` // of the newest commit
	Notes            []string         `json:"notes"`           // what a person should know about the table
	Columns          []columnInfo     `json:"columns"`         // top-level columns of the newest version
	KeyColumns       []string         `json:"key_columns"`
	PartitionColumns []string         `json:"partition_columns"`
	ColumnBytes      map[string]int64 `json:"column_bytes"` // top-level columns, lower case

	Partitions         []partitionSize `json:"partitions"` // largest first
	PartitionsComplete bool            `json:"partitions_complete"`
}

type columnInfo struct {
	Name     string `json:"name"`
	Time     bool   `json:"time"`     // tells how old a row is, so it can be used for retention
	Sortable bool   `json:"sortable"` // files can be sorted by it
}

// measure reads only metadata, never data.
func (h *handlers) measure(ctx context.Context, job *contract.Job) (any, error) {
	cfg, t, err := h.open(ctx, job)
	if err != nil {
		return nil, err
	}
	s, err := statsOf(ctx, job, t, cfg)
	if err != nil {
		return nil, err
	}
	if err := h.postStats(ctx, s); err != nil {
		return nil, err
	}
	return map[string]any{"row_count": s.Rows, "total_bytes": s.Bytes, "data_files": s.DataFiles, "small_files": s.SmallFiles,
		"delete_files": s.DeleteFiles, "equality_delete_files": s.EqualityDeletes, "snapshots": s.Snapshots}, nil
}

// saveStats refreshes the numbers after a job changed the table.
func (h *handlers) saveStats(ctx context.Context, job *contract.Job, t *lake.Table, cfg settings) error {
	s, err := statsOf(ctx, job, t, cfg)
	if err != nil {
		return err
	}
	return h.postStats(ctx, s)
}

func (h *handlers) postStats(ctx context.Context, s *stats) error {
	_, err := h.cp.Do(ctx, http.MethodPost, "/lake/stats", nil, s, nil)
	return err
}

func statsOf(ctx context.Context, job *contract.Job, t *lake.Table, cfg settings) (*stats, error) {
	files, _, err := t.Files(ctx)
	if err != nil {
		return nil, err
	}
	out := &stats{DestinationID: *job.DestinationID, BankID: job.BankID, TableRef: *job.TableRef,
		FormatVersion: t.Metadata().FormatVersion(), Snapshots: len(t.Metadata().Snapshots()),
		Sequence: t.Metadata().LastSequenceNumber(), DataFiles: len(files.Data), EqualityDeletes: len(files.Equality),
		PartitionColumns: []string{}, KeyColumns: []string{}, Columns: []columnInfo{}, ColumnBytes: map[string]int64{}}
	if snap := t.CurrentSnapshot(); snap != nil {
		out.SnapshotID = &snap.SnapshotID
	}
	column := topColumns(t.Schema())
	for _, f := range t.Schema().Fields() {
		_, err := limitOf(f.Type, time.Time{})
		out.Columns = append(out.Columns, columnInfo{Name: strings.ToLower(f.Name), Time: err == nil, Sortable: comparerOf(f.Type) != nil})
	}
	for _, id := range t.Schema().IdentifierFieldIDs {
		out.KeyColumns = append(out.KeyColumns, column[id])
	}
	spec := t.Spec()
	for _, f := range spec.Fields() {
		for _, id := range f.SourceIDs {
			if name := column[id]; name != "" {
				out.PartitionColumns = append(out.PartitionColumns, name)
			}
		}
	}
	parts := newPartitionSizes(t, column, cfg.PlainColumns)
	small := map[string]int{}
	smallest := cfg.compaction().MinFileSizeBytes
	for _, e := range files.Data {
		df := e.DataFile()
		out.Rows += df.Count()
		out.Bytes += df.FileSizeBytes()
		parts.add(df, df.FileSizeBytes(), df.Count())
		if df.FileSizeBytes() < smallest {
			small[lake.PartitionKey(df)]++
		}
		for id, n := range df.ColumnSizes() {
			if name := column[id]; name != "" {
				out.ColumnBytes[name] += n
			}
		}
	}
	for _, n := range small {
		if n >= minMerge {
			out.SmallFiles += n
		}
	}
	remove := func(df iceberg.DataFile, dead int64) {
		out.DeleteFiles++
		out.Rows -= dead
		size := df.FileSizeBytes()
		if part := df.ContentSizeInBytes(); lake.IsVector(df) && part != nil {
			size = *part // several vectors share one file
		}
		out.Bytes += size
		// A delete for the whole table belongs to no partition.
		if where := t.Metadata().PartitionSpecByID(int(df.SpecID())); where != nil && !where.IsUnpartitioned() {
			parts.add(df, size, -dead)
		}
	}
	for target, deletes := range files.PerFile {
		_, live := files.Data[target]
		for _, df := range deletes {
			dead := df.Count()
			if !live {
				dead = 0
			}
			remove(df, dead)
		}
	}
	for _, e := range files.Loose {
		remove(e.DataFile(), e.DataFile().Count())
	}
	for _, e := range files.Equality {
		remove(e.DataFile(), 0)
	}
	out.Rows = max(out.Rows, 0)
	if out.Notes, err = encryptionNotes(ctx, t); err != nil {
		return nil, err
	}
	out.Partitions, out.PartitionsComplete = parts.largest()
	return out, nil
}

// encryptionNotes checks the table's newest metadata file. The sink confirms every file that it writes itself, but
// catalog servers write this one, with their own settings.
func encryptionNotes(ctx context.Context, t *lake.Table) ([]string, error) {
	want := t.Settings.Encryption
	if want.Type == "" || t.MetadataLocation() == "" {
		return []string{}, nil
	}
	store, err := t.Table.FS(ctx)
	if err != nil {
		return nil, err
	}
	seen, err := lake.EncryptionOf(ctx, store, t.MetadataLocation())
	if err != nil {
		return nil, fmt.Errorf("check the encryption of the table's metadata: %w", err)
	}
	if want.Confirms(seen) {
		return []string{}, nil
	}
	return []string{fmt.Sprintf("The catalog stores the table's metadata files with encryption %q, not with the one chosen in the "+
		"destination. Set the bucket's default encryption to it", seen)}, nil
}

// topColumns maps every field id, however deep, to the name of its top-level column, in lower case.
func topColumns(sc *iceberg.Schema) map[int]string {
	out := map[int]string{}
	var walk func(t iceberg.Type, name string)
	walk = func(t iceberg.Type, name string) {
		switch t := t.(type) {
		case *iceberg.StructType:
			for _, f := range t.FieldList {
				out[f.ID] = name
				walk(f.Type, name)
			}
		case *iceberg.ListType:
			out[t.ElementID] = name
			walk(t.Element, name)
		case *iceberg.MapType:
			out[t.KeyID], out[t.ValueID] = name, name
			walk(t.KeyType, name)
			walk(t.ValueType, name)
		}
	}
	for _, f := range sc.Fields() {
		name := strings.ToLower(f.Name)
		out[f.ID] = name
		walk(f.Type, name)
	}
	return out
}
