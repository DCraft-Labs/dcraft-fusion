package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/apache/arrow-go/v18/arrow"
)

type tokenCase struct {
	Key   []byte `json:"key"`
	Text  string `json:"text"`
	Token string `json:"token"`
}

func TestTokenMask(t *testing.T) {
	var cases []tokenCase // the same file in platform-go and in the tests of the PostgreSQL writer
	raw, err := os.ReadFile("keys/testdata/sealed.json")
	if err == nil {
		err = json.Unmarshal(raw, &cases)
	}
	if err != nil {
		t.Fatal(err)
	}
	steps, err := ParseSteps(`[{"type": "mask", "column": "phone", "strategy": "token"}]`)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	for _, c := range cases {
		tr, err := NewTransformer()
		if err != nil {
			t.Fatal(err)
		}
		k := &tokenKey{ask: func(context.Context) ([]byte, time.Duration, error) { return c.Key, time.Minute, nil }}
		if err := k.use(ctx, tr, steps); err != nil {
			t.Fatal(err)
		}
		ops, _, err := StepOps(steps[0])
		if err != nil {
			t.Fatal(err)
		}
		if err := tr.run(ctx, "CREATE TABLE got AS SELECT "+ops[0].Expr+" AS h FROM (VALUES ("+ql(c.Text)+"), (NULL), ("+ql(c.Text)+")) v(phone)"); err != nil {
			t.Fatal(err)
		}
		if err := tr.run(ctx, "SELECT CASE WHEN count(*) FILTER (h = "+ql(c.Token)+") = 2 AND count(*) FILTER (h IS NULL) = 1 THEN 1 ELSE error('wrong token') END FROM got"); err != nil {
			t.Fatal(err)
		}
		tr.Close()
	}
}

func TestTokenKeyIsAskedForAgainAndMissed(t *testing.T) {
	asked, gone := 0, false
	k := &tokenKey{ask: func(context.Context) ([]byte, time.Duration, error) {
		asked++
		if gone {
			return nil, 0, errors.New("the customer's key was withdrawn")
		}
		return make([]byte, 32), time.Minute, nil
	}}
	for range 3 {
		if _, err := k.get(context.Background()); err != nil || asked != 1 {
			t.Fatal(asked, err)
		}
	}
	gone, k.until = true, time.Now()
	if _, err := k.get(context.Background()); err == nil || !strings.Contains(err.Error(), "withdrawn") {
		t.Fatal("an old key was used", err)
	}
	if _, err := (*tokenKey)(nil).get(context.Background()); err == nil {
		t.Fatal("tokens without a key")
	}
	steps, _ := ParseSteps(`[{"type": "mask", "column": "phone", "strategy": "hash"}]`)
	if err := k.use(context.Background(), nil, steps); err != nil || asked != 2 {
		t.Fatal("other steps must cost nothing", err)
	}
}

func TestTokensInPreviewAndWriter(t *testing.T) {
	q := previewQuestion{Columns: []SourceColumn{{Name: "id", Type: "int"}, {Name: "mail", Type: "string"}}, Keys: []string{"id"},
		Steps: json.RawMessage(`[{"type": "mask", "column": "mail", "strategy": "token"}]`),
		Rows:  []json.RawMessage{json.RawMessage(`{"id": 1, "mail": "a@b.c"}`), json.RawMessage(`{"id": 2, "mail": "a@b.c"}`)}}
	out := safePreview(context.Background(), q)
	if out.Error != "" || out.Refused != "" {
		t.Fatal(out.Error, out.Refused)
	}
	mail := func(i int) string {
		var row map[string]any
		if err := json.Unmarshal(out.Rows[i].After, &row); err != nil {
			t.Fatal(err)
		}
		return row["mail"].(string)
	}
	first := mail(0)
	if raw, err := base64.RawURLEncoding.DecodeString(strings.TrimPrefix(first, "tk1.")); err != nil || len(raw) != 16+5 || first != mail(1) {
		t.Fatal(first, err)
	}
	// Without the key the batch must wait. A bad message would be set aside, and the row would be missing.
	w := &Writer{schemas: &schemas{byID: map[int64][]SourceColumn{1: q.Columns}}, srcSch: map[string]*arrow.Schema{}}
	steps, _ := ParseSteps(string(q.Steps))
	_, err := w.transform(context.Background(), &TableBatch{Schema: "s", Table: "t", PrimaryKeys: q.Keys, SchemaID: 1, Raws: []string{string(q.Rows[0])}},
		[]Event{{Op: 'I', End: int32(len(q.Rows[0]))}}, steps, NewTransformer, nil)
	var bad *badMessage
	if err == nil || errors.As(err, &bad) {
		t.Fatal("rows would be written or set aside", err)
	}
}
