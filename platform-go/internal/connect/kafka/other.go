package kafka

// Other systems that hand over messages with a key and a value, such as Kinesis and MQTT, make
// rows the way topics do: the same choice of keys, the same columns, Debezium included.

import (
	"context"
	"maps"
	"time"

	"github.com/twmb/avro"
	"github.com/twmb/franz-go/pkg/kgo"

	"dcraft/platform/internal/connect"
	"dcraft/platform/internal/connect/files/shape"
	"dcraft/platform/internal/connect/spread"
)

// Format says how the messages of another system are read.
type Format struct {
	PerMessage bool // every message is a row
	Text       bool // values are text, also when they look like JSON
	Loose      bool // a value that is not JSON is taken as text
	Debezium   bool
	KeyFields  map[string][]string
	// Position are the columns that identify a message when every message is a row.
	Position []connect.Column
}

// Message is one message. Value nil with a key deletes the row.
type Message struct {
	Key, Value []byte
	At         time.Time
	Position   map[string]any // a value for every column of Format.Position
	Name       string         // of the message, in errors
}

// Table is what is known about the rows of one topic or stream. It can be saved as JSON.
type Table struct{ layout }

// Messages reads the messages of one source.
type Messages struct{ s *source }

// Truncate is the Change.Op of a message that says that the table was emptied.
const Truncate = "TRUNCATE"

func NewMessages(f Format) *Messages {
	return &Messages{&source{o: &options{perMessage: f.PerMessage, valueText: f.Text, loose: f.Loose, debezium: f.Debezium,
		keyFields: f.KeyFields, position: f.Position, leaveOut: map[string]bool{}}}}
}

func (m *Messages) message(ctx context.Context, table string, one Message) (*message, error) {
	msg, err := m.s.decode(ctx, &kgo.Record{Topic: table, Key: one.Key, Value: one.Value, Timestamp: one.At}, one.Name)
	if err != nil {
		return nil, err
	}
	msg.at = one.Position
	return msg, nil
}

// Lay finds the keys and columns of a table from some of its messages.
func (m *Messages) Lay(ctx context.Context, table string, first []Message) (*Table, error) {
	var all []*message
	for _, one := range first {
		msg, err := m.message(ctx, table, one)
		if err != nil {
			return nil, err
		}
		all = append(all, msg)
	}
	l, err := shapeOf(m.s.o, table, all)
	if err != nil {
		return nil, err
	}
	l.learnKeys()
	return &Table{*l}, nil
}

// Read is a message that was decoded, or why it cannot be.
type Read struct{ decoded }

// Decode reads messages of one table on several processors. Change takes them in their order.
func (m *Messages) Decode(ctx context.Context, table string, all []Message) []Read {
	out := make([]Read, len(all))
	spread.Each(len(all), readTogether, func(i int) { out[i].message, out[i].err = m.message(ctx, table, all[i]) })
	return out
}

// Change turns a message into a row change. grew says that the table has new or wider columns.
// The first message fixes how the rows are told apart, unless Lay did.
func (m *Messages) Change(table string, t *Table, one Read) (c connect.Change, grew bool, err error) {
	msg, err := one.message, one.err
	if err != nil {
		return c, false, err
	}
	t.position = m.s.o.position
	if t.Mode == "" {
		if err := t.decide(m.s.o, table, []*message{msg}); err != nil {
			return c, false, err
		}
	}
	if msg.op == "t" && t.Mode != byOffset {
		return connect.Change{Op: Truncate, TS: msg.ts}, false, nil
	}
	return t.change(msg)
}

// Agrees says whether the saved keys still fit the settings.
func (m *Messages) Agrees(table string, t *Table) bool {
	return t.Mode == "" || t.agrees(m.s.o, table)
}

// Schema is the table as the feed wants it.
func (t *Table) Schema(namespace, name string) connect.Table {
	return connect.Table{Schema: namespace, Name: name, Columns: t.Columns, Keys: t.Keys}
}

func (l *layout) offsetColumns() []connect.Column {
	if l.position != nil {
		return l.position
	}
	return []connect.Column{{Name: colTopic, Type: connect.String}, {Name: colPartition, Type: connect.Int}, {Name: colOffset, Type: connect.Long}}
}

// appended makes one row per message.
func (l *layout) appended(m *message) (c connect.Change, grew bool, err error) {
	c.TS, c.Op = m.ts, "INSERT"
	cols, keys := l.offsetColumns(), l.offsetColumns()
	extra := map[string]any{colTopic: m.rec.Topic, colPartition: m.rec.Partition, colOffset: m.rec.Offset}
	if m.at != nil {
		extra = maps.Clone(m.at)
	}
	if m.hasKey {
		cols = append(cols, connect.Column{Name: colKey, Type: connect.String, Nullable: true})
		extra[colKey] = shape.Fit(connect.String, loose(m.key.v))
	}
	if m.op != "" {
		cols = append(cols, connect.Column{Name: colOp, Type: connect.String, Nullable: true})
		extra[colOp] = m.op
	}
	grew = l.learn(cols)
	row, more := l.row(m)
	for k, v := range extra {
		row[k] = v
	}
	c.Row = l.fit(row)
	c.Key = map[string]any{}
	for _, k := range keys {
		c.Key[k.Name] = c.Row[k.Name]
	}
	return c, grew || more, nil
}

// AvroRows says how the values of an Avro schema become rows, in the way the messages of a topic
// do. Avro files use it.
func AvroRows(s *avro.Schema) (columns []connect.Column, row func(any) map[string]any) {
	root := s.Root()
	n := (&avroShape{known: map[string]*node{}}).of(root, root.Namespace)
	if len(n.fields) > 0 {
		for _, f := range n.fields {
			columns = append(columns, f.col)
		}
		return columns, func(v any) map[string]any {
			m, _ := n.write(v).(map[string]any)
			return m
		}
	}
	col := n.col
	col.Name, col.Nullable = colValue, true
	return []connect.Column{col}, func(v any) map[string]any { return map[string]any{colValue: n.write(v)} }
}
