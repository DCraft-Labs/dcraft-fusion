package bigquery

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	bq "cloud.google.com/go/bigquery"
	"cloud.google.com/go/bigquery/storage/apiv1/storagepb"
	"cloud.google.com/go/bigquery/storage/managedwriter"
	"github.com/googleapis/gax-go/v2/apierror"
	"google.golang.org/api/iterator"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protodesc"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/types/descriptorpb"
	"google.golang.org/protobuf/types/dynamicpb"

	"dcraft/platform/internal/connect"
	"dcraft/platform/internal/connect/warehouse"
)

// stream is an open stream of one table with the shape of its rows.
type stream struct {
	*managedwriter.ManagedStream
	shape protoreflect.MessageDescriptor
}

func (d *destination) forget(path string) {
	if s := d.streams[path]; s != nil {
		_ = s.Close()
		delete(d.streams, path)
	}
}

func (d *destination) stream(t *connect.Target) (*stream, error) {
	path := d.path(t)
	if s := d.streams[path]; s != nil && s.shape.Fields().Len() == len(t.Columns)+2 {
		return s, nil
	}
	d.forget(path)
	plain, shape, err := describe(t)
	if err != nil {
		return nil, connect.Fatal(fmt.Errorf("the columns of %s.%s cannot be described to BigQuery", t.Schema, t.Name))
	}
	ms, err := d.write.NewManagedStream(d.life, managedwriter.WithDestinationTable(path), managedwriter.WithType(managedwriter.DefaultStream),
		managedwriter.WithSchemaDescriptor(plain), managedwriter.EnableWriteRetries(true))
	if err != nil {
		return nil, refused(err)
	}
	s := &stream{ms, shape}
	d.streams[path] = s
	return s, nil
}

// describe gives the shape of a row: a field per column, then the kind of change and its number.
func describe(t *connect.Target) (*descriptorpb.DescriptorProto, protoreflect.MessageDescriptor, error) {
	row := &descriptorpb.DescriptorProto{Name: proto.String("Row")}
	add := func(column string, kind descriptorpb.FieldDescriptorProto_Type) {
		n := int32(len(row.Field) + 1)
		f := &descriptorpb.FieldDescriptorProto{Name: proto.String(column), Number: proto.Int32(n), Type: kind.Enum(), Label: descriptorpb.FieldDescriptorProto_LABEL_OPTIONAL.Enum()}
		if !protoreflect.Name(column).IsValid() {
			f.Name, f.Options = proto.String(fmt.Sprintf("column_%d_", n)), &descriptorpb.FieldOptions{}
			proto.SetExtension(f.Options, storagepb.E_ColumnName, column)
		}
		row.Field = append(row.Field, f)
	}
	for _, c := range t.Columns {
		kind := descriptorpb.FieldDescriptorProto_TYPE_STRING // also for numbers with a fixed point, dates, times and JSON
		switch c.Type {
		case connect.Boolean:
			kind = descriptorpb.FieldDescriptorProto_TYPE_BOOL
		case connect.Int, connect.Long, connect.Timestamptz:
			kind = descriptorpb.FieldDescriptorProto_TYPE_INT64
		case connect.Float, connect.Double:
			kind = descriptorpb.FieldDescriptorProto_TYPE_DOUBLE
		case connect.Binary:
			kind = descriptorpb.FieldDescriptorProto_TYPE_BYTES
		}
		add(name(c.Name), kind)
	}
	add("_CHANGE_TYPE", descriptorpb.FieldDescriptorProto_TYPE_STRING)
	add("_CHANGE_SEQUENCE_NUMBER", descriptorpb.FieldDescriptorProto_TYPE_STRING)
	file, err := protodesc.NewFile(&descriptorpb.FileDescriptorProto{Name: proto.String("row.proto"), Package: proto.String("connect"), Syntax: proto.String("proto2"),
		MessageType: []*descriptorpb.DescriptorProto{row}}, nil)
	if err != nil {
		return nil, nil, err
	}
	return row, file.Messages().Get(0), nil
}

func value(kind string, v any) protoreflect.Value {
	switch x := v.(type) {
	case time.Time:
		switch kind {
		case connect.Date:
			v = x.Format("2006-01-02")
		case connect.Timestamptz:
			v = x.UnixMicro()
		default:
			v = x.Format("2006-01-02T15:04:05.000000")
		}
	case json.RawMessage:
		v = string(x)
	case string:
		if kind == connect.Time {
			if n, err := warehouse.Clock(x); err == nil {
				v = time.UnixMicro(n).UTC().Format("15:04:05.000000")
			}
		}
	}
	return protoreflect.ValueOf(v)
}

func encode(t *connect.Target, shape protoreflect.MessageDescriptor, rows []connect.Row, number int64) ([][]byte, error) {
	fields, out := shape.Fields(), make([][]byte, len(rows))
	at := make([]int, len(t.Keys))
	for i, k := range t.Keys {
		at[i] = slices.IndexFunc(t.Columns, func(c connect.Column) bool { return c.Name == k })
	}
	order := protoreflect.ValueOfString(fmt.Sprintf("%X", number))
	for n, r := range rows {
		m := dynamicpb.NewMessage(shape)
		for i, v := range r.Values {
			if v != nil {
				m.Set(fields.Get(i), value(t.Columns[i].Type, v))
			}
		}
		for i, v := range r.Key {
			m.Set(fields.Get(at[i]), value(t.Columns[at[i]].Type, v))
		}
		change := "UPSERT"
		if r.Delete {
			change = "DELETE"
		}
		m.Set(fields.Get(len(t.Columns)), protoreflect.ValueOfString(change))
		m.Set(fields.Get(len(t.Columns)+1), order)
		b, err := proto.Marshal(m)
		if err != nil || len(b) > requestBytes {
			return nil, connect.BadRow(errors.New("a row is larger than the 8 MB that can be sent to BigQuery"))
		}
		out[n] = b
	}
	return out, nil
}

func (d *destination) Apply(ctx context.Context, t *connect.Target, rows []connect.Row) error {
	if len(rows) == 0 {
		return nil
	}
	if err := d.clock(ctx); err != nil {
		return err
	}
	rows, err := limits.Fit(t, rows)
	if err != nil {
		return err
	}
	if err := d.note(ctx, t, rows); err != nil {
		return err
	}
	return d.append(ctx, t, rows)
}

// append sends rows to the write API and waits until they are stored.
func (d *destination) append(ctx context.Context, t *connect.Target, rows []connect.Row) error {
	if len(rows) == 0 {
		return nil
	}
	s, err := d.stream(t)
	if err != nil {
		return err
	}
	data, err := encode(t, s.shape, rows, d.versions.Next())
	if err != nil {
		return err
	}
	var results []*managedwriter.AppendResult
	for len(data) > 0 {
		n, size := 0, 0
		for n < len(data) && (n == 0 || size+len(data[n]) <= requestBytes) {
			size += len(data[n]) + 8
			n++
		}
		r, err := s.AppendRows(ctx, data[:n])
		if err != nil {
			d.forget(d.path(t))
			return refused(err)
		}
		results, data = append(results, r), data[n:]
	}
	// The rows are stored when every request was answered. After an error the whole batch comes
	// again, with a higher number, which also repairs a batch that was stored in part.
	for _, r := range results {
		full, err := r.FullResponse(ctx)
		if len(full.GetRowErrors()) > 0 {
			return connect.BadRow(fmt.Errorf("BigQuery does not accept %d rows (%s)", len(full.GetRowErrors()), full.GetRowErrors()[0].GetCode()))
		}
		if err != nil {
			d.forget(d.path(t))
			return refused(err)
		}
	}
	return nil
}

// notYet are the answers for a table that was made a moment ago.
func notYet(err error) bool { return status.Code(err) == codes.NotFound }

// refused explains an error of the write API. Its text can hold values, so it is left out.
func refused(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	switch code := status.Code(err); code {
	case codes.Unauthenticated, codes.PermissionDenied:
		return connect.Fatal(errors.New("the account may not write to this BigQuery table; it needs the role BigQuery Data Editor"))
	case codes.NotFound:
		return errors.New("the table is not in BigQuery; it is created again")
	default:
		detail := &storagepb.StorageError{}
		if e, ok := apierror.FromError(err); ok && e.Details().ExtractProtoMessage(detail) == nil {
			return fmt.Errorf("BigQuery refused the batch (%s, %s)", code, detail.GetCode())
		}
		return fmt.Errorf("BigQuery refused the batch (%s)", code)
	}
}

func quote(s string) string { return "`" + strings.ReplaceAll(s, "`", "") + "`" }

func (d *destination) table(t *connect.Target) string {
	return quote(d.project + "." + t.Schema + "." + t.Name)
}

// Truncate deletes row by row: BigQuery refuses statements that change a table while changes are
// being sent to it, or were not merged yet.
func (d *destination) Truncate(ctx context.Context, t *connect.Target) error {
	_, err := d.remove(ctx, t, "TRUE")
	return err
}

// asText is the value of a column as text. BigQuery refuses to read bytes that are no text as such.
func asText(c connect.Column) string {
	if c.Type == connect.Binary {
		return "TO_HEX(" + quote(name(c.Name)) + ")"
	}
	return "CAST(" + quote(name(c.Name)) + " AS STRING)"
}

// Erase deletes the rows of the people. BigQuery then still holds them in the changes it has not
// merged, for the days of time travel of the dataset, and seven more days for its own recovery.
func (d *destination) Erase(ctx context.Context, t *connect.Target, column string, values []string) (int64, error) {
	hashes := warehouse.Hashes(values)
	if len(hashes) == 0 {
		return 0, nil
	}
	col, err := warehouse.Column(t, column)
	if err != nil {
		return 0, err
	}
	condition := "TO_HEX(SHA256(LOWER(TRIM(" + asText(col) + ")))) IN ('" + strings.Join(hashes, "', '") + "')"
	if slices.Contains(t.Keys, col.Name) {
		if err := d.eraseNoted(ctx, t, condition); err != nil {
			return 0, err
		}
	}
	return d.remove(ctx, t, condition)
}

// remove sends a DELETE for the key of every row that the condition is true for.
func (d *destination) remove(ctx context.Context, t *connect.Target, condition string) (int64, error) {
	meta, err := d.rest.Dataset(t.Schema).Table(t.Name).Metadata(ctx)
	if err != nil {
		return 0, explain(err)
	}
	if meta.MaxStaleness != nil && *meta.MaxStaleness != (bq.IntervalValue{}) {
		return 0, connect.Fatal(fmt.Errorf("the option max_staleness of %s.%s hides the newest rows; remove it, then rows can be deleted", t.Schema, t.Name))
	}
	parts := make([]string, len(t.Keys))
	for i, k := range t.Keys {
		c := t.Columns[slices.IndexFunc(t.Columns, func(c connect.Column) bool { return c.Name == k })]
		switch parts[i] = quote(name(k)); field(c).Type {
		case bq.IntegerFieldType, bq.BooleanFieldType, bq.StringFieldType:
		case bq.TimestampFieldType:
			parts[i] = "UNIX_MICROS(" + parts[i] + ")"
		default:
			parts[i] = "CAST(" + parts[i] + " AS STRING)"
		}
	}
	it, err := d.rest.Query("SELECT " + strings.Join(parts, ", ") + " FROM " + d.table(t) + " AS t WHERE " + condition).Read(ctx)
	if err != nil {
		return 0, explain(err)
	}
	var gone int64
	var rows []connect.Row
	send := func() error {
		err := d.Apply(ctx, t, rows)
		gone, rows = gone+int64(len(rows)), nil
		return err
	}
	for {
		var line []bq.Value
		err := it.Next(&line)
		if errors.Is(err, iterator.Done) {
			err = send()
			return gone, err
		}
		if err != nil {
			return 0, explain(err)
		}
		r := connect.Row{Delete: true, Key: make([]any, len(line))}
		for i, v := range line {
			c := t.Columns[slices.IndexFunc(t.Columns, func(c connect.Column) bool { return c.Name == t.Keys[i] })]
			if r.Key[i], err = back(c.Type, v); err != nil {
				return 0, err
			}
		}
		if rows = append(rows, r); len(rows) == 10_000 {
			if err := send(); err != nil {
				return 0, err
			}
		}
	}
}

// back turns a key that was read into the form of a connect.Row.
func back(kind string, v any) (any, error) {
	switch x := v.(type) {
	case int64:
		if kind == connect.Timestamptz {
			return time.UnixMicro(x).UTC(), nil
		}
		return x, nil
	case bool:
		return x, nil
	case string:
		layout := map[string]string{connect.Date: "2006-01-02", connect.Timestamp: "2006-01-02 15:04:05.999999"}[kind]
		if layout == "" {
			return x, nil
		}
		if at, err := time.Parse(layout, x); err == nil {
			return at, nil
		}
	}
	return nil, errors.New("BigQuery gave a key in an unexpected form")
}
