package connect

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"dcraft/platform/internal/cp"
)

func TestASourceWaitsForADecision(t *testing.T) {
	var asked []string
	code, answer := http.StatusLocked, `{"detail": "s.t changed: The column a does not exist any more."}`
	plane := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var in map[string]any
		_ = json.NewDecoder(r.Body).Decode(&in)
		text, _ := json.Marshal(in["tables"])
		asked = append(asked, r.URL.Path[len("/api/v1/internal"):]+string(text))
		w.WriteHeader(code)
		_, _ = w.Write([]byte(answer))
	}))
	defer plane.Close()
	f := &Feed{cp: cp.New(plane.URL, "x"), columns: map[string]Table{}, schemas: map[string]int64{},
		a: assignment{SourceID: "src", Tables: []assigned{{Schema: "s", Name: "t", Routes: []route{{ConnectionID: "c"}}}}}}
	table := Table{Schema: "s", Name: "t", Keys: []string{"id"}, Columns: []Column{{Name: "id", Type: Long}}}

	f.ColumnIDs(context.Background(), "s", "t", map[string]int64{"id": 1}) // a refusal must not stop the source
	err := f.Schema(context.Background(), table)
	if !isFatal(err) || err.Error() != "s.t changed: The column a does not exist any more." {
		t.Fatalf("got %v", err)
	}
	if want := `/sources/src/table-columns[{"column_ids":{"id":1},"schema_name":"s","table_name":"t"}]`; asked[0] != want {
		t.Fatalf("got %s", asked[0])
	}
	code, answer = http.StatusBadGateway, "busy"
	if err := f.Schema(context.Background(), table); err == nil || isFatal(err) || !strings.Contains(err.Error(), "502") {
		t.Fatalf("an error of the network is tried again, got %v", err)
	}
}
