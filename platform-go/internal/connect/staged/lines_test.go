package staged

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"strings"
	"testing"
	"time"

	"dcraft/platform/internal/connect"
	"dcraft/platform/internal/connect/warehouse"
)

func TestLines(t *testing.T) {
	l := warehouse.Limits{Precision: 38, Scale: 10}
	p, s := 12, 2
	target := &connect.Target{Schema: "s", Name: "t", Keys: []string{"id"}, Columns: []connect.Column{{Name: "id", Type: connect.Long}, {Name: "v", Type: connect.String},
		{Name: "f", Type: connect.Float}, {Name: "n", Type: connect.Decimal, Precision: &p, Scale: &s}, {Name: "doc", Type: connect.Struct}, {Name: "z", Type: connect.Timestamptz}}}
	zone := time.FixedZone("x", 3600)
	body, err := lines(target, []connect.Row{
		{Key: []any{int64(7)}, Values: []any{int64(7), "a\"\n", math.Inf(-1), "-0.05", json.RawMessage("{\"a\":\n1}"), time.Date(2026, 1, 2, 3, 4, 5, 6000, zone)}},
		{Key: []any{int64(8)}, Delete: true},
	}, l, 1000)
	if err != nil {
		t.Fatal(err)
	}
	z, err := gzip.NewReader(bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	got, _ := io.ReadAll(z)
	want := `{"k0":"7","c0":"7","c1":"a\"\n","c2":"-Infinity","c3":"-0.05","c4":{"a":1},"c5":"2026-01-02 02:04:05.000006+00"}` + "\n" + `{"k0":"8","d":"true"}` + "\n"
	if string(got) != want {
		t.Fatalf("got  %swant %s", got, want)
	}
	if _, err := lines(target, []connect.Row{{Key: []any{int64(7)}, Values: []any{int64(7), strings.Repeat("secret", 1000), nil, nil, nil, nil}}}, l, 1000); err == nil || strings.Contains(err.Error(), "secret") {
		t.Fatalf("a row that is too large: %v", err)
	}
}

func BenchmarkLines(b *testing.B) {
	target := &connect.Target{Schema: "s", Name: "t", Keys: []string{"id"}, Columns: []connect.Column{{Name: "id", Type: connect.Long}, {Name: "mail", Type: connect.String}, {Name: "at", Type: connect.Timestamptz}, {Name: "price", Type: connect.Double}}}
	rows := make([]connect.Row, 100_000)
	for i := range rows {
		rows[i] = connect.Row{Key: []any{int64(i)}, Values: []any{int64(i), fmt.Sprintf("person%d@example.com", i*7919%1000003), time.UnixMicro(int64(i) * 1234567), float64(i) / 7}}
	}
	for b.Loop() {
		body, err := lines(target, rows, warehouse.Limits{}, 1<<20)
		if err != nil {
			b.Fatal(err)
		}
		b.ReportMetric(float64(len(body))/float64(len(rows)), "bytes/row")
	}
	b.ReportMetric(float64(b.N*len(rows))/b.Elapsed().Seconds(), "rows/s")
}
