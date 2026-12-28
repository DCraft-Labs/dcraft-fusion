package main

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/arrow-go/v18/arrow/memory"
)

// The PostgreSQL writer and the connect service are tested with the same file: a step gives the same everywhere.
const recordedResults = "../platform-go/internal/connect/steps/testdata/python.json"

type recordedCase struct {
	Columns []struct {
		Name, Type       string
		Precision, Scale int32
	}
	Steps   json.RawMessage
	Rows    [][]json.RawMessage
	Refused bool
	Names   []string
	Out     [][]json.RawMessage
}

func TestSameResultsAsPython(t *testing.T) {
	raw, err := os.ReadFile(recordedResults)
	if err != nil {
		t.Skip("only this folder is here")
	}
	var file struct{ Cases []recordedCase }
	if err := json.Unmarshal(raw, &file); err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var wg sync.WaitGroup
	compared := 0
	next := make(chan recordedCase)
	for range max(1, min(4, runtime.NumCPU()/2)) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for c := range next {
				n, different := c.compare()
				mu.Lock()
				compared += n
				if different != "" {
					t.Errorf("%s: %s", c.Steps, different)
				}
				mu.Unlock()
			}
		}()
	}
	for _, c := range file.Cases {
		if !c.Refused { // some of them, like now(), give something else each time
			next <- c
		}
	}
	close(next)
	wg.Wait()
	if compared < 10000 {
		t.Fatalf("only %d values were compared", compared)
	}
}

// compare runs the rows that Python takes, all at once.
func (c recordedCase) compare() (compared int, different string) {
	var want [][]json.RawMessage
	texts := make([][]string, len(c.Columns))
	for i, row := range c.Rows {
		if c.Out[i] == nil {
			continue
		}
		want = append(want, c.Out[i])
		for j, v := range row {
			texts[j] = append(texts[j], recordedInput(c.Columns[j].Type, v))
		}
	}
	if len(want) == 0 {
		return 0, ""
	}
	fields, cols := make([]arrow.Field, len(c.Columns)), make([]arrow.Array, len(c.Columns))
	for i, col := range c.Columns {
		var kind arrow.DataType = arrow.BinaryTypes.String
		switch col.Type {
		case "boolean":
			kind = arrow.FixedWidthTypes.Boolean
		case "int":
			kind = arrow.PrimitiveTypes.Int32
		case "long":
			kind = arrow.PrimitiveTypes.Int64
		case "float":
			kind = arrow.PrimitiveTypes.Float32
		case "double":
			kind = arrow.PrimitiveTypes.Float64
		case "date":
			kind = arrow.FixedWidthTypes.Date32
		case "time":
			kind = arrow.FixedWidthTypes.Time64us
		case "timestamp":
			kind = &arrow.TimestampType{Unit: arrow.Microsecond}
		case "timestamptz":
			kind = &arrow.TimestampType{Unit: arrow.Microsecond, TimeZone: "UTC"}
		case "decimal":
			kind = &arrow.Decimal128Type{Precision: col.Precision, Scale: col.Scale}
		}
		var err error
		if cols[i], _, err = array.FromJSON(memory.DefaultAllocator, kind, strings.NewReader("["+strings.Join(texts[i], ",")+"]"), array.WithUseNumber()); err != nil {
			return 0, "the rows cannot be read: " + err.Error()
		}
		fields[i] = arrow.Field{Name: col.Name, Type: kind, Nullable: true}
	}
	steps, err := ParseSteps(string(c.Steps))
	if err != nil {
		return 0, err.Error()
	}
	tr, err := newTransformer(1, "300MB")
	if err != nil {
		return 0, err.Error()
	}
	defer tr.Close()
	schema := arrow.NewSchema(fields, nil)
	res, err := tr.Run(context.Background(), []arrow.RecordBatch{array.NewRecordBatch(schema, cols, int64(len(want)))}, schema, steps)
	if err != nil {
		return 0, err.Error()
	}
	defer res.Release()
	for i, f := range res.Schema.Fields() {
		if f.Name != c.Names[i] {
			return compared, fmt.Sprintf("column %d is %s, Python has %s", i, f.Name, c.Names[i])
		}
		for j := range want {
			got, _ := json.Marshal(res.Recs[0].Column(i).GetOneForMarshal(j))
			if a, b := recordedValue(f.Type, got), recordedValue(f.Type, want[j][i]); a != b {
				return compared, fmt.Sprintf("%s in row %d is %s, Python gives %s", f.Name, j, a, b)
			}
			compared++
		}
	}
	return compared, ""
}

// The Python writer turns a document into text with orjson, which writes these in another way than the file does.
var documentText = strings.NewReplacer(`\u00e9`, "é", "e+", "e", "1e-05", "0.00001", "1e-07", "1e-7")

func recordedInput(kind string, v json.RawMessage) string {
	switch {
	case string(v) == "null":
	case kind == "struct":
		text, _ := json.Marshal(documentText.Replace(string(v)))
		return string(text)
	case strings.HasPrefix(kind, "timestamp"):
		return strings.Replace(string(v), "+00:00", "Z", 1)
	}
	return string(v)
}

// recordedValue writes a value in one way: Go and Python differ in zeros and in the T of a time.
func recordedValue(kind arrow.DataType, v json.RawMessage) string {
	text := string(v)
	if text == "null" || arrow.IsBaseBinary(kind.ID()) {
		var s string
		if json.Unmarshal(v, &s) == nil && text != "null" {
			return s
		}
		return text
	}
	text = strings.Trim(text, `"`)
	switch kind.ID() {
	case arrow.FLOAT32, arrow.FLOAT64:
		f, err := strconv.ParseFloat(text, 64)
		if err != nil && !math.IsInf(f, 0) {
			return text
		}
		if kind.ID() == arrow.FLOAT32 {
			return strconv.FormatFloat(f, 'g', 6, 32)
		}
		return strconv.FormatFloat(f, 'g', -1, 64)
	case arrow.TIMESTAMP, arrow.TIME64:
		text = strings.TrimSuffix(strings.Replace(text, "T", " ", 1), "Z")
	case arrow.DECIMAL128:
	default:
		return text
	}
	if strings.Contains(text, ".") {
		text = strings.TrimRight(strings.TrimRight(text, "0"), ".")
	}
	if text == "-0" {
		return "0"
	}
	return text
}
