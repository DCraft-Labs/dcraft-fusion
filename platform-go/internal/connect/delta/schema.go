package delta

import (
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/google/uuid"

	"dcraft/platform/internal/connect"
	"dcraft/platform/internal/connect/warehouse"
)

var limits = warehouse.Limits{
	MinDate: day(1, 1, 1), MaxDate: day(9999, 12, 31),
	MinTime: day(1, 1, 1), MaxTime: day(10000, 1, 1).Add(-time.Microsecond),
	Precision: 38, Scale: 38,
}

func day(y int, m time.Month, d int) time.Time { return time.Date(y, m, d, 0, 0, 0, 0, time.UTC) }

// The parts of the protocol this writer keeps to. A table that asks for more is refused.
var (
	canRead  = []string{"deletionVectors", "timestampNtz"}
	canWrite = []string{"deletionVectors", "timestampNtz", "appendOnly", "invariants"}
)

const ntz = "timestampNtz"

// field is a column in the schema of the table.
type field struct {
	Name     string                     `json:"name"`
	Type     json.RawMessage            `json:"type"`
	Nullable bool                       `json:"nullable"`
	Metadata map[string]json.RawMessage `json:"metadata"`
}

func (f field) kind() string {
	var s string
	_ = json.Unmarshal(f.Type, &s)
	return s
}

// typeOf is the Delta type of a column. Nested values and times of day are kept as text.
func typeOf(c connect.Column) string {
	switch c.Type {
	case connect.Boolean:
		return "boolean"
	case connect.Int:
		return "integer"
	case connect.Long:
		return "long"
	case connect.Float:
		return "float"
	case connect.Double:
		return "double"
	case connect.Decimal:
		if p, s, ok := limits.Decimal(c); ok {
			return fmt.Sprintf("decimal(%d,%d)", p, s)
		}
	case connect.Date:
		return "date"
	case connect.Timestamp:
		return "timestamp_ntz"
	case connect.Timestamptz:
		return "timestamp"
	case connect.Binary:
		return "binary"
	}
	return "string"
}

// arrowOf is a Delta type as the data files hold it, or nil for nested types.
func arrowOf(kind string) arrow.DataType {
	switch kind {
	case "string":
		return text
	case "long":
		return long
	case "integer":
		return integer
	case "short":
		return arrow.PrimitiveTypes.Int16
	case "byte":
		return arrow.PrimitiveTypes.Int8
	case "float":
		return arrow.PrimitiveTypes.Float32
	case "double":
		return arrow.PrimitiveTypes.Float64
	case "boolean":
		return yesNo
	case "binary":
		return arrow.BinaryTypes.Binary
	case "date":
		return arrow.FixedWidthTypes.Date32
	case "timestamp":
		return &arrow.TimestampType{Unit: arrow.Microsecond, TimeZone: "UTC"}
	case "timestamp_ntz":
		return &arrow.TimestampType{Unit: arrow.Microsecond}
	}
	if p, s, ok := strings.Cut(strings.TrimSuffix(strings.TrimPrefix(kind, "decimal("), ")"), ","); ok && strings.HasPrefix(kind, "decimal(") {
		precision, err1 := strconv.Atoi(strings.TrimSpace(p))
		scale, err2 := strconv.Atoi(strings.TrimSpace(s))
		if err1 == nil && err2 == nil && precision >= 1 && precision <= 38 && scale >= 0 && scale <= precision {
			return &arrow.Decimal128Type{Precision: int32(precision), Scale: int32(scale)}
		}
	}
	return nil
}

// name is a column name that a Parquet file of a Delta table may have.
func name(s string) string {
	return strings.Map(func(r rune) rune {
		if strings.ContainsRune(" ,;{}()\n\t=", r) || r < ' ' {
			return '_'
		}
		return r
	}, s)
}

var folder = regexp.MustCompile(`^[\p{L}\p{N}][\p{L}\p{N}_.-]*$`)

func usable(t *connect.Target) error {
	if !folder.MatchString(t.Schema) || !folder.MatchString(t.Name) || len(t.Schema)+len(t.Name) > 500 {
		return connect.Fatal(fmt.Errorf("the table name %s.%s may only have letters, numbers, _, - and dots, and must start with a letter or number", t.Schema, t.Name))
	}
	if len(t.Keys) == 0 {
		return connect.Fatal(fmt.Errorf("%s.%s has no key columns", t.Schema, t.Name))
	}
	seen := map[string]string{}
	for _, c := range t.Columns {
		if err := warehouse.Name("column", c.Name, 1000); err != nil {
			return err
		}
		n := strings.ToLower(name(c.Name))
		if other, twice := seen[n]; twice {
			return connect.Fatal(fmt.Errorf("the columns %s and %s of %s.%s get the same name in the Delta table", other, c.Name, t.Schema, t.Name))
		}
		seen[n] = c.Name
	}
	return nil
}

func ptr[T any](v T) *T { return &v }

// create gives the first version of a table.
func create(t *connect.Target, keep int) ([]action, error) {
	days := fmt.Sprintf("interval %d days", keep)
	m := &metaData{ID: uuid.NewString(), PartitionColumns: []string{}, CreatedTime: ptr(time.Now().UnixMilli()),
		Configuration: pairs{"delta.enableDeletionVectors": ptr("true"), "delta.deletedFileRetentionDuration": &days, "delta.logRetentionDuration": &days}}
	m.Format.Provider = "parquet"
	p := &protocol{MinReaderVersion: 3, MinWriterVersion: 7, ReaderFeatures: []string{"deletionVectors"}, WriterFeatures: []string{"deletionVectors"}}
	return widen(p, m, nil, t)
}

// widen adds the columns that are missing. It gives no actions when there is nothing to add.
func widen(p *protocol, m *metaData, have []field, t *connect.Target) ([]action, error) {
	fields, more := slices.Clone(have), false
	for _, c := range t.Columns {
		want := typeOf(c)
		at := slices.IndexFunc(fields, func(f field) bool { return strings.EqualFold(f.Name, name(c.Name)) })
		if at < 0 {
			kind, _ := json.Marshal(want)
			fields, more = append(fields, field{Name: name(c.Name), Type: kind, Nullable: true, Metadata: map[string]json.RawMessage{}}), true
		} else if got := fields[at].kind(); got != want {
			return nil, connect.Fatal(fmt.Errorf("the column %s of %s.%s is %s in the Delta table, but its values are now %s", c.Name, t.Schema, t.Name, got, want))
		}
	}
	if !more {
		return nil, nil
	}
	schema, err := json.Marshal(map[string]any{"type": "struct", "fields": fields})
	if err != nil {
		return nil, errors.New("the schema of the Delta table cannot be written")
	}
	next := *m
	next.SchemaString = string(schema)
	out := []action{{MetaData: &next}}
	needs := slices.ContainsFunc(fields, func(f field) bool { return f.kind() == "timestamp_ntz" }) && !slices.Contains(p.WriterFeatures, ntz)
	if needs {
		p = &protocol{MinReaderVersion: 3, MinWriterVersion: 7, ReaderFeatures: append(slices.Clone(p.ReaderFeatures), ntz), WriterFeatures: append(slices.Clone(p.WriterFeatures), ntz)}
	}
	if needs || have == nil {
		out = append([]action{{Protocol: p}}, out...)
	}
	return out, nil
}

// fields checks that this writer may change the table, and gives its columns.
func (s *snapshot) fields() ([]field, error) {
	p, m := s.protocol, s.meta
	if p.MinReaderVersion != 3 || p.MinWriterVersion != 7 || !slices.Contains(p.WriterFeatures, "deletionVectors") || m.Configuration.get("delta.enableDeletionVectors") != "true" {
		return nil, connect.Fatal(errors.New("the Delta table exists without deletion vectors, so it was not made by this service; use another folder"))
	}
	for _, f := range p.ReaderFeatures {
		if !slices.Contains(canRead, f) {
			return nil, connect.Fatal(fmt.Errorf("the Delta table uses %s, which this service cannot keep to", f))
		}
	}
	for _, f := range p.WriterFeatures {
		if !slices.Contains(canWrite, f) {
			return nil, connect.Fatal(fmt.Errorf("the Delta table uses %s, which this service cannot keep to", f))
		}
	}
	if m.Configuration.get("delta.appendOnly") == "true" || len(m.PartitionColumns) > 0 || m.Format.Provider != "parquet" {
		return nil, connect.Fatal(errors.New("the Delta table is append-only or has partitions, which this service does not support"))
	}
	var schema struct {
		Fields []field `json:"fields"`
	}
	if json.Unmarshal([]byte(m.SchemaString), &schema) != nil || len(schema.Fields) == 0 {
		return nil, connect.Fatal(errors.New("the schema of the Delta table cannot be read"))
	}
	for _, f := range schema.Fields {
		if arrowOf(f.kind()) == nil || !f.Nullable || f.Metadata["delta.invariants"] != nil {
			return nil, connect.Fatal(fmt.Errorf("the column %s of the Delta table has a type or a rule that this service does not support", f.Name))
		}
	}
	return schema.Fields, nil
}

// columns is the shape of the data files.
func columns(fields []field) *arrow.Schema {
	out := make([]arrow.Field, len(fields))
	for i, f := range fields {
		out[i] = nullable(f.Name, arrowOf(f.kind()))
	}
	return arrow.NewSchema(out, nil)
}

func place(s *arrow.Schema, column string) int {
	return slices.IndexFunc(s.Fields(), func(f arrow.Field) bool { return strings.EqualFold(f.Name, name(column)) })
}

var interval = regexp.MustCompile(`(?i)^\s*(?:interval\s+)?(\d+)\s+(hour|day|week)s?\s*$`)

// kept is how long a removed file must stay, from the settings of the table.
func (s *snapshot) kept(property string) time.Duration {
	const week = 7 * 24 * time.Hour
	m := interval.FindStringSubmatch(s.meta.Configuration.get(property))
	if m == nil {
		return week
	}
	n, err := strconv.Atoi(m[1])
	if err != nil || n > 100_000 {
		return week
	}
	return max(24*time.Hour, time.Duration(n)*map[string]time.Duration{"hour": time.Hour, "day": 24 * time.Hour, "week": week}[strings.ToLower(m[2])])
}
