package steps

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"
)

var errJSON = errors.New("the text is not JSON")

// pythonJSON writes a nested value as the text that Python makes of it (orjson).
func pythonJSON(raw json.RawMessage) (any, error) { return rewrite(raw, 16) }

// rewrite writes JSON without spaces. Keys keep their order. Numbers with a fraction are written
// with the shortest digits, and with an exponent when more than wide digits come before the point.
func rewrite(raw []byte, wide int) (string, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var out bytes.Buffer
	if err := copyValue(dec, &out, wide); err != nil {
		return "", errJSON
	}
	if _, err := dec.Token(); err == nil {
		return "", errJSON
	}
	return out.String(), nil
}

func copyValue(dec *json.Decoder, out *bytes.Buffer, wide int) error {
	tok, err := dec.Token()
	if err != nil {
		return err
	}
	switch v := tok.(type) {
	case nil:
		out.WriteString("null")
	case bool:
		out.WriteString(strconv.FormatBool(v))
	case json.Number:
		s, err := numberText(v.String(), wide)
		if err != nil {
			return err
		}
		out.WriteString(s)
	case string:
		quote(out, v)
	case json.Delim:
		out.WriteByte(byte(v))
		for n := 0; dec.More(); n++ {
			if n > 0 {
				out.WriteByte(',')
			}
			if v == '{' {
				key, err := dec.Token()
				if err != nil {
					return err
				}
				quote(out, key.(string))
				out.WriteByte(':')
			}
			if err := copyValue(dec, out, wide); err != nil {
				return err
			}
		}
		end, err := dec.Token()
		if err != nil {
			return err
		}
		out.WriteByte(byte(end.(json.Delim)))
	}
	return nil
}

func numberText(s string, wide int) (string, error) {
	if !strings.ContainsAny(s, ".eE") {
		if s == "-0" {
			return "", errors.New("minus zero")
		}
		if _, err := strconv.ParseUint(strings.TrimPrefix(s, "-"), 10, 63); err != nil {
			return "", errors.New("too large")
		}
		return s, nil
	}
	f, err := strconv.ParseFloat(s, 64)
	if err != nil {
		return "", err
	}
	if f == 0 {
		if math.Signbit(f) {
			return "-0.0", nil
		}
		return "0.0", nil
	}
	e := strconv.FormatFloat(f, 'e', -1, 64)
	digits, exp, _ := strings.Cut(e, "e")
	if x, _ := strconv.Atoi(exp); x < -5 || x >= wide {
		return digits + "e" + strconv.Itoa(x), nil
	}
	s = strconv.FormatFloat(f, 'f', -1, 64)
	if !strings.Contains(s, ".") {
		s += ".0"
	}
	return s, nil
}

func quote(out *bytes.Buffer, s string) {
	out.WriteByte('"')
	for _, r := range s {
		switch r {
		case '"', '\\':
			out.WriteByte('\\')
			out.WriteRune(r)
		case '\n':
			out.WriteString(`\n`)
		case '\r':
			out.WriteString(`\r`)
		case '\t':
			out.WriteString(`\t`)
		case '\b':
			out.WriteString(`\b`)
		case '\f':
			out.WriteString(`\f`)
		default:
			if r < 0x20 {
				fmt.Fprintf(out, `\u%04x`, r)
			} else {
				out.WriteRune(r)
			}
		}
	}
	out.WriteByte('"')
}

var (
	pathPart  = regexp.MustCompile(`^(?:\.([A-Za-z_][A-Za-z0-9_]*)|\."([^"\\*]+)"|\[(\d{1,9})\])`)
	plainName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
)

type hop struct {
	key   string
	place int // in a list; -1 for a key
}

func readPath(path string) ([]hop, error) {
	rest, ok := strings.CutPrefix(path, "$")
	if !ok {
		return nil, fmt.Errorf("the path %q must start with $", path)
	}
	var out []hop
	for rest != "" {
		m := pathPart.FindStringSubmatch(rest)
		if m == nil {
			return nil, fmt.Errorf("the path %q has a part that is not supported. Use $.name, $.\"name\" and $[0]", path)
		}
		rest = rest[len(m[0]):]
		if m[3] != "" {
			n, _ := strconv.Atoi(m[3])
			out = append(out, hop{place: n})
		} else {
			out = append(out, hop{key: m[1] + m[2], place: -1})
		}
	}
	return out, nil
}

// follow returns the JSON at a path, or nil when there is none.
func follow(doc string, path []hop) (json.RawMessage, error) {
	if !utf8.ValidString(doc) || !json.Valid([]byte(doc)) {
		return nil, errJSON
	}
	at := json.RawMessage(strings.TrimSpace(doc))
	for _, h := range path {
		if h.place >= 0 {
			var list []json.RawMessage
			if at[0] != '[' || json.Unmarshal(at, &list) != nil || h.place >= len(list) {
				return nil, nil
			}
			at = list[h.place]
			continue
		}
		if at[0] != '{' {
			return nil, nil
		}
		next, err := member(at, h.key)
		if err != nil || next == nil {
			return nil, err
		}
		at = next
	}
	return at, nil
}

// member returns the first field with this name, as DuckDB does. json.Unmarshal would take the last.
func member(object json.RawMessage, key string) (json.RawMessage, error) {
	dec := json.NewDecoder(bytes.NewReader(object))
	if _, err := dec.Token(); err != nil {
		return nil, errJSON
	}
	for dec.More() {
		name, err := dec.Token()
		if err != nil {
			return nil, errJSON
		}
		var v json.RawMessage
		if err := dec.Decode(&v); err != nil {
			return nil, errJSON
		}
		if name == key {
			return v, nil
		}
	}
	return nil, nil
}

// extract is one column that is filled from a JSON column.
func extract(t *table, col, path, out string, to kind) (func([]any) error, error) {
	at, err := t.find(col)
	if err != nil {
		return nil, err
	}
	if !t.types[at].isText() {
		return nil, fmt.Errorf("it needs JSON text, and the column is %s", t.types[at])
	}
	hops, err := readPath(path)
	if err != nil {
		return nil, err
	}
	conv, err := caster(kind{id: text}, to)
	if err != nil {
		return nil, err
	}
	return t.assign(out, to, to, func(row []any) (any, error) {
		if row[at] == nil {
			return nil, nil
		}
		raw, err := follow(row[at].(string), hops)
		if err != nil || raw == nil || string(raw) == "null" {
			return nil, err
		}
		if raw[0] == '"' {
			var s string
			if err := json.Unmarshal(raw, &s); err != nil {
				return nil, errJSON
			}
			return conv(s)
		}
		if to.id != text && (raw[0] == '{' || raw[0] == '[') {
			return nil, fmt.Errorf("a nested value is not a %s", to)
		}
		if to.isNumber() || to.id == float || to.id == boolean {
			isTrue, isBool := raw[0] == 't', raw[0] == 't' || raw[0] == 'f'
			if isBool && to.id != boolean { // DuckDB reads true as 1
				n := int64(0)
				if isTrue {
					n = 1
				}
				return number(to, n), nil
			}
			if !isBool && to.id == boolean {
				f, err := strconv.ParseFloat(string(raw), 64)
				if err != nil {
					return nil, errRange
				}
				return f != 0, nil
			}
		}
		s, err := rewrite(raw, 21)
		if err != nil {
			return nil, err
		}
		if to.id == date || to.id == timestamp {
			return nil, fmt.Errorf("the JSON value is not a %s", to)
		}
		return conv(s)
	})
}

func extractStep(t *table, s step) ([]func([]any) error, error) {
	col, path, other, as := "", "", "$.value", "string"
	if err := s.texts(map[string]*string{"column": &col, "json_path": &path, "path": &other, "output_type": &as}); err != nil {
		return nil, err
	}
	if path == "" {
		path = other
	}
	out, err := s.text("output_column", col+"_extracted")
	if err != nil {
		return nil, err
	}
	to, err := kindNamed(as)
	if err != nil {
		return nil, err
	}
	return one(extract(t, col, path, out, to))
}

func inlineStep(t *table, s step) ([]func([]any) error, error) {
	col, err := s.text("column", "")
	if err != nil {
		return nil, err
	}
	var renames map[string]string
	if s.has("output_columns") {
		if err := json.Unmarshal(s.fields["output_columns"], &renames); err != nil {
			return nil, errors.New("output_columns must be an object of names")
		}
	}
	if !s.has("json_schema") {
		return nil, nil
	}
	dec := json.NewDecoder(bytes.NewReader(s.fields["json_schema"])) // in the order they were written
	if tok, err := dec.Token(); err != nil || tok != json.Delim('{') {
		return nil, errors.New("json_schema must be an object of names and types")
	}
	var ops []func([]any) error
	for dec.More() {
		var as string
		name, err := dec.Token()
		if err == nil {
			err = dec.Decode(&as)
		}
		if err != nil {
			return nil, errors.New("json_schema must be an object of names and types")
		}
		field := name.(string)
		if !plainName.MatchString(field) {
			return nil, fmt.Errorf("the field %q can only be read with a json_extract step", field)
		}
		to, err := kindNamed(as)
		if err != nil {
			return nil, err
		}
		out, ok := renames[field]
		if !ok {
			out = col + "_" + field
		}
		do, err := extract(t, col, "$."+field, out, to)
		if err != nil {
			return nil, err
		}
		ops = append(ops, do)
	}
	return ops, nil
}
