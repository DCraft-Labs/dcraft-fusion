package connect

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"dcraft/platform/internal/contract"
)

// many has a table of n rows, sends other things in between, and must never see the group.
type many struct {
	n     int
	group string
	fail  error
}

func (many) Check(context.Context) error               { return nil }
func (many) Discover(context.Context) ([]Table, error) { return nil, nil }
func (many) Close() error                              { return nil }
func (m many) Read(ctx context.Context, f *Feed) error {
	if m.group != "" {
		return errors.New("the group is used")
	}
	w := f.Tables()[0]
	if err := errors.Join(f.Save(ctx, 1, contract.Pos{1}), f.Schema(ctx, Table{Schema: w.Schema, Name: w.Name, Keys: []string{"id"}, Columns: []Column{{Name: "id", Type: Long}}}),
		f.Rows(ctx, w.Schema, w.Name, []Change{{Op: "DELETE", Key: map[string]any{"id": 9}}}), f.Truncated(ctx, w.Schema, w.Name, contract.Pos{1})); err != nil || m.fail != nil {
		return errors.Join(err, m.fail)
	}
	f.Progress(ctx, w.Schema, w.Name, 1, 2)
	f.Warn(ctx, w.Schema, w.Name, "careful")
	for i := range m.n {
		if err := f.Load(ctx, w.Schema, w.Name, contract.Pos{1}, []Change{{Row: map[string]any{"id": i}}}); err != nil {
			return errors.New("explained: " + err.Error()) // sources change the text
		}
	}
	if err := f.TableLoaded(ctx, w.Schema, w.Name, int64(m.n)); err != nil {
		return err
	}
	return errors.New("read on after the end")
}

func ask(t *testing.T, path string, q any) (int, map[string]any) {
	t.Helper()
	r := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(marshal(q)))
	r.Header.Set("X-Worker-Token", "secret")
	w := httptest.NewRecorder()
	Handler("secret").ServeHTTP(w, r)
	var out map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		t.Fatal(err, w.Body.String())
	}
	return w.Code, out
}

func TestSample(t *testing.T) {
	var src many
	RegisterSource("many", func(_ context.Context, s Settings) (Source, error) { src.group = s.Str("group"); return src, nil })
	q := map[string]any{"connector_type": "many", "settings": map[string]any{"group": "g"}, "table": map[string]any{"schema": "s", "name": "t"}, "limit": 7}
	for _, c := range []struct {
		n, rows int
	}{{0, 0}, {3, 3}, {7, 7}, {500, 7}} {
		src = many{n: c.n}
		code, out := ask(t, "/v1/sample", q)
		if code != 200 || len(out["rows"].([]any)) != c.rows || out["complete"] != true || len(out["columns"].([]any)) != 1 {
			t.Fatal(c, code, out)
		}
	}
	q["limit"] = 5000
	if _, out := ask(t, "/v1/sample", q); len(out["rows"].([]any)) != sampleRows {
		t.Fatal(out)
	}
	src.fail = errors.New("no right to read")
	if code, out := ask(t, "/v1/sample", q); code != 422 || out["error"] != "no right to read" {
		t.Fatal(code, out)
	}
}

func TestPreview(t *testing.T) {
	q := map[string]any{"keys": []string{"id"}, "columns": []Column{{Name: "id", Type: Long}, {Name: "at", Type: Timestamptz}, {Name: "price", Type: Double}, {Name: "mail", Type: String}},
		"steps": stepList(`{"type":"mask","column":"mail","strategy":"hash"}`, `{"type":"expression","expression":"price * 2","output_column":"twice","output_type":"double"}`),
		"rows":  []json.RawMessage{[]byte(`{"id":1,"at":"2026-01-02T03:04:05Z","price":1.5,"mail":"a@b.c"}`), []byte(`{"id":2,"at":"soon","price":null}`), []byte(`{"price":3}`)}}
	code, out := ask(t, "/v1/preview", q)
	rows := out["rows"].([]any)
	if code != 200 || len(rows) != 3 {
		t.Fatal(code, out)
	}
	one, two, three := rows[0].(map[string]any), rows[1].(map[string]any), rows[2].(map[string]any)
	before, after := one["before"].(map[string]any), one["after"].(map[string]any)
	if before["mail"] != "a@b.c" || len(after["mail"].(string)) != 64 || after["twice"] != 3.0 || before["at"] != after["at"] || after["at"] != "2026-01-02T03:04:05.000000Z" {
		t.Fatal(one)
	}
	if two["misfits"].([]any)[0] != "at" || two["after"].(map[string]any)["twice"] != nil || three["after"] != nil || !strings.Contains(three["error"].(string), "id") {
		t.Fatal(two, three)
	}
	if cols := out["columns"].([]any); len(cols) != 5 || cols[4].(map[string]any)["name"] != "twice" {
		t.Fatal(cols)
	}
	q["steps"] = stepList(`{"type":"cast","column":"id","to_type":"string"}`)
	if code, out = ask(t, "/v1/preview", q); code != 200 || !strings.Contains(out["refused"].(string), "key") {
		t.Fatal(code, out)
	}
}
