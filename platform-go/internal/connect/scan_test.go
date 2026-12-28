package connect

import (
	"encoding/json"
	"math/rand/v2"
	"reflect"
	"strings"
	"testing"
)

// what fields sees, or nil when it leaves the object to encoding/json
func seen(raw string) map[string]json.RawMessage {
	out := map[string]json.RawMessage{}
	if !fields([]byte(raw), func(name, value []byte) { out[string(name)] = append(json.RawMessage{}, value...) }) {
		return nil
	}
	return out
}

func TestFieldsAreThoseOfJSON(t *testing.T) {
	for raw, plainly := range map[string]bool{`{}`: true, ` { } `: true, `{"a":1}`: true, "{\n \"a\" : [1, {\"b\":\"}\"}] ,\t\"c\":null}": true, `{"a":"\\"}`: true, `{"a":"\\\"","b":"{"}`: true,
		`{"a":{"a":2},"a":-1.5e3}`: true, `{"":true,"é":"ü"}`: true, `{"a\n":1}`: false, `null`: false, "{\"\xff\":1}": false} {
		got := seen(raw)
		if (got != nil) != plainly {
			t.Errorf("%q: %v", raw, got)
		}
		if want, err := decodeObject(json.RawMessage(raw)); got != nil && (err != nil || !reflect.DeepEqual(got, want)) {
			t.Errorf("%q: %q, wanted %q %v", raw, got, want, err)
		}
	}
	pieces := []string{`{`, `}`, `[`, `]`, `"`, `\`, `\\`, `\"`, `,`, `:`, ` `, `"a"`, `"b":`, `1`, `-2.5`, `null`, `true`, `"x{y"`, `é`, "\xff", `"c":{"d":[1,"]"]}`}
	valid := 0
	for range 400_000 {
		var b strings.Builder
		b.WriteString(`{"k":`)
		for range rand.IntN(9) {
			b.WriteString(pieces[rand.IntN(len(pieces))])
		}
		b.WriteByte('}')
		raw := b.String()
		got := seen(raw) // also of wrong text: it must end, and not read too far
		want, err := decodeObject(json.RawMessage(raw))
		if err != nil {
			continue
		}
		if valid++; got != nil && !reflect.DeepEqual(got, want) {
			t.Fatalf("%q: %q, wanted %q", raw, got, want)
		}
	}
	if valid < 1000 {
		t.Error("only", valid, "were valid")
	}
}

func TestValuesOfRows(t *testing.T) {
	target := &Target{Schema: "s", Name: "t", Keys: []string{"id", "part"}, Columns: []Column{{Name: "id", Type: Long}, {Name: "part", Type: String}, {Name: "text", Type: String}, {Name: "n", Type: Int}, {Name: "deep", Type: Struct}, {Name: Misfits, Type: String}}}
	for _, one := range []struct {
		pk, after string
		values    []any
		misfits   int
		wrong     string
	}{
		{`{"part":"a","id":7}`, `{"id":7,"part":"a","text":"q\"\u00e9\n","n":3,"deep":{"x":[1,2]},"extra":1}`, []any{int64(7), "a", "q\"é\n", int64(3), json.RawMessage(`{"x":[1,2]}`), nil}, 0, ""},
		{`{"part":"\u0061","id":7}`, "{\"te\\u0078t\":\"x\\ud800y\xff\",\"n\":\"4\"}", []any{nil, nil, "x\ufffdy\ufffd", int64(4), nil, nil}, 0, ""},
		{`{"part":"a","id":7}`, `{"n":3000000000,"text":{"a": 1}}`, []any{nil, nil, `{"a": 1}`, nil, nil, `{"n":3000000000}`}, 1, ""},
		{`{"id":7}`, `{}`, nil, 0, "its key has no part"},
		{`{"id":null,"part":"a"}`, `{}`, nil, 0, "its key column id has no usable value"},
		{`{"id":7,"part":"a"}`, `null`, nil, 0, "its values cannot be read"},
		{`[]`, `{}`, nil, 0, "its key cannot be read"},
	} {
		row, misfits, err := rowOf(target, 1, &contractEvent{Op: "INSERT", PK: json.RawMessage(one.pk), After: json.RawMessage(one.after)})
		if one.wrong != "" {
			if err == nil || !strings.HasPrefix(err.Error(), one.wrong) {
				t.Errorf("%s %s: %v", one.pk, one.after, err)
			}
			continue
		}
		if err != nil || misfits != one.misfits || !reflect.DeepEqual(row.Values, one.values) || !reflect.DeepEqual(row.Key, []any{int64(7), "a"}) {
			t.Errorf("%s %s: %#v %d %v", one.pk, one.after, row, misfits, err)
		}
		if keyText(row.Key) != string(marshal(row.Key)) {
			t.Error(keyText(row.Key))
		}
	}
	if got := keyText([]any{int64(-5)}); got != string(marshal([]any{int64(-5)})) {
		t.Error(got)
	}
}
