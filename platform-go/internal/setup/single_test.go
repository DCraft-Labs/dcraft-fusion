package setup

import (
	"encoding/json"
	"testing"
)

func TestFollowTakesOnlyWhatWasWrittenDown(t *testing.T) {
	for name, c := range map[string]struct {
		was, now any
		want     string
	}{
		"system": {System{"s", "postgres", map[string]any{"host": "a", "port": 1, "gone": "x", "in": map[string]any{"k": 1}}},
			System{"s", "postgres", map[string]any{"host": "b", "port": int64(1), "extra": true, "in": map[string]any{"k": int64(2), "more": 1}}},
			`{"name":"s","type":"postgres","settings":{"host":"b","in":{"k":2},"port":1}}`},
		"rule":   {TableRule{Table: "P.T", Region: "eu"}, TableRule{Table: "p.t", RetentionDays: 5, Upkeep: map[string]any{"x": 1}}, `{"table_ref":"P.T","retention_days":5}`},
		"module": {Module{"cost", true, map[string]any{"a": 1}}, Module{"cost", false, map[string]any{"a": int64(1), "b": 2}}, `{"module":"cost","enabled":false,"options":{"a":1}}`},
		"connection": {Connection{Name: "c", Source: "s", Destination: "d", State: Paused, Tables: []Table{{Table: "a", Keys: []string{"id"}}, {Table: "gone"}}},
			Connection{Name: "c", Source: "s", Destination: "d", State: Draft, Mode: &Mode{Copy: "once"}, Tables: []Table{{Table: "new"}, {Table: "a", ToTable: "a", Keys: []string{"id"}, Columns: []string{"id"}}}},
			`{"name":"c","source":"s","destination":"d","state":"paused","tables":[{"table":"a","keys":["id"],"columns":["id"]},{"table":"new"}]}`},
		"tables left out": {Connection{Name: "c"}, Connection{Name: "c", State: Running, Tables: []Table{{Table: "new"}}}, `{"name":"c","source":"","destination":""}`},
	} {
		got, err := Follow(c.was, c.now)
		if err != nil {
			t.Fatal(err)
		}
		if raw, _ := json.Marshal(got); string(raw) != c.want {
			t.Errorf("%s: got %s, want %s", name, raw, c.want)
		}
		again, err := Follow(got, c.now)
		if err != nil || !Same(got, again) {
			t.Errorf("%s: following twice gives something else", name)
		}
	}
}

func TestOpenHoldsNoSecret(t *testing.T) {
	got := Open(System{"s", "t", map[string]any{"host": "h", "password": hidden, "pin": "***", "url": "redis://:" + canary + "@h", "config": map[string]any{"api_key": canary, "size": 3},
		"list": []any{map[string]any{"x": hidden}}, "only": map[string]any{"token": hidden}}})
	if raw, _ := json.Marshal(got); string(raw) != `{"name":"s","type":"t","settings":{"config":{"size":3},"host":"h"}}` {
		t.Error("it holds more than it should")
	}
}
