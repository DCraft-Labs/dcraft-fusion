package lake

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/arrow-go/v18/arrow/compute"
	"github.com/apache/iceberg-go"
)

// Columns that a history table (upkeep/versions.go) or a table of changes has besides those of its table.
const (
	ValidFrom   = "_valid_from"
	ValidTo     = "_valid_to"
	IsCurrent   = "_is_current"
	ChangeOp    = "_change_op"
	ChangeAt    = "_change_at"
	ChangeOrder = "_change_order"

	// Names of the tables that belong to one that is kept with every version of its rows.
	ChangesSuffix = "_changes"
	HistorySuffix = "_history"

	replacedBy = "dcraft.replaced-by" // cdc-sink-go/history.go
)

// OfHistory tells whether a column says something about a version, not about the row.
func OfHistory(name string) bool {
	return slices.Contains([]string{ValidFrom, ValidTo, IsCurrent, ChangeOp, ChangeAt, ChangeOrder}, name)
}

// HistoryInstead is the history table that is written instead of this one, as "schema.table", or "".
func (t *Table) HistoryInstead() string {
	name := t.Properties()[replacedBy]
	if name == "" {
		return ""
	}
	id := slices.Clone(t.Identifier())
	id[len(id)-1] = name
	return strings.Join(id, ".")
}

// IsCopy reports whether this is a table of changes or a history, and not a table that only has such a name.
func (t *Table) IsCopy() bool {
	for _, name := range []string{ChangeOp, ChangeOrder} {
		if _, ok := t.Schema().FindFieldByName(name); !ok {
			return false
		}
	}
	return true
}

// HasCurrent reports whether a file of a history table may hold current versions.
func (t *Table) HasCurrent(df iceberg.DataFile) bool {
	spec := t.Metadata().PartitionSpecByID(int(df.SpecID()))
	if spec == nil {
		return true
	}
	for _, f := range spec.Fields() {
		if f.Name == IsCurrent {
			current, known := df.Partition()[f.FieldID].(bool)
			return current || !known
		}
	}
	return true
}

// OnlyCurrent returns the rows of a batch that are current versions. The caller releases the result, and still owns rec.
func OnlyCurrent(ctx context.Context, rec arrow.RecordBatch) (arrow.RecordBatch, error) {
	at := rec.Schema().FieldIndices(IsCurrent)
	if len(at) != 1 {
		return nil, fmt.Errorf("column %s was not read", IsCurrent)
	}
	now, ok := rec.Column(at[0]).(*array.Boolean)
	if !ok {
		return nil, fmt.Errorf("column %s was read as %s", IsCurrent, rec.Column(at[0]).DataType())
	}
	return compute.FilterRecordBatch(ctx, rec, now, compute.DefaultFilterOptions())
}
