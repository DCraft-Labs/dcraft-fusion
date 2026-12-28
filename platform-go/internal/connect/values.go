package connect

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// Misfits is the column that keeps the text of values that did not fit their column.
const Misfits = "_cdc_misfits"

func decodeObject(raw json.RawMessage) (map[string]json.RawMessage, error) {
	var m map[string]json.RawMessage
	return m, json.Unmarshal(raw, &m)
}

// convert turns a JSON value into the Go value that Row promises for the column type.
func convert(kind string, raw json.RawMessage) (any, error) {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || string(raw) == "null" {
		return nil, nil
	}
	if kind == Struct || kind == List {
		return json.RawMessage(raw), nil
	}
	text := ""
	if raw[0] == '"' {
		if inside := raw[1:max(len(raw)-1, 1)]; plain(inside) {
			text = string(inside)
		} else if err := json.Unmarshal(raw, &text); err != nil {
			return nil, err
		}
	} else if text = string(raw); raw[0] == '{' || raw[0] == '[' {
		if kind == String {
			return text, nil
		}
		return nil, fmt.Errorf("a nested value is not a %s", kind)
	}
	switch kind {
	case Boolean:
		return strconv.ParseBool(text)
	case Int, Long:
		if n, err := strconv.ParseInt(text, 10, 64); err == nil && (kind == Long || n == int64(int32(n))) {
			return n, nil
		}
		return nil, fmt.Errorf("not a whole number of this size")
	case Float, Double:
		return strconv.ParseFloat(text, 64)
	case Decimal:
		if _, err := strconv.ParseFloat(text, 64); err != nil {
			return nil, fmt.Errorf("not a number")
		}
		return text, nil
	case Date:
		return time.Parse(time.DateOnly, text)
	case Timestamp, Timestamptz:
		for _, layout := range []string{"2006-01-02T15:04:05.999999999", time.RFC3339Nano, "2006-01-02 15:04:05.999999999"} {
			if t, err := time.Parse(layout, text); err == nil {
				return t.UTC(), nil
			}
		}
		return nil, fmt.Errorf("not a date and time")
	case Binary:
		return base64.StdEncoding.DecodeString(text)
	case Time, String:
		return text, nil
	}
	return nil, fmt.Errorf("unknown column type %q", kind)
}

// places are the places of a table's columns by their name.
func (t *Target) places() map[string]int {
	at := make(map[string]int, len(t.Columns))
	for i := len(t.Columns) - 1; i >= 0; i-- {
		if t.Columns[i].Name != Misfits {
			at[t.Columns[i].Name] = i
		}
	}
	return at
}

func rowOf(t *Target, epoch uint64, e *contractEvent) (Row, int, error) {
	return rowAt(t, t.places(), epoch, e)
}

// rowAt builds a destination row. Values that do not fit become nil and are kept as text. at is t.places().
func rowAt(t *Target, at map[string]int, epoch uint64, e *contractEvent) (Row, int, error) {
	row := Row{Delete: e.Op == "DELETE", TS: e.TS, Epoch: epoch, Pos: e.Pos, Key: make([]any, len(t.Keys))}
	raws := make([]json.RawMessage, max(len(t.Keys), len(t.Columns)))
	keys := raws[:len(t.Keys)]
	if !fields(e.PK, func(name, value []byte) {
		for i, k := range t.Keys {
			if k == string(name) {
				keys[i] = value
			}
		}
	}) {
		all, err := decodeObject(e.PK)
		if err != nil {
			return Row{}, 0, fmt.Errorf("its key cannot be read: %w", err)
		}
		for i, k := range t.Keys {
			keys[i] = all[k]
		}
	}
	for i, k := range t.Keys {
		if keys[i] == nil {
			return Row{}, 0, fmt.Errorf("its key has no %s", k)
		}
		var err error
		if row.Key[i], err = convert(t.typeOf(k), keys[i]); err != nil || row.Key[i] == nil {
			return Row{}, 0, fmt.Errorf("its key column %s has no usable value", k)
		}
	}
	if row.Delete {
		return row, 0, nil
	}
	clear(raws)
	after := raws[:len(t.Columns)]
	if !fields(e.After, func(name, value []byte) {
		if i, ok := at[string(name)]; ok {
			after[i] = value
		}
	}) {
		clear(after)
		all, err := decodeObject(e.After)
		if err != nil || all == nil {
			return Row{}, 0, fmt.Errorf("its values cannot be read")
		}
		for name, value := range all {
			if i, ok := at[name]; ok {
				after[i] = value
			}
		}
	}
	row.Values = make([]any, len(t.Columns))
	var misfits map[string]json.RawMessage
	for i, c := range t.Columns {
		if c.Name == Misfits {
			continue
		}
		v, err := convert(c.Type, after[i])
		if err != nil {
			if misfits == nil {
				misfits = map[string]json.RawMessage{}
			}
			misfits[c.Name] = after[i]
			continue
		}
		row.Values[i] = v
	}
	if misfits != nil {
		for i, c := range t.Columns {
			if c.Name == Misfits {
				row.Values[i] = string(marshal(misfits))
			}
		}
	}
	return row, len(misfits), nil
}

func (t *Target) typeOf(column string) string {
	for _, c := range t.Columns {
		if c.Name == column {
			return c.Type
		}
	}
	return String
}

// ref is the table's name in rules and reports.
func (t *Target) ref() string { return strings.ToLower(t.Schema + "." + t.Name) }
