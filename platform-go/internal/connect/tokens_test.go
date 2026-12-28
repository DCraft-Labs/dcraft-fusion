package connect

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"dcraft/platform/internal/cp"
)

func TestTokenMask(t *testing.T) {
	var cases []struct {
		Key         []byte
		Text, Token string
	}
	raw, err := os.ReadFile("../keys/testdata/sealed.json")
	if err == nil {
		err = json.Unmarshal(raw, &cases)
	}
	if err != nil {
		t.Fatal(err)
	}
	asked, refuse := 0, false
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked++
		if refuse {
			http.Error(w, `{"detail": "The customer's key cannot be used: it was withdrawn"}`, http.StatusConflict)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"valid_for_seconds": 60, "key": base64.StdEncoding.EncodeToString(cases[asked-1].Key)})
	}))
	defer server.Close()
	step := json.RawMessage(`{"type": "mask", "column": "mail", "strategy": "token"}`)
	for _, c := range cases {
		d := &delivery{w: &Writer{CP: cp.New(server.URL, "test")}, conn: "c"}
		tb := &table{Target: &Target{Schema: "s", Name: "t", Keys: []string{"id"}, Columns: []Column{{Name: "id", Type: Int}, {Name: "mail", Type: String, Nullable: true}}},
			steps: []json.RawMessage{step}}
		if err := tb.compile(nil); err != nil {
			t.Fatal(err)
		}
		if _, err := tb.plan.Run([]any{int64(1), c.Text}); err == nil {
			t.Fatal("a row went through without the key")
		}
		for range 2 {
			got, err := d.transform(context.Background(), tb, []Row{{Values: []any{int64(1), c.Text}}, {Values: []any{int64(2), nil}}, {Delete: true}})
			if err != nil || got[0].Values[1] != c.Token || got[1].Values[1] != nil {
				t.Fatal(got, err)
			}
		}
		refuse, d.tokens.until = true, d.tokens.until.AddDate(-1, 0, 0)
		if _, err := d.transform(context.Background(), tb, []Row{{Values: []any{int64(1), c.Text}}}); err == nil || !strings.Contains(err.Error(), "withdrawn") {
			t.Fatal("an old key was used", err)
		}
		refuse, asked = false, asked-1
	}
	if asked != len(cases) {
		t.Fatal(asked)
	}
}
