package connect

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"
)

func stepList(list ...string) (out []json.RawMessage) {
	for _, s := range list {
		out = append(out, json.RawMessage(s))
	}
	return out
}

func TestStepsBetweenRowsAndTable(t *testing.T) {
	arriving := &Target{Schema: "D", Name: "T", Keys: []string{"id"}, Columns: []Column{{Name: "id", Type: Long},
		{Name: "mail", Type: String}, {Name: Misfits, Type: String}}}
	first := &table{Target: arriving, steps: stepList(`{"type":"mask","column":"mail","strategy":"hash"}`,
		`{"type":"expression","expression":"length(mail)","output_column":"size"}`)}
	if err := first.compile(nil); err != nil {
		t.Fatal(err)
	}
	if len(arriving.Columns) != 3 || len(first.out.Columns) != 4 || first.out.Columns[3].Name != "size" {
		t.Fatalf("arriving %v, stored %v", arriving.Columns, first.out.Columns)
	}
	rows := []Row{{Key: []any{int64(1)}, Values: []any{int64(1), "a@b.c", nil}}, {Key: []any{int64(2)}, Delete: true}}
	got, err := (&delivery{}).transform(context.Background(), first, rows)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].Values[1] == "a@b.c" || got[0].Values[1] == nil || !got[1].Delete || got[1].Values != nil {
		t.Fatalf("got %v", got)
	}
	if rows[0].Values[1] != "a@b.c" {
		t.Fatal("the rows that came in were changed")
	}

	// Without the second step the stored column stays, and gets no value.
	second := &table{Target: arriving, steps: first.steps[:1]}
	if err := second.compile(first); err != nil {
		t.Fatal(err)
	}
	if got, err = (&delivery{}).transform(context.Background(), second, rows); err != nil || len(second.out.Columns) != 4 || len(got[0].Values) != 4 || got[0].Values[3] != nil {
		t.Fatalf("got %v for %v, %v", got, second.out.Columns, err)
	}
	none := &table{Target: arriving}
	if err := none.compile(first); err != nil {
		t.Fatal(err)
	}
	if got, _ = (&delivery{}).transform(context.Background(), none, rows); got[0].Values[1] != "a@b.c" || len(got[0].Values) != 4 {
		t.Fatalf("got %v", got)
	}

	other := &table{Target: arriving, steps: stepList(`{"type":"cast","column":"mail","to_type":"long"}`)}
	if err := other.compile(first); err == nil || !strings.Contains(err.Error(), "mail") {
		t.Fatalf("a stored column may not change its type, got %v", err)
	}
	for _, bad := range []string{`{"type":"filter","column":"mail"}`, `{"type":"rename","column":"mail"}`, `{"type":"udf","column":"mail"}`} {
		x := &table{Target: arriving, steps: stepList(bad)}
		if err := x.compile(nil); err == nil || !strings.Contains(err.Error(), "transform step 1") {
			t.Fatalf("%s: got %v", bad, err)
		}
	}
}

func TestSameSteps(t *testing.T) {
	a, b := stepList(`{"type":"mask"}`), stepList(`{"type":"mask"}`, `{"type":"cast"}`)
	if sameSteps(a, b) || !sameSteps(a, slices.Clone(a)) || !sameSteps(nil, []json.RawMessage{}) {
		t.Fatal("wrong")
	}
}
