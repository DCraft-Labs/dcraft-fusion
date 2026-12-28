package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// A table that was renamed gets its people from the control plane before its first row is written, not minutes later.
func TestAnUnknownNameLoadsTheListAgain(t *testing.T) {
	asked := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked++
		person := map[string]any{"person_field": "mail", "people": []string{"00000000000000000000000000000000000000000000000000000000000000aa"}}
		tables, writes := map[string]any{"d.old": person}, []string{"d.old"}
		if asked > 1 {
			tables["d.new"], writes = person, []string{"d.new"}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"valid_for_seconds": 150, "tables": tables, "writes": writes})
	}))
	defer srv.Close()
	s := keeper("string", "x")
	s.base, s.met = srv.URL, map[string]bool{}
	if err := s.refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	batch := func(name string) map[string]*TableBatch {
		return map[string]*TableBatch{name: {Schema: "D", Table: name}}
	}
	s.apply(batch("Old"), time.Second)
	if asked != 1 {
		t.Fatalf("asked %d times for a known table", asked)
	}
	s.apply(batch("New"), time.Second)
	if asked != 2 || s.list.tables["d.new"] == nil {
		t.Fatalf("asked %d times, tables %v", asked, s.list.tables)
	}
	s.apply(batch("Unknown"), time.Second)
	s.apply(batch("Unknown"), time.Second)
	if asked != 3 {
		t.Fatalf("asked %d times: a name the control plane does not know is asked for once", asked)
	}
}
