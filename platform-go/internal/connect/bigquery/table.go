package bigquery

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	bq "cloud.google.com/go/bigquery"
	"cloud.google.com/go/bigquery/storage/apiv1/storagepb"
	"cloud.google.com/go/bigquery/storage/managedwriter"

	"dcraft/platform/internal/connect"
	"dcraft/platform/internal/connect/warehouse"
)

const (
	requestBytes = 8 << 20 // BigQuery takes 10 MB per request, with some overhead
	ours         = "Kept by the connect service."
)

var limits = warehouse.Limits{
	MinDate: day(1, 1, 1), MaxDate: day(9999, 12, 31),
	MinTime: day(1, 1, 1), MaxTime: day(10000, 1, 1).Add(-time.Microsecond),
	Precision: 76, Scale: 38, RealTime: true, Nested: exact,
}

func day(y int, m time.Month, d int) time.Time { return time.Date(y, m, d, 0, 0, 0, 0, time.UTC) }

// exact says whether every number in a JSON value fits what the JSON type can hold.
func exact(raw json.RawMessage) bool {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	for {
		tok, err := dec.Token()
		if err != nil {
			return dec.InputOffset() >= int64(len(bytes.TrimSpace(raw)))
		}
		n, ok := tok.(json.Number)
		if !ok {
			continue
		}
		if _, err := strconv.ParseInt(n.String(), 10, 64); err == nil {
			continue
		}
		if _, err := strconv.ParseUint(n.String(), 10, 64); err == nil {
			continue
		}
		f, err := n.Float64()
		if err != nil {
			return false
		}
		want, ok1 := new(big.Rat).SetString(n.String())
		got, ok2 := new(big.Rat).SetString(strconv.FormatFloat(f, 'g', -1, 64))
		if !ok1 || !ok2 || want.Cmp(got) != 0 {
			return false
		}
	}
}

// field is the type of a column. A decimal is NUMERIC, or BIGNUMERIC when it is wider.
func field(c connect.Column) *bq.FieldSchema {
	f := &bq.FieldSchema{Name: name(c.Name), Type: bq.StringFieldType}
	switch c.Type {
	case connect.Boolean:
		f.Type = bq.BooleanFieldType
	case connect.Int, connect.Long:
		f.Type = bq.IntegerFieldType
	case connect.Float, connect.Double:
		f.Type = bq.FloatFieldType
	case connect.Decimal:
		if p, s, ok := limits.Decimal(c); ok && s <= 9 && p-s <= 29 {
			f.Type, f.Precision, f.Scale = bq.NumericFieldType, int64(p), int64(s)
		} else if ok && p-s <= 38 {
			f.Type, f.Precision, f.Scale = bq.BigNumericFieldType, int64(p), int64(s)
		}
	case connect.Date:
		f.Type = bq.DateFieldType
	case connect.Time:
		f.Type = bq.TimeFieldType
	case connect.Timestamp:
		f.Type = bq.DateTimeFieldType
	case connect.Timestamptz:
		f.Type = bq.TimestampFieldType
	case connect.Binary:
		f.Type = bq.BytesFieldType
	case connect.Struct, connect.List:
		f.Type = bq.JSONFieldType
	}
	return f
}

// keyTypes can be in a primary key.
var keyTypes = []bq.FieldType{bq.BooleanFieldType, bq.IntegerFieldType, bq.NumericFieldType, bq.BigNumericFieldType, bq.DateFieldType,
	bq.DateTimeFieldType, bq.TimestampFieldType, bq.StringFieldType}

// name is a column name BigQuery accepts. It allows most letters, but not these signs.
func name(s string) string {
	return strings.Map(func(r rune) rune {
		if strings.ContainsRune("!\"$()*,./;?@[\\]^`{}~", r) || r < ' ' {
			return '_'
		}
		return r
	}, s)
}

var (
	datasetName = regexp.MustCompile(`^[A-Za-z0-9_]+$`)
	tableName   = regexp.MustCompile(`^[\p{L}\p{M}\p{N}_ -]+$`)
	reserved    = []string{"_TABLE_", "_FILE_", "_PARTITION", "_ROW_TIMESTAMP", "__ROOT__", "_COLIDENTIFIER", "_CHANGE_SEQUENCE_NUMBER", "_CHANGE_TYPE", "_CHANGE_TIMESTAMP"}
)

func usable(t *connect.Target) error {
	if !datasetName.MatchString(t.Schema) || len(t.Schema) > 1024 {
		return connect.Fatal(fmt.Errorf("the dataset name %q may only have letters, numbers and _", t.Schema))
	}
	if !tableName.MatchString(t.Name) || len(t.Name) > 1024 {
		return connect.Fatal(fmt.Errorf("the table name %q cannot be used in BigQuery", t.Name))
	}
	if len(t.Keys) == 0 || len(t.Keys) > 16 {
		return connect.Fatal(fmt.Errorf("%s.%s must have 1 to 16 key columns", t.Schema, t.Name))
	}
	seen := map[string]string{}
	for _, c := range t.Columns {
		if err := warehouse.Name("column", c.Name, 300); err != nil {
			return err
		}
		n := strings.ToUpper(name(c.Name)) // names do not differ by letter case
		if other, twice := seen[n]; twice {
			return connect.Fatal(fmt.Errorf("the columns %s and %s of %s.%s get the same name in BigQuery", other, c.Name, t.Schema, t.Name))
		}
		seen[n] = c.Name
		if slices.ContainsFunc(reserved, func(r string) bool { return strings.HasPrefix(n, r) }) {
			return connect.Fatal(fmt.Errorf("BigQuery keeps the column name %s for itself", c.Name))
		}
		if slices.Contains(t.Keys, c.Name) && !slices.Contains(keyTypes, field(c).Type) {
			return connect.Fatal(fmt.Errorf("the key column %s has the type %s, which BigQuery does not allow in a key", c.Name, c.Type))
		}
	}
	return nil
}

func keys(t *connect.Target) (out []string) {
	for _, k := range t.Keys {
		out = append(out, name(k))
	}
	return out
}

func (d *destination) Prepare(ctx context.Context, t *connect.Target) error {
	if err := usable(t); err != nil {
		return err
	}
	if err := d.clock(ctx); err != nil {
		return err
	}
	set := d.rest.Dataset(t.Schema)
	info, err := set.Metadata(ctx)
	if missing(err) {
		err = set.Create(ctx, &bq.DatasetMetadata{Location: d.location, MaxTimeTravel: d.travel, Description: ours})
		if err == nil {
			info, err = set.Metadata(ctx)
		}
	}
	if err != nil {
		return explain(err)
	}
	if !strings.EqualFold(info.Location, d.location) {
		return connect.Fatal(fmt.Errorf("the dataset %s is in %s, but the settings say %s", t.Schema, info.Location, d.location))
	}
	table := set.Table(t.Name)
	meta, err := table.Metadata(ctx)
	if missing(err) {
		if err = table.Create(ctx, plan(t)); err == nil {
			meta, err = table.Metadata(ctx)
		}
	}
	if err != nil {
		return explain(err)
	}
	if meta.TableConstraints == nil || meta.TableConstraints.PrimaryKey == nil || !same(meta.TableConstraints.PrimaryKey.Columns, keys(t)) {
		return connect.Fatal(fmt.Errorf("the table %s.%s exists in BigQuery without the primary key %s", t.Schema, t.Name, strings.Join(keys(t), ", ")))
	}
	schema := slices.Clone(meta.Schema)
	for _, c := range t.Columns {
		want := field(c)
		at := slices.IndexFunc(schema, func(f *bq.FieldSchema) bool { return strings.EqualFold(f.Name, want.Name) })
		if at < 0 {
			schema = append(schema, want)
		} else if got := schema[at]; !holds(got, want) {
			return connect.Fatal(fmt.Errorf("the column %s of %s.%s is %s in BigQuery, but its values are now %s", c.Name, t.Schema, t.Name, shown(got), shown(want)))
		}
	}
	if len(schema) > len(meta.Schema) {
		if _, err := table.Update(ctx, bq.TableMetadataToUpdate{Schema: schema}, meta.ETag); err != nil {
			return explain(err)
		}
	}
	d.forget(d.path(t))
	return d.ready(ctx, t)
}

func plan(t *connect.Target) *bq.TableMetadata {
	m := &bq.TableMetadata{Description: ours, TableConstraints: &bq.TableConstraints{PrimaryKey: &bq.PrimaryKey{Columns: keys(t)}},
		Clustering: &bq.Clustering{Fields: keys(t)[:min(4, len(t.Keys))]}} // makes merging by key cheaper
	for _, c := range t.Columns {
		f := field(c)
		f.Required = slices.Contains(t.Keys, c.Name)
		m.Schema = append(m.Schema, f)
	}
	return m
}

func same(a, b []string) bool {
	return slices.EqualFunc(a, b, strings.EqualFold)
}

func holds(got, want *bq.FieldSchema) bool {
	if got.Type != want.Type || got.Repeated {
		return false
	}
	if want.Precision == 0 || got.Precision == 0 { // without a precision the column takes the widest
		return true
	}
	return got.Scale >= want.Scale && got.Precision-got.Scale >= want.Precision-want.Scale
}

func shown(f *bq.FieldSchema) string {
	if f.Precision > 0 {
		return fmt.Sprintf("%s(%d,%d)", f.Type, f.Precision, f.Scale)
	}
	return string(f.Type)
}

func (d *destination) path(t *connect.Target) string {
	return managedwriter.TableParentFromParts(d.project, t.Schema, t.Name)
}

// ready waits until the write API knows the table and all its columns. That can take minutes after
// they were added; rows with a column it does not know yet would be refused.
func (d *destination) ready(ctx context.Context, t *connect.Target) error {
	for until := time.Now().Add(10 * time.Minute); ; {
		s, err := d.write.GetWriteStream(ctx, &storagepb.GetWriteStreamRequest{Name: d.path(t) + "/streams/_default", View: storagepb.WriteStreamView_FULL})
		if err == nil {
			known := map[string]bool{}
			for _, f := range s.GetTableSchema().GetFields() {
				known[strings.ToUpper(f.GetName())] = true
			}
			if !slices.ContainsFunc(t.Columns, func(c connect.Column) bool { return !known[strings.ToUpper(name(c.Name))] }) {
				return nil
			}
		} else if !notYet(err) {
			return refused(err)
		}
		if time.Now().After(until) {
			return errors.New("BigQuery does not accept rows for the new table or columns yet")
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(d.pause):
		}
	}
}
