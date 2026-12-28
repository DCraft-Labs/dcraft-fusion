package main

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
)

func previewOf(t *testing.T, steps string, rows ...string) (*previewReply, []map[string]any, []map[string]any) {
	t.Helper()
	two, one := 5, 2
	q := previewQuestion{ID: "a", Keys: []string{"id"}, Steps: json.RawMessage(steps), Columns: []SourceColumn{{Name: "id", Type: "long"}, {Name: "mail", Type: "string"},
		{Name: "n", Type: "int"}, {Name: "price", Type: "decimal", Precision: &two, Scale: &one}, {Name: "at", Type: "timestamptz"}, {Name: "doc", Type: "struct"}}}
	for _, r := range rows {
		q.Rows = append(q.Rows, json.RawMessage(r))
	}
	out := safePreview(context.Background(), q)
	var before, after []map[string]any
	for _, r := range out.Rows {
		var b, a map[string]any
		_ = json.Unmarshal(r.Before, &b)
		_ = json.Unmarshal(r.After, &a)
		before, after = append(before, b), append(after, a)
	}
	return out, before, after
}

func typeIn(columns []previewColumn, name string) string {
	for _, c := range columns {
		if c.Name == name {
			return c.Type
		}
	}
	return ""
}

func TestPreview(t *testing.T) {
	out, before, after := previewOf(t, `[{"type":"mask","column":"mail","strategy":"hash"},{"type":"cast","column":"n","to_type":"string"},{"type":"date_op","column":"at","operation":"year"}]`,
		`{"id":1,"mail":"a@b.c","n":7,"price":"1.50","at":"2026-01-02T03:04:05.000000Z","doc":{"a":1}}`, `{"id":2,"mail":null,"n":"many","extra":true}`)
	if out.Refused != "" || out.Error != "" || len(out.Rows) != 2 {
		t.Fatalf("%+v", out)
	}
	if before[0]["mail"] != "a@b.c" || len(after[0]["mail"].(string)) != 64 || after[0]["n"] != "7" || before[0]["at"] != after[0]["at"] || before[0]["price"] != after[0]["price"] || after[1]["mail"] != nil {
		t.Fatal(before, after)
	}
	if typeIn(out.ColumnsIn, "n") != "int" || typeIn(out.Columns, "n") != "string" || typeIn(out.Columns, "at_year") == "" || typeIn(out.Columns, "extra") != "boolean" || typeIn(out.Columns, misfitsColumn) != "" {
		t.Fatal(out.ColumnsIn, out.Columns)
	}
	if len(out.Rows[1].Misfits) != 1 || out.Rows[1].Misfits[0] != "n" {
		t.Fatal(out.Rows[1])
	}
	out, before, after = previewOf(t, `[]`, `{"id":1,"mail":"x"}`)
	if len(out.Rows) != 1 || before[0]["mail"] != "x" || after[0]["mail"] != "x" || len(out.Columns) == 0 {
		t.Fatal(out)
	}
}

func TestPreviewOfRowsThatDoNotWork(t *testing.T) {
	out, _, after := previewOf(t, `[{"type":"cast","column":"mail","to_type":"int"}]`, `{"id":1,"mail":"5"}`, `{"id":2,"mail":"five"}`, `{"id":3,"mail":"6"}`)
	if after[0]["mail"] != 5.0 || after[1] != nil || out.Rows[1].Error == "" || after[2]["mail"] != 6.0 || out.Rows[1].Before == nil {
		t.Fatalf("%+v", out)
	}
	out, _, _ = previewOf(t, `[{"type":"expression","expression":"nofn(mail)","output_column":"x"}]`, `{"id":1}`)
	if !strings.Contains(out.Rows[0].Error, "nofn") {
		t.Fatalf("%+v", out)
	}
	for _, sql := range []string{"(SELECT max(content) FROM read_text('/etc/hosts'))", "(SELECT count(*) FROM read_csv_auto('/etc/hosts'))"} {
		out, _, _ = previewOf(t, `[{"type":"expression","expression":"`+sql+`","output_column":"x"}]`, `{"id":1}`)
		if out.Rows[0].Error == "" || out.Rows[0].After != nil {
			t.Fatalf("%s reads a file: %+v", sql, out)
		}
	}
}

func TestPreviewWithChildren(t *testing.T) {
	out, _, _ := previewOf(t, `[{"type":"json_flatten_child","column":"mail","child_table":"lines","parent_pk":"id"}]`, `{"id":1,"mail":"[1,2,3]"}`, `{"id":2,"mail":"[4]"}`)
	if out.Children["lines"] != 4 {
		t.Fatalf("%+v", out)
	}
}

func TestPreviewsOverRedis(t *testing.T) {
	at := os.Getenv("LAKE_TEST_REDIS")
	if at == "" {
		t.Skip("LAKE_TEST_REDIS is not set")
	}
	opt, err := redis.ParseURL(at)
	if err != nil {
		t.Fatal(err)
	}
	rdb := redis.NewClient(opt)
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	rdb.RPush(ctx, previewQuestions, `nonsense`, `{"id":"old","until":1}`, `{"id":"b","until":9999999999,"keys":["id"],"columns":[{"name":"id","type":"long"}],"steps":[],"rows":[{"id":1}]}`)
	go servePreviews(ctx, rdb)
	got, err := rdb.BLPop(ctx, 10*time.Second, previewAnswer+"b").Result()
	if err != nil || !strings.Contains(got[1], `"after":{"id":1}`) {
		t.Fatal(got, err)
	}
	if n := rdb.Exists(ctx, previewAnswer+"old").Val(); n != 0 {
		t.Fatal("answered to nobody")
	}
}
