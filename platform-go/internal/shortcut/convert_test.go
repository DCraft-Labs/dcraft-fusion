package shortcut

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestConverter(t *testing.T) {
	n := func(s string) any { return json.Number(s) }
	for _, c := range []struct {
		trino, duck string
		in          any
		want        string // "" = not exactly, "-" = other type
	}{
		{"bigint", "HUGEINT", "9223372036854775807", "9223372036854775807"},
		{"bigint", "HUGEINT", "9223372036854775808", ""},
		{"integer", "BIGINT", n("3000000000"), ""},
		{"bigint", "DOUBLE", n("1.0"), "-"},
		{"bigint", "BIGINT[]", nil, "-"},
		{"double", "DOUBLE", n("3"), "3.0"},
		{"double", "DOUBLE", "nan", "NaN"},
		{"double", "DOUBLE", "-inf", "-Infinity"},
		{"double", "DECIMAL(9,2)", n("1.5"), "-"},
		{"real", "FLOAT", n("0.10000000149"), "-"},
		{"varchar(5)", "VARCHAR", "a", "a"},
		{"varchar", "UUID", "a", "-"},
		{"date", "DATE", "2026-12-26", "2026-12-26"},
		{"date", "DATE", "0044-03-15 (BC)", ""},
		{"timestamp(6)", "TIMESTAMP", "2026-12-26 08:00:00.1", "2026-12-26 08:00:00.100000"},
		{"timestamp(3)", "TIMESTAMP", "2026-12-26 08:00:00.123456", ""},
		{"timestamp(0)", "TIMESTAMP", "2026-12-26 08:00:00", "2026-12-26 08:00:00"},
		{"timestamp(6) with time zone", "TIMESTAMP WITH TIME ZONE", "x", "-"},
		{"decimal(38, 2)", "DECIMAL(38,2)", n("1234567890123.45"), "1234567890123.45"},
		{"decimal(38, 2)", "DECIMAL(38,2)", n("12345678901234.56"), ""},
		{"decimal(7,2)", "DECIMAL(7,2)", n("-0.05"), "-0.05"},
		{"decimal(7,2)", "DECIMAL(7,2)", n("-0.0"), "0.00"},
		{"decimal(7,2)", "DECIMAL(7,3)", n("1"), "-"},
		{"varbinary", "BLOB", "x", "-"},
	} {
		f := converter(c.trino, c.duck)
		if f == nil {
			if c.want != "-" {
				t.Errorf("%s from %s: refused", c.trino, c.duck)
			}
			continue
		}
		got, ok := f(c.in)
		if raw, is := got.(json.RawMessage); is {
			got = string(raw)
		}
		if ok != (c.want != "" && c.want != "-") || (ok && fmt.Sprint(got) != c.want) {
			t.Errorf("%s from %s %v: %v %v, want %q", c.trino, c.duck, c.in, got, ok, c.want)
		}
	}
}

func TestCatalog(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.EscapedPath() {
		case "/api/v1/config":
			fmt.Fprint(w, `{"defaults":{},"overrides":{"prefix":"main|lake"}}`)
		case "/api/v1/main%7Clake/namespaces/lake/tables/t":
			fmt.Fprint(w, `{"metadata-location":"s3://b/1.json","metadata":{"current-schema-id":1,"schemas":[{"schema-id":0,"fields":[]},
				{"schema-id":1,"fields":[{"name":"id","type":"long"},{"name":"m","type":"decimal(7, 2)"},{"name":"at","type":"timestamptz"},{"name":"d","type":"double"},
				{"name":"s","type":{"type":"struct","fields":[{"name":"inner","type":"float"}]}},{"name":"l","type":{"type":"list","element":"string"}}]}]}}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	c := &REST{URI: srv.URL + "/api/", Warehouse: "lake", HTTP: srv.Client()}
	got, err := c.Look(context.Background(), []string{"lake.t"})
	if err != nil || got[0].Version != "s3://b/1.json" || !got.zoned() || fmt.Sprint(got.careful()) != "[d s inner l]" {
		t.Fatalf("%+v %v", got, err)
	}
	if _, err := c.Look(context.Background(), []string{"lake.t", "lake.a_view"}); err == nil {
		t.Fatal("a view has no version")
	}
}
