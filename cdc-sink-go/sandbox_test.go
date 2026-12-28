package main

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/arrow-go/v18/arrow/memory"
)

const canary = "CANARY-77"

// The control plane and the PostgreSQL writer pass the same cases.
func TestStepExpressions(t *testing.T) {
	raw, err := os.ReadFile("../tests/data/step_expressions.json")
	if err != nil {
		t.Fatal(err)
	}
	var cases struct{ Allowed, Refused []string }
	if err := json.Unmarshal(raw, &cases); err != nil {
		t.Fatal(err)
	}
	if len(cases.Allowed) < 100 || len(cases.Refused) < 60 {
		t.Fatal("cases are missing")
	}
	tr, err := NewTransformer()
	if err != nil {
		t.Fatal(err)
	}
	defer tr.Close()
	for _, x := range cases.Allowed {
		if err := tr.checkExpression(t.Context(), x); err != nil {
			t.Errorf("%s is refused: %v", x, err)
		}
	}
	for _, x := range cases.Refused {
		if tr.checkExpression(t.Context(), x) == nil {
			t.Errorf("%s is not refused", truncate(x, 100))
		}
	}
}

func oneRow(t *testing.T) (*arrow.Schema, arrow.RecordBatch) {
	sc := arrow.NewSchema([]arrow.Field{{Name: "id", Type: arrow.PrimitiveTypes.Int64}, {Name: "mail", Type: arrow.BinaryTypes.String}}, nil)
	b := array.NewRecordBuilder(memory.DefaultAllocator, sc)
	defer b.Release()
	b.Field(0).(*array.Int64Builder).Append(1)
	b.Field(1).(*array.StringBuilder).Append("a@x.test")
	return sc, b.NewRecordBatch()
}

// Every kind of step gets the attack in every field that takes a text.
func TestStepsReadNoFiles(t *testing.T) {
	file := filepath.Join(t.TempDir(), "a.csv")
	if err := os.WriteFile(file, []byte(canary+",b\n1,2\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(filepath.Dir(file), "out.csv")
	attacks := []string{
		"(SELECT content FROM read_text('" + file + "'))",
		"(SELECT CAST(Columns AS VARCHAR) FROM sniff_csv('" + file + "'))",
		"1); COPY (SELECT 1) TO '" + out + "'; SELECT (1",
		"mail') || (SELECT content FROM read_text('" + file + "')) || ('",
		`x" || (SELECT content FROM read_text('` + file + `')) || "`,
	}
	steps := []string{
		`{"type":"expression","expression":%q,"output_column":"z"}`, `{"type":"math_op","column":"mail","expression":%q,"output_type":"string","output_column":"z"}`,
		`{"type":"math_op","column":%q,"output_type":"string","output_column":"z"}`, `{"type":"cast","column":%q,"to_type":"string","output_column":"z"}`,
		`{"type":"cast","column":"mail","to_type":%q,"output_column":"z"}`, `{"type":"cast","column":"mail","to_type":"string","output_column":%q}`,
		`{"type":"string_op","column":"mail","op":"replace","params":{"from":%q},"output_column":"z"}`, `{"type":"date_op","column":"mail","operation":"date_add","extra":{"unit":%q},"output_column":"z"}`,
		`{"type":"date_op","column":"mail","operation":"date_format","extra":{"format":%q},"output_column":"z"}`, `{"type":"date_op","column":"mail","operation":"date_diff","extra":{"other":%q},"output_column":"z"}`,
		`{"type":"json_extract","column":"mail","path":%q,"output_column":"z"}`, `{"type":"json_flatten_inline","column":"mail","json_schema":{%q:"string"}}`,
		`{"type":"json_flatten_child","column":"mail","parent_pk":%q}`, `{"type":"mask","column":%q,"output_column":"z"}`, `{"type":"mask","column":"mail","strategy":"last4","output_column":%q}`,
	}
	sc, rec := oneRow(t)
	defer rec.Release()
	for _, form := range steps {
		for _, attack := range attacks {
			quoted, _ := json.Marshal(attack)
			steps, err := ParseSteps("[" + strings.Replace(form, "%q", string(quoted), 1) + "]")
			if err != nil {
				t.Fatal(err)
			}
			tr, err := NewTransformer()
			if err != nil {
				t.Fatal(err)
			}
			res, err := tr.Run(t.Context(), []arrow.RecordBatch{rec}, sc, steps)
			if err == nil {
				for _, r := range res.Recs {
					for i := range r.Columns() {
						if strings.Contains(r.Column(i).ValueStr(0), canary) {
							t.Errorf("a file was read by %s", form)
						}
					}
				}
				res.Release()
			}
			tr.Close()
			if _, err := os.Stat(out); err == nil {
				t.Fatalf("a file was written by %s", form)
			}
		}
	}
}

// Without the check of the expression, the engine itself must refuse.
func TestEngineIsLocked(t *testing.T) {
	file := filepath.Join(t.TempDir(), "a.csv")
	if err := os.WriteFile(file, []byte("a\n1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for name, open := range map[string]transformerFn{"writer": NewTransformer, "preview": previewTransformer} {
		tr, err := open()
		if err != nil {
			t.Fatal(err)
		}
		for _, q := range []string{"SELECT * FROM read_text('" + file + "')", "SELECT * FROM sniff_csv('" + file + "')", "SELECT * FROM glob('" + file + "')", "SELECT * FROM '" + file + "'",
			"SELECT * FROM read_blob('" + file + "')", "ATTACH '" + file + ".db'", "COPY (SELECT 1) TO '" + file + "'", "INSTALL httpfs", "LOAD httpfs",
			"SET enable_external_access=true", "SET lock_configuration=false", "SET memory_limit='90GB'", "SELECT getenv('HOME')"} {
			if _, recs, err := tr.query(t.Context(), q); err == nil {
				releaseAll(recs)
				t.Errorf("%s: %s works", name, strings.ReplaceAll(q, file, "FILE"))
			}
		}
		tr.Close()
	}
}

// A run gets an engine of its own, which is gone afterwards.
func TestRunsShareNothing(t *testing.T) {
	ctx := context.Background()
	w := &Writer{schemas: &schemas{byID: map[int64][]SourceColumn{1: {{Name: "id", Type: "long"}, {Name: "mail", Type: "string"}}}}, srcSch: map[string]*arrow.Schema{}}
	steps, _ := ParseSteps(`[{"type":"mask","column":"mail","strategy":"hash"}]`)
	row := `{"id":1,"mail":"a@x.test"}`
	var opened []*Transformer
	for range 2 {
		tb := &TableBatch{Schema: "s", Table: "t", PrimaryKeys: []string{"id"}, SchemaID: 1, Raws: []string{row}}
		res, err := w.transform(ctx, tb, []Event{{Op: 'I', End: int32(len(row))}}, steps, func() (*Transformer, error) {
			tr, err := NewTransformer()
			opened = append(opened, tr)
			return tr, err
		}, nil)
		if err != nil {
			t.Fatal(err)
		}
		if got := res.Recs[0].Column(1).ValueStr(0); len(got) != 64 {
			t.Errorf("the mask is not applied: %d signs", len(got))
		}
		res.Release()
	}
	if len(opened) != 2 || opened[0] == opened[1] {
		t.Fatalf("%d engines for 2 runs", len(opened))
	}
	for _, tr := range opened {
		if tr.run(ctx, "SELECT 1") == nil {
			t.Error("the engine of a run is still open")
		}
	}
}

func BenchmarkNewTransformer(b *testing.B) {
	began := time.Now()
	for range b.N {
		tr, err := NewTransformer()
		if err != nil {
			b.Fatal(err)
		}
		tr.Close()
	}
	b.ReportMetric(float64(time.Since(began).Microseconds())/float64(b.N), "µs/run")
}
