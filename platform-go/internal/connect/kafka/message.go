package kafka

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/twmb/franz-go/pkg/kgo"

	"dcraft/platform/internal/connect"
	"dcraft/platform/internal/connect/files/shape"
)

// How the rows of a topic are told apart.
const (
	byMessageKey = "key"
	byFields     = "fields"
	byOffset     = "offset"
)

// Columns that this source adds.
const (
	colKey       = "_key"
	colValue     = "_value"
	colOp        = "_op"
	colTopic     = "_topic"
	colPartition = "_partition"
	colOffset    = "_offset"
)

// Whether the message key of a topic with named key fields holds the same value as the field.
const (
	keyUnknown = iota
	keyIsField
	keyDiffers
)

// layout is what is known about the rows of one topic. It is saved with the positions.
type layout struct {
	Mode    string           `json:"mode,omitempty"`
	Keys    []string         `json:"keys,omitempty"`
	Columns []connect.Column `json:"columns,omitempty"`
	Match   int              `json:"match,omitempty"`

	cols     *shape.Columns
	last     *node            // the schema whose columns were added last
	position []connect.Column // that identify a message of another system than Kafka
}

func (l *layout) columns() *shape.Columns {
	if l.cols == nil {
		l.cols = shape.NewColumns(l.Columns)
	}
	return l.cols
}

// learn adds columns and reports whether any changed.
func (l *layout) learn(cols []connect.Column) bool {
	c, changed := l.columns(), false
	for _, one := range cols {
		if slices.Contains(l.Keys, one.Name) {
			one.Nullable = false
		}
		changed = c.Learn(one) || changed
	}
	l.Columns = c.List
	return changed
}

// message is a decoded record.
type message struct {
	rec      *kgo.Record
	key, val doc
	hasKey   bool
	hasVal   bool
	op       string // Debezium: c, u, d, r or t. Empty for ordinary messages
	ts       int64
	name     string         // of the message, in errors
	at       map[string]any // where it was, for a system that is not Kafka
}

func place(r *kgo.Record) string { return fmt.Sprintf("%s/%d/%d", r.Topic, r.Partition, r.Offset) }

func problem(name string, err error) error { return fmt.Errorf("message %s: %w", name, err) }

// read decodes a record. Whatever it cannot decode is an error, never a skipped message.
func (s *source) read(ctx context.Context, r *kgo.Record) (*message, error) {
	return s.decode(ctx, r, place(r)+" (topic/partition/offset)")
}

func (s *source) decode(ctx context.Context, r *kgo.Record, name string) (*message, error) {
	m := &message{rec: r, name: name, ts: r.Timestamp.UnixMilli(), hasKey: r.Key != nil, hasVal: r.Value != nil}
	var err error
	if m.hasKey {
		if m.key, err = s.decodeKey(ctx, r.Key); err != nil {
			return nil, problem(name, fmt.Errorf("its key: %w", err))
		}
		m.hasKey = m.key.v != nil
	}
	if !m.hasVal {
		return m, nil
	}
	if m.val, err = s.decodeValue(ctx, r.Value); err != nil {
		return nil, problem(name, err)
	}
	m.hasVal = m.val.v != nil
	if s.o.debezium {
		if err := m.unwrap(); err != nil {
			return nil, problem(name, connect.Fatal(err))
		}
	}
	return m, nil
}

func (s *source) decodeValue(ctx context.Context, raw []byte) (doc, error) {
	if s.o.valueText {
		if !utf8.Valid(raw) {
			return doc{}, connect.Fatal(errors.New("it is not UTF-8 text"))
		}
		return doc{v: string(raw)}, nil
	}
	if framed(raw) {
		if s.registry == nil {
			return doc{}, connect.Fatal(errors.New("it was written with a schema registry. Enter the address of the registry"))
		}
		return s.registry.decode(ctx, raw)
	}
	d, err := jsonDoc(raw)
	if err != nil && s.o.loose && utf8.Valid(raw) {
		return doc{v: string(raw)}, nil // such as ON or 21.5 C from a sensor
	}
	return d, err
}

// decodeKey also takes keys that are plain text or bytes. The text of a key must never change,
// because it names the row.
func (s *source) decodeKey(ctx context.Context, raw []byte) (doc, error) {
	if !s.o.keyText {
		if s.registry != nil && framed(raw) {
			return s.registry.decode(ctx, raw)
		}
		if d, err := jsonDoc(raw); err == nil {
			if _, object := d.object(); object || d.n != nil {
				return d, nil
			}
			if t, ok := d.v.(string); ok {
				return doc{v: t}, nil
			}
		}
	}
	if !utf8.Valid(raw) || strings.ContainsFunc(string(raw), func(r rune) bool { return r < ' ' }) {
		return doc{v: "0x" + hex.EncodeToString(raw)}, nil
	}
	return doc{v: string(raw)}, nil
}

const unavailable = "__debezium_unavailable_value"

// unwrap takes the row out of a Debezium message. Other messages stay as they are.
func (m *message) unwrap() error {
	env, ok := m.val.object()
	if !ok {
		return nil
	}
	if gone, has := env["__deleted"]; has { // written by ExtractNewRecordState in rewrite mode
		if gone == "true" || gone == true {
			m.op = "d"
		}
		return nil
	}
	op, _ := env["op"].(string)
	about, isSource := env["source"].(map[string]any)
	_, after := env["after"]
	_, before := env["before"]
	if !isSource || !(after || before || op == "t") || !slices.Contains([]string{"c", "u", "d", "r", "t"}, op) {
		return nil
	}
	m.op = op
	if n, ok := number64(about["ts_ms"]); ok && n > 0 {
		m.ts = n
	}
	old, now := m.val.field("before"), m.val.field("after")
	switch op {
	case "t":
		m.hasVal = false
		return nil
	case "d":
		m.val, m.hasVal = old, old.v != nil
		return m.document()
	}
	if now.v == nil {
		return errors.New("the Debezium change has no complete row. For MongoDB set capture.mode to change_streams_update_full")
	}
	if row, ok := now.object(); ok {
		was, _ := old.object()
		for name, v := range row {
			if !missing(v) {
				continue
			}
			if was[name] == nil || missing(was[name]) {
				return fmt.Errorf("the Debezium change leaves out the large column %s. Run ALTER TABLE ... REPLICA IDENTITY FULL on this table in PostgreSQL", name)
			}
			row[name] = was[name]
		}
	}
	m.val = now
	return m.document()
}

// document reads the rows of Debezium for MongoDB, which are JSON inside a text.
func (m *message) document() error {
	t, ok := m.val.v.(string)
	if !ok {
		return nil
	}
	v, err := shape.Value([]byte(t))
	if err != nil {
		return fmt.Errorf("the row inside the Debezium change: %w", err)
	}
	m.val = doc{v: v, raw: []byte(t)}
	return nil
}

func number64(v any) (int64, bool) {
	if j, ok := v.(json.Number); ok {
		n, err := j.Int64()
		return n, err == nil
	}
	return whole(v)
}

// missing tells whether Debezium left out a large value. It writes a fixed text instead: as
// text, as bytes, or inside a list.
func missing(v any) bool {
	switch x := v.(type) {
	case string:
		return x == unavailable || x == base64Text([]byte(unavailable))
	case []any:
		return len(x) == 1 && missing(x[0])
	case map[string]any:
		_, is := x[unavailable]
		return is
	}
	return false
}

// decide fixes how the rows of a topic are told apart, from its first messages.
func (l *layout) decide(o *options, topic string, first []*message) error {
	if named := o.keyFields[topic]; len(named) > 0 {
		l.Mode, l.Keys = byFields, named
		return nil
	}
	l.position = o.position
	l.Mode, l.Keys = byOffset, nil
	for _, c := range l.offsetColumns() {
		l.Keys = append(l.Keys, c.Name)
	}
	if o.perMessage || len(first) == 0 {
		return nil
	}
	for _, m := range first {
		if !m.hasKey && m.op != "t" {
			return nil
		}
	}
	for _, m := range first {
		if !m.hasKey {
			continue
		}
		l.Mode, l.Keys = byMessageKey, []string{colKey}
		if _, object := m.key.object(); object {
			l.Keys = nil
			for _, c := range m.key.columns() {
				if c.Type == connect.Struct || c.Type == connect.List {
					return connect.Fatal(fmt.Errorf("the message key of %s holds the nested field %s. Name its key fields, or choose one row per message", topic, c.Name))
				}
				l.Keys = append(l.Keys, c.Name)
			}
			if len(l.Keys) == 0 {
				return connect.Fatal(fmt.Errorf("the message key of %s is an empty object. Name its key fields, or choose one row per message", topic))
			}
		}
		return nil
	}
	return nil
}

// agrees tells whether the saved layout still fits the settings.
func (l *layout) agrees(o *options, topic string) bool {
	if named := o.keyFields[topic]; len(named) > 0 {
		return l.Mode == byFields && slices.Equal(l.Keys, named)
	}
	return l.Mode == byOffset || l.Mode == byMessageKey && !o.perMessage
}

// change turns a message into a row change and reports whether the columns grew.
func (l *layout) change(m *message) (c connect.Change, grew bool, err error) {
	fail := func(text string, args ...any) (connect.Change, bool, error) {
		return c, grew, problem(m.name, connect.Fatal(fmt.Errorf(text, args...)))
	}
	c.TS = m.ts
	if l.Mode == byOffset {
		return l.appended(m)
	}
	gone := !m.hasVal || m.op == "d"
	key, keyCols := map[string]any{}, []connect.Column(nil)
	switch l.Mode {
	case byMessageKey:
		if !m.hasKey {
			return fail("it has no key, but earlier messages of this topic had one. Choose one row per message, or name key fields, and load the source again")
		}
		if object, ok := m.key.object(); ok {
			keyCols = m.key.columns()
			for _, k := range l.Keys {
				if key[k] = object[k]; key[k] == nil {
					return fail("its key has no field %s", k)
				}
			}
		} else if l.Keys[0] != colKey {
			return fail("its key is not an object with the fields %s", strings.Join(l.Keys, ", "))
		} else {
			if m.key.n != nil {
				keyCols = []connect.Column{{Name: colKey, Type: m.key.n.col.Type}}
			} else {
				keyCols = []connect.Column{{Name: colKey, Type: connect.String}}
			}
			key[colKey] = m.key.v
		}
	case byFields:
		if key, err = l.namedKey(m, gone); err != nil {
			return fail("%s", err)
		}
	default:
		return fail("the layout of the topic is not known")
	}
	grew = l.learn(onlyKeys(keyCols, l.Keys))
	if gone {
		c.Op, c.Key = "DELETE", l.fit(key)
		return c, grew, nil
	}
	row, more := l.row(m)
	for k, v := range key {
		row[k] = v
	}
	grew = more || grew
	c.Op, c.Row = "INSERT", l.fit(row)
	if m.op == "u" {
		c.Op = "UPDATE"
	}
	c.Key = map[string]any{}
	for _, k := range l.Keys {
		c.Key[k] = c.Row[k]
	}
	return c, grew, nil
}

func onlyKeys(cols []connect.Column, keys []string) (out []connect.Column) {
	for _, c := range cols {
		if slices.Contains(keys, c.Name) {
			out = append(out, c)
		}
	}
	return out
}

// row reads the fields of a value and learns their columns.
func (l *layout) row(m *message) (map[string]any, bool) {
	object, ok := m.val.object()
	if !ok {
		if m.val.v == nil {
			return map[string]any{}, false
		}
		col, _ := shape.Infer(m.val.v)
		if m.val.n != nil {
			col = m.val.n.col
		}
		col.Name, col.Nullable = colValue, true
		return map[string]any{colValue: m.val.v}, l.learn([]connect.Column{col})
	}
	row, grew := make(map[string]any, len(object)+3), false
	if m.val.n != nil && len(m.val.n.fields) > 0 {
		if m.val.n != l.last {
			grew, l.last = l.learn(m.val.columns()), m.val.n
		}
	} else {
		for name, v := range object {
			if _, known := l.columns().Find(name); !known && v != nil {
				grew = l.learn(m.val.columns())
				break
			}
		}
	}
	for name, v := range object {
		if v == nil {
			if _, known := l.columns().Find(name); !known {
				continue // no value was ever seen, so there is nothing to lose
			}
		}
		row[name] = v
	}
	return row, grew
}

func (l *layout) fit(row map[string]any) map[string]any {
	for name, v := range row {
		c, _ := l.columns().Find(name)
		row[name] = shape.Fit(c.Type, v)
	}
	return row
}

// namedKey finds the key fields that a person named. For a deleted row they are only in the key
// of the message, or in the old row that Debezium sends.
func (l *layout) namedKey(m *message, gone bool) (map[string]any, error) {
	key := map[string]any{}
	from := func(d doc) string {
		object, _ := d.object()
		for _, k := range l.Keys {
			if key[k] = object[k]; key[k] == nil {
				return k
			}
		}
		return ""
	}
	_, structured := m.key.object()
	if m.hasVal {
		lacks := from(m.val)
		if lacks == "" {
			if !gone && len(l.Keys) == 1 && m.hasKey && !structured && l.Match != keyDiffers {
				l.Match = keyIsField
				if fmt.Sprint(shape.Fit(connect.String, loose(m.key.v))) != fmt.Sprint(shape.Fit(connect.String, loose(key[l.Keys[0]]))) {
					l.Match = keyDiffers
				}
			}
			return key, nil
		}
		if !gone {
			return nil, fmt.Errorf("it has no value in the key field %s", lacks)
		}
	}
	if structured && from(m.key) == "" {
		return key, nil
	}
	if m.hasKey && !structured && len(l.Keys) == 1 && l.Match == keyIsField {
		return map[string]any{l.Keys[0]: l.typed(l.Keys[0], m.key.v)}, nil
	}
	return nil, fmt.Errorf("it deletes a row, but it does not say which one: its key does not hold %s. Use the message key as the row key", strings.Join(l.Keys, ", "))
}

// typed writes a key that arrived as text in the type of its column.
func (l *layout) typed(name string, v any) any {
	c, _ := l.columns().Find(name)
	if t, ok := v.(string); ok && (c.Type == connect.Int || c.Type == connect.Long || c.Type == connect.Double) {
		return json.Number(t)
	}
	return v
}
