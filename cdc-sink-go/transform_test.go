package main

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/arrow-go/v18/arrow/memory"
)

// helper: input table with a few typed columns
func testInput(t *testing.T) ([]arrow.RecordBatch, *arrow.Schema) {
	sc := arrow.NewSchema([]arrow.Field{
		{Name: "id", Type: arrow.PrimitiveTypes.Int64},
		{Name: "name", Type: arrow.BinaryTypes.String, Nullable: true},
		{Name: "amount", Type: arrow.PrimitiveTypes.Float64, Nullable: true},
		{Name: "email", Type: arrow.BinaryTypes.String, Nullable: true},
		{Name: "ts", Type: arrow.FixedWidthTypes.Timestamp_us, Nullable: true},
		{Name: "doc", Type: arrow.BinaryTypes.String, Nullable: true},
		{Name: "tags", Type: arrow.BinaryTypes.String, Nullable: true},
	}, nil)
	b := array.NewRecordBuilder(memory.DefaultAllocator, sc)
	defer b.Release()
	b.Field(0).(*array.Int64Builder).AppendValues([]int64{1, 2, 3}, nil)
	b.Field(1).(*array.StringBuilder).AppendValues([]string{"  Alice  ", "bob", "CAROL"}, nil)
	b.Field(2).(*array.Float64Builder).AppendValues([]float64{10.5, 20, 0}, nil)
	b.Field(3).(*array.StringBuilder).AppendValues([]string{"alice@example.com", "bob@x.org", "nomail"}, nil)
	b.Field(4).(*array.TimestampBuilder).AppendValues([]arrow.Timestamp{1709633472000000, 1709633472000000 + 86400*1000000, 0}, nil)
	b.Field(5).(*array.StringBuilder).AppendValues([]string{`{"a":1,"b":"x","c":2.5}`, `{"a":2,"b":"y"}`, `{"a":3}`}, nil)
	b.Field(6).(*array.StringBuilder).AppendValues([]string{`["red","blue"]`, `[1,2,3]`, `null`}, nil)
	return []arrow.RecordBatch{b.NewRecordBatch()}, sc
}

func runSteps(t *testing.T, stepsJSON string) *TransformResult {
	t.Helper()
	tr, err := NewTransformer()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(tr.Close)
	steps, err := ParseSteps(stepsJSON)
	if err != nil {
		t.Fatal(err)
	}
	in, sc := testInput(t)
	res, err := tr.Run(context.Background(), in, sc, steps)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(res.Release)
	return res
}

// col returns column `name` of the (single) output batch as strings (NULL -> "<nil>")
func col(t *testing.T, res *TransformResult, name string) []string {
	t.Helper()
	var out []string
	idx := res.Schema.FieldIndices(name)
	if len(idx) == 0 {
		t.Fatalf("column %q missing; have %v", name, res.Schema.Fields())
	}
	for _, r := range res.Recs {
		a := r.Column(idx[0])
		for i := 0; i < a.Len(); i++ {
			if a.IsNull(i) {
				out = append(out, "<nil>")
			} else {
				out = append(out, strings.TrimSpace(a.ValueStr(i)))
			}
		}
	}
	return out
}

func eq(t *testing.T, got []string, want ...string) {
	t.Helper()
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("got %v want %v", got, want)
	}
}

func TestStepCast(t *testing.T) {
	r := runSteps(t, `[{"type":"cast","column":"amount","to_type":"long"},{"type":"cast","column":"id","to_type":"string","output_column":"id_s"}]`)
	eq(t, col(t, r, "amount"), "10", "20", "0") // 10.5 -> 10 (DuckDB rounds half to even: 10.5 -> 10)
	eq(t, col(t, r, "id_s"), "1", "2", "3")
	if r.Schema.Field(r.Schema.FieldIndices("amount")[0]).Type.ID() != arrow.INT64 {
		t.Fatal("amount not cast to BIGINT")
	}
}

func TestStepStringOps(t *testing.T) {
	r := runSteps(t, `[
	 {"type":"string_op","column":"name","op":"trim","output_column":"n_trim"},
	 {"type":"string_op","column":"name","operation":"upper","output_column":"n_up"},
	 {"type":"string_op","column":"name","op":"lower","output_column":"n_low"},
	 {"type":"string_op","column":"n_trim","op":"substring","params":{"start":1,"length":3},"output_column":"n_sub"},
	 {"type":"string_op","column":"n_trim","op":"replace","params":{"from":"o","to":"0"},"output_column":"n_rep"},
	 {"type":"string_op","column":"n_trim","op":"concat","params":{"suffix":"'!"},"output_column":"n_cat"},
	 {"type":"string_op","column":"n_trim","op":"lpad","params":{"length":6,"pad":"*"},"output_column":"n_lp"},
	 {"type":"string_op","column":"n_trim","op":"rpad","params":{"length":6,"pad":"-"},"output_column":"n_rp"},
	 {"type":"string_op","column":"name"}]`)
	eq(t, col(t, r, "n_trim"), "Alice", "bob", "CAROL")
	eq(t, col(t, r, "n_up"), "ALICE", "BOB", "CAROL")
	eq(t, col(t, r, "n_low"), "alice", "bob", "carol")
	eq(t, col(t, r, "n_sub"), "Ali", "bob", "CAR")
	eq(t, col(t, r, "n_rep"), "Alice", "b0b", "CAROL")
	eq(t, col(t, r, "n_cat"), "Alice'!", "bob'!", "CAROL'!")
	eq(t, col(t, r, "n_lp"), "*Alice", "***bob", "*CAROL")
	eq(t, col(t, r, "n_rp"), "Alice-", "bob---", "CAROL-")
	eq(t, col(t, r, "name"), "Alice", "bob", "CAROL") // in place, default op = trim
}

func TestStepMathOp(t *testing.T) {
	r := runSteps(t, `[{"type":"math_op","column":"amount","expression":"amount * 2 + id","output_column":"x2"},
	 {"type":"math_op","column":"amount","expression":"amount / 2","output_type":"double"},
	 {"type":"math_op","column":"id","expression":"id * 100","output_column":"id100","output_type":"long"}]`)
	eq(t, col(t, r, "x2"), "22", "42", "3")
	eq(t, col(t, r, "amount"), "5.25", "10", "0")
	eq(t, col(t, r, "id100"), "100", "200", "300")
}

func TestStepDateOp(t *testing.T) {
	r := runSteps(t, `[
	 {"type":"date_op","column":"ts","operation":"year"},
	 {"type":"date_op","column":"ts","operation":"month","output_column":"m"},
	 {"type":"date_op","column":"ts","operation":"day","output_column":"d"},
	 {"type":"date_op","column":"ts","operation":"hour","output_column":"h"},
	 {"type":"date_op","column":"ts","operation":"epoch","output_column":"e"},
	 {"type":"date_op","column":"ts","operation":"date_format","extra":{"format":"%Y/%m/%d"},"output_column":"f"},
	 {"type":"date_op","column":"ts","operation":"date_add","extra":{"value":3,"unit":"day"},"output_column":"plus3"},
	 {"type":"date_op","column":"ts","operation":"date_diff","extra":{"unit":"day","other":"ts"},"output_column":"diff"}]`)
	eq(t, col(t, r, "ts_year"), "2024", "2024", "1970")
	eq(t, col(t, r, "m"), "3", "3", "1")
	eq(t, col(t, r, "d"), "5", "6", "1")
	eq(t, col(t, r, "e"), "1709633472.0", "1709719872.0", "0.0") // DuckDB epoch() is a double, same as the python engine
	eq(t, col(t, r, "f"), "2024/03/05", "2024/03/06", "1970/01/01")
	eq(t, col(t, r, "diff"), "0", "0", "0")
	if got := col(t, r, "plus3")[0]; !strings.HasPrefix(got, "2024-03-08") {
		t.Fatalf("date_add: %s", got)
	}
}

func TestStepJSONExtractAndInline(t *testing.T) {
	r := runSteps(t, `[
	 {"type":"json_extract","column":"doc","json_path":"$.b","output_column":"b"},
	 {"type":"json_extract","column":"doc","path":"$.a","output_type":"long","output_column":"a_l"},
	 {"type":"json_extract","column":"doc","path":"$.c","output_type":"double","output_column":"c_d"},
	 {"type":"json_flatten_inline","column":"doc","json_schema":{"a":"int","b":"string","c":"double"},"output_columns":{"b":"bee"}}]`)
	eq(t, col(t, r, "b"), "x", "y", "<nil>")
	eq(t, col(t, r, "a_l"), "1", "2", "3")
	eq(t, col(t, r, "c_d"), "2.5", "<nil>", "<nil>")
	eq(t, col(t, r, "doc_a"), "1", "2", "3")
	eq(t, col(t, r, "bee"), "x", "y", "<nil>")
	eq(t, col(t, r, "doc_c"), "2.5", "<nil>", "<nil>")
	names := []string{}
	for _, f := range r.Schema.Fields() {
		names = append(names, f.Name)
	}
	// flatten_inline adds columns in json_schema order (a, b, c) after the earlier steps' columns
	joined := strings.Join(names, ",")
	if !strings.HasSuffix(joined, "doc_a,bee,doc_c") {
		t.Fatalf("column order: %s", joined)
	}
}

func TestStepMask(t *testing.T) {
	r := runSteps(t, `[
	 {"type":"mask","column":"email","strategy":"last4","output_column":"m_last4"},
	 {"type":"mask","column":"email","strategy":"first4","output_column":"m_first4"},
	 {"type":"mask","column":"email","strategy":"email","output_column":"m_email"},
	 {"type":"mask","column":"email","strategy":"hash","output_column":"m_hash"},
	 {"type":"mask","column":"name","strategy":"null","output_column":"m_null"},
	 {"type":"mask","column":"name","strategy":"unknown-strategy","output_column":"m_unknown"}]`)
	eq(t, col(t, r, "m_last4"), "*************.com", "*****.org", "**mail")
	eq(t, col(t, r, "m_first4"), "alic*************", "bob@*****", "noma**")
	eq(t, col(t, r, "m_email"), "a***@example.com", "b***@x.org", "******")
	h := col(t, r, "m_hash")
	if len(h[0]) != 64 || h[0] == h[1] {
		t.Fatalf("hash: %v", h)
	}
	eq(t, col(t, r, "m_null"), "<nil>", "<nil>", "<nil>")
	eq(t, col(t, r, "m_unknown"), "<nil>", "<nil>", "<nil>") // unknown strategy -> NULL (fail-closed, same as python)
}

func TestStepMaskInPlace(t *testing.T) {
	r := runSteps(t, `[{"type":"mask","column":"email","strategy":"email"}]`)
	eq(t, col(t, r, "email"), "a***@example.com", "b***@x.org", "******")
}

func TestStepExpression(t *testing.T) {
	r := runSteps(t, `[
	 {"type":"expression","expression":"CASE WHEN amount > 15 THEN 'big' ELSE 'small' END","output_column":"size"},
	 {"type":"expression","expression":"id * 2","output_column":"id2","output_type":"long"},
	 {"type":"expression","expression":"upper(name) || '-' || CAST(id AS VARCHAR)"}]`)
	eq(t, col(t, r, "size"), "small", "big", "small")
	eq(t, col(t, r, "id2"), "2", "4", "6")
	eq(t, col(t, r, "expr_result"), "ALICE  -1", "BOB-2", "CAROL-3") // helper trims outer whitespace
}

func TestStepFlattenChild(t *testing.T) {
	r := runSteps(t, `[{"type":"json_flatten_child","column":"tags","child_table":"order_tags","parent_pk":"id"}]`)
	if len(r.Children) != 1 || r.Children[0].Name != "order_tags" || r.Children[0].PKCol != "parent_id" {
		t.Fatalf("children: %+v", r.Children)
	}
	var pk, item []string
	for _, rec := range r.Children[0].Recs {
		for i := 0; i < int(rec.NumRows()); i++ {
			pk = append(pk, rec.Column(0).ValueStr(i))
			item = append(item, rec.Column(1).ValueStr(i))
		}
	}
	// row 3 has JSON null -> no child rows; elements are unquoted strings / numbers as text
	eq(t, pk, "1", "1", "2", "2", "2")
	eq(t, item, "red", "blue", "1", "2", "3")
	// the parent keeps all rows untouched
	eq(t, col(t, r, "id"), "1", "2", "3")
}

func TestStepErrorsNeverSilent(t *testing.T) {
	for name, js := range map[string]string{
		"unknown type": `[{"type":"nope"}]`,
		"udf":          `[{"type":"udf","function":"f"}]`,
		"bad sql":      `[{"type":"expression","expression":"no_such_fn(id)","output_column":"x"}]`,
		"missing col":  `[{"type":"mask","column":"does_not_exist"}]`,
	} {
		tr, _ := NewTransformer()
		steps, _ := ParseSteps(js)
		in, sc := testInput(t)
		if _, err := tr.Run(context.Background(), in, sc, steps); err == nil {
			t.Fatalf("%s: expected an error, got none", name)
		}
		tr.Close()
	}
}

func TestStepInjectionSafe(t *testing.T) {
	r := runSteps(t, `[{"type":"string_op","column":"name","op":"replace","params":{"from":"'; DROP TABLE staging; --","to":"x"},"output_column":"safe"},
	 {"type":"string_op","column":"name","op":"upper","output_column":"we ird\"col"}]`)
	eq(t, col(t, r, "id"), "1", "2", "3")
	eq(t, col(t, r, "we ird\"col"), "ALICE", "BOB", "CAROL")
}

func TestStepsPipelineOrder(t *testing.T) {
	// steps see earlier steps' output
	r := runSteps(t, `[{"type":"string_op","column":"name","op":"trim","output_column":"n"},
	 {"type":"string_op","column":"n","op":"upper","output_column":"n"},
	 {"type":"expression","expression":"n || '#' || CAST(id AS VARCHAR)","output_column":"tag"}]`)
	eq(t, col(t, r, "tag"), "ALICE#1", "BOB#2", "CAROL#3")
}
