package main

import (
	"encoding/json"
	"os"
	"slices"
	"strings"
	"testing"
)

func TestContractCases(t *testing.T) {
	raw, err := os.ReadFile("../transform-worker/tests/contract_cases.json")
	if err != nil {
		t.Fatal(err)
	}
	var in struct {
		Rules []ruleSpec
		Cases []struct {
			Row    string
			Broken []string
		}
	}
	if err := json.Unmarshal(raw, &in); err != nil {
		t.Fatal(err)
	}
	c := newRowRules(in.Rules).checker()
	for range 2 { // the second time with columns it knows
		for _, one := range in.Cases {
			got := []string{}
			for _, i := range c.broken(one.Row) {
				got = append(got, in.Rules[i].ID)
			}
			if slices.Sort(got); !slices.Equal(got, one.Broken) {
				t.Errorf("%s: %v, want %v", one.Row, got, one.Broken)
			}
		}
	}
	for _, cut := range []string{"", "{", "{\"id", "{\"id\":", "{\"id\":\"a", "[", "null", "{\"id\":{\"a\":"} {
		c.broken(cut) // must end
	}
}

// Both programs must judge a row the same way.
func TestContractRulesAreTheSameFile(t *testing.T) {
	rest := func(name string) string {
		raw, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		_, text, _ := strings.Cut(string(raw), "\n")
		return text
	}
	for _, file := range []string{"contracts_rules.go", "contracts_list.go"} {
		if rest("../cdc-sink-go/"+file) != rest("../platform-go/internal/connect/"+file) {
			t.Fatal(file + " differs between cdc-sink-go and platform-go/internal/connect")
		}
	}
}

// A row of 30 columns with rules on three of them, the last one at the end: every column has to be passed.
func BenchmarkContractRow(b *testing.B) {
	var doc strings.Builder
	doc.WriteString(`{"id":123456`)
	for i := range 28 {
		doc.WriteString(`,"column_` + string(rune('a'+i%26)) + string(rune('a'+i/26)) + `":"some text of a usual length"`)
	}
	doc.WriteString(`,"status":"paid"}`)
	c := newRowRules([]ruleSpec{{ID: "1", Column: "id", Check: "required"}, {ID: "2", Column: "status", Check: "required"},
		{ID: "3", Column: "status", Check: "allowed", Values: []string{"new", "paid"}}}).checker()
	b.SetBytes(int64(doc.Len()))
	b.ReportAllocs()
	for b.Loop() {
		if len(c.broken(doc.String())) > 0 {
			b.Fatal("broken")
		}
	}
}
