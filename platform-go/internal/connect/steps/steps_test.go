package steps

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"
)

type golden struct {
	Letters map[string][][2]rune
	Spaces  []rune
	Cases   []struct {
		Columns []struct {
			Name, Type       string
			Precision, Scale *int
		}
		Steps   []json.RawMessage
		Rows    [][]json.RawMessage
		Refused bool
		Names   []string
		Types   []string
		Out     [][]any // nil for a row that Python refuses
	}
}

func readGolden(t *testing.T) golden {
	t.Helper()
	f, err := os.Open("testdata/python.json")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	var g golden
	dec := json.NewDecoder(f)
	dec.UseNumber()
	if err := dec.Decode(&g); err != nil {
		t.Fatal(err)
	}
	return g
}

// given turns a value of the test file into what connect puts in a row.
func given(kind string, raw json.RawMessage) any {
	if string(raw) == "null" {
		return nil
	}
	if kind == "struct" {
		return raw
	}
	var v any
	_ = json.Unmarshal(raw, &v)
	switch kind {
	case "int", "long":
		n, _ := strconv.ParseInt(string(raw), 10, 64)
		return n
	case "date", "timestamp", "timestamptz":
		for _, layout := range []string{"2006-01-02", "2006-01-02T15:04:05.999999", "2006-01-02 15:04:05", time.RFC3339Nano} {
			if x, err := time.Parse(layout, v.(string)); err == nil {
				return x.UTC()
			}
		}
	case "binary":
		b, _ := base64.StdEncoding.DecodeString(v.(string))
		return b
	}
	return v
}

// shown writes a value like testdata/make.py does.
func shown(kind string, v any) string {
	switch x := v.(type) {
	case nil:
		return "NULL"
	case float64:
		if kind == "float" {
			x = float64(float32(x))
		}
		return "float " + strconv.FormatFloat(x, 'g', -1, 64)
	case time.Time:
		if kind == "date" {
			return x.Format("2006-01-02")
		}
		s := x.Format("2006-01-02 15:04:05.000000")
		return strings.TrimSuffix(s, ".000000")
	}
	return fmt.Sprint(v)
}

func wanted(kind string, v any) string {
	if v == nil {
		return "NULL"
	}
	if s := fmt.Sprint(v); kind == "float" || kind == "double" {
		f, _ := strconv.ParseFloat(s, 64)
		return "float " + strconv.FormatFloat(f, 'g', -1, 64)
	}
	return fmt.Sprint(v)
}

// arrow is the type Python reports for a column type.
var arrow = map[string]string{"boolean": "bool", "int": "int32", "long": "int64", "float": "float", "double": "double", "date": "date32[day]",
	"time": "time64[us]", "timestamp": "timestamp[us]", "timestamptz": "timestamp[us, tz=UTC]", "string": "string", "struct": "string"}

// Texts that DuckDB takes for a time and connect refuses: endless ones, and names of zones other than UTC.
var odd = regexp.MustCompile(`(?i)inf|[a-z]{3}"$`)
var offset = regexp.MustCompile(`[+-]\d\d(:\d\d)?"$`)

func TestSameAsPython(t *testing.T) {
	compared, both, stricter, wrong := 0, 0, 0, 0
	fail := func(format string, a ...any) {
		if wrong++; wrong <= 60 {
			t.Errorf(format, a...)
		}
	}
	for _, c := range readGolden(t).Cases {
		var cols []Column
		for _, k := range c.Columns {
			cols = append(cols, Column{Name: k.Name, Type: k.Type, Precision: k.Precision, Scale: k.Scale, Nullable: true})
		}
		about, _ := json.Marshal(c.Steps)
		// A cast that a person writes drops the offset of a text since DuckDB 1.1. Here it still becomes UTC, as in the cast step.
		castsText := strings.Contains(string(about), "CAST(s AS TIMESTAMP)")
		python := 0
		for _, o := range c.Out {
			for i, v := range o { // a row of NULL also passes casts that do not exist
				if v != nil && (len(o) == len(c.Columns) || i >= len(c.Columns)) {
					python++
				}
			}
		}
		plan, err := Compile(c.Steps, cols, nil, "_cdc_misfits")
		if err != nil {
			if strings.Contains(string(about), "100000000000000000000") {
				stricter++ // a number that needs 128 bits
			} else if !c.Refused && python > 0 {
				fail("%s: refused, but Python runs it: %v", about, err)
			}
			continue
		}
		if c.Refused {
			fail("%s: was not refused", about)
		}
		out := plan.Columns()
		if python > 0 {
			for i, o := range out {
				want := arrow[o.Type]
				if o.Type == "decimal" {
					want = fmt.Sprintf("decimal128(%d, %d)", *o.Precision, *o.Scale)
				}
				if i >= len(c.Names) || c.Names[i] != o.Name || strings.ReplaceAll(c.Types[i], "Etc/UTC", "UTC") != want {
					fail("%s: column %d is %s %s, Python has %v %v", about, i, o.Name, want, c.Names, c.Types)
				}
			}
		}
		for n, raw := range c.Rows {
			row := make([]any, len(raw))
			for i := range raw {
				row[i] = given(cols[i].Type, raw[i])
			}
			got, err := plan.Run(row)
			if c.Out[n] == nil {
				if both++; err == nil {
					fail("%s on %s: Python refuses it, here it gives %v", about, raw, got)
				}
				continue
			}
			// DuckDB turns i + 1 > 3 into i > 2, and so does not see that i + 1 is too large.
			if err != nil && (outside(c.Out[n]) || strings.Contains(string(about), `i + 1 \u003e 3`)) {
				stricter++
				continue
			}
			if err != nil && odd.MatchString(string(raw[0])) {
				stricter++
				continue
			}
			if err != nil {
				fail("%s on %s: %v, Python gives %v", about, raw, err, c.Out[n])
				continue
			}
			for i, o := range out {
				if i < len(raw) && !plan.written[o.Name] {
					continue // goes on unchanged
				}
				compared++
				if castsText && offset.MatchString(string(raw[0])) {
					continue
				}
				if a, b := shown(o.Type, got[i]), wanted(o.Type, c.Out[n][i]); a != b {
					fail("%s on %s: %s is %q, Python gives %q", about, raw, o.Name, a, b)
				}
			}
		}
	}
	t.Logf("%d values are the same, %d rows are refused by both, %d only here, %d differences", compared, both, stricter, wrong)
	if compared < 5000 {
		t.Fatal("the test file is not complete")
	}
}

func TestEveryLetter(t *testing.T) {
	g := readGolden(t)
	for name, f := range map[string]func(string) string{"upper": upper, "lower": lower} {
		want := map[rune]rune{}
		for _, pair := range g.Letters[name] {
			want[pair[0]] = pair[1]
		}
		got := map[rune]rune{}
		for r := rune(1); r < 0x110000; r++ {
			if r >= 0xD800 && r <= 0xDFFF {
				continue
			}
			if to := []rune(f(string(r)))[0]; to != r {
				got[r] = to
			}
		}
		if !maps.Equal(got, want) {
			diff := map[rune]rune{}
			for r := rune(1); r < 0x110000; r++ {
				a, b := got[r], want[r]
				if a != b {
					if b == 0 {
						b = r
					}
					diff[r] = b
				}
			}
			t.Errorf("%s differs for %d letters", name, len(diff))
			if path := os.Getenv("LETTERS"); path != "" {
				raw, _ := json.Marshal(diff)
				_ = os.WriteFile(path+name, raw, 0o600)
			}
		}
	}
	spaces := map[rune]bool{}
	for _, r := range g.Spaces {
		spaces[r] = true
	}
	for r := rune(1); r < 0x110000; r++ {
		if isSpace(r) != spaces[r] {
			t.Errorf("%U: a space here %v, in Python %v", r, isSpace(r), spaces[r])
		}
	}
}

// outside says whether Python gives a value that is refused here on purpose: a date before the year 1
// or after 9999, an infinite date, or NaN with a sign.
func outside(row []any) bool {
	for _, v := range row {
		s, _ := v.(string)
		if strings.Contains(s, "(BC)") || s == "infinity" || s == "-nan" || strings.HasPrefix(s, "10000-") {
			return true
		}
	}
	return false
}

func compile(t *testing.T, step string) (*Plan, error) {
	t.Helper()
	return Compile([]json.RawMessage{json.RawMessage(step)}, []Column{{Name: "id", Type: "long"}, {Name: "mail", Type: "string"},
		{Name: "raw", Type: "binary"}, {Name: "odd", Type: "uuid"}, {Name: "at", Type: "time"}, {Name: "_cdc_misfits", Type: "string"}},
		[]string{"id"}, "_cdc_misfits")
}

func TestRefusedByName(t *testing.T) {
	for step, part := range map[string]string{
		`{"type":"filter","column":"mail"}`:                                      "filter",
		`{"type":"rename","column":"mail"}`:                                      "rename",
		`{"type":"udf","column":"mail"}`:                                         "udf",
		`{"type":"json_flatten_child","column":"mail"}`:                          "json_flatten_child",
		`{"type":"mask","column":"id","strategy":"redact"}`:                      "mask on id",
		`{"type":"mask","column":"nobody","strategy":"redact"}`:                  "nobody",
		`{"type":"cast","column":"mail","to_type":"number"}`:                     "number",
		`{"type":"string_op","column":"mail","operation":"reverse"}`:             "reverse",
		`{"type":"cast","column":"odd","to_type":"long"}`:                        "odd",
		`{"type":"string_op","column":"_cdc_misfits","operation":"upper"}`:       "_cdc_misfits",
		`{"type":"expression","expression":"read_csv('x')","output_column":"o"}`: "read_csv",
		`{"type":"expression","expression":"_cdc_misfits","output_column":"o"}`:  "_cdc_misfits",
		`{"type":"expression","expression":"mail; DROP x","output_column":"o"}`:  "expression",
		`{"column":"mail"}`: "transform step 1",
		`[]`:                "transform step 1",
	} {
		if _, err := compile(t, step); err == nil || !strings.Contains(err.Error(), part) || !strings.Contains(err.Error(), "transform step 1") {
			t.Errorf("%s: got %v", step, err)
		}
	}
}

func TestMisfitsAndOtherColumns(t *testing.T) {
	p, err := compile(t, `{"type":"mask","column":"mail","strategy":"redact"}`)
	if err != nil {
		t.Fatal(err)
	}
	in := []any{int64(1), nil, []byte{1, 2}, "as it came", "10:00:00", `{"mail":"secret","at":"25:00"}`}
	out, err := p.Run(in)
	if err != nil {
		t.Fatal(err)
	}
	if s := fmt.Sprint(out[5]); strings.Contains(s, "secret") || !strings.Contains(s, "25:00") {
		t.Errorf("misfits are %s", s)
	}
	if fmt.Sprint(out[2], out[3], out[4]) != fmt.Sprint(in[2], in[3], in[4]) || !strings.Contains(fmt.Sprint(in[5]), "secret") {
		t.Errorf("other columns changed: %v", out)
	}
	if in[5] = `{"mail":"secret"}`; true {
		if out, err = p.Run(in); err != nil || strings.Contains(fmt.Sprint(out[5]), "secret") {
			t.Errorf("got %v, %v", out, err)
		}
	}
	if _, err = p.Run([]any{int64(1)}); err == nil {
		t.Error("a short row was accepted")
	}
}
