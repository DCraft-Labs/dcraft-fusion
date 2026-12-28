package connect

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	"dcraft/platform/internal/contract"
)

func TestEncodedIsWhatMarshalGives(t *testing.T) {
	rows := make([]Change, 3001)
	for i := range rows {
		rows[i] = Change{Op: "INSERT", Pos: contract.Pos{1, uint64(i), 1 << 63}, TS: int64(-i), Row: map[string]any{"id": i, "v": "<\"events\":[]> & \u2028 ü\n", "n": nil}}
	}
	rows[7] = Change{Op: "DELETE", Key: map[string]any{"id": 7}}
	events, err := eventsOf(rows, []string{"id"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	for i, e := range events {
		if string(e.PK) != fmt.Sprintf(`{"id":%d}`, i) {
			t.Fatalf("row %d is at the place of %s", i, e.PK)
		}
	}
	for _, m := range []contract.Message{
		{Format: 2, Type: contract.TypeRows, PrimaryKeys: []string{"id"}, Events: events, TransformSteps: []json.RawMessage{json.RawMessage(`{"events":[],"x":"\"events\":["}`)}},
		{Type: contract.TypeSnapshotComplete, Events: []contract.Event{}, Loaded: []contract.LoadedTable{{Schema: `"events":[`, Table: "t"}}},
		{Events: []contract.Event{{}, {Op: "a\"b"}}},
	} {
		if want, got := string(marshal(m)), encoded(m); got != want {
			t.Fatalf("got\n%.600s\nwant\n%.600s", got, want)
		}
	}
}

func TestEventsOfTellsTheFirstMistake(t *testing.T) {
	rows := make([]Change, 2000)
	for i := range rows {
		rows[i] = Change{Op: "INSERT", Row: map[string]any{"id": i}}
	}
	rows[900].Op, rows[1999].Row = "first", nil
	if _, err := eventsOf(rows, []string{"id"}, nil); err == nil || !strings.Contains(err.Error(), "first") {
		t.Fatal(errors.Join(errors.New("another error"), err))
	}
	if out, err := eventsOf(nil, nil, nil); err != nil || len(out) != 0 {
		t.Fatal(out, err)
	}
}

func BenchmarkMessages(b *testing.B) {
	rows := make([]Change, 5000)
	for i := range rows {
		rows[i] = Change{Op: "INSERT", Row: map[string]any{"id": i, "name": fmt.Sprintf("customer %d x", i), "price": "12.25", "note": fmt.Sprintf("note %d", i)}}
	}
	for b.Loop() {
		events, _ := eventsOf(rows, []string{"id"}, nil)
		encoded(contract.Message{Events: events})
	}
	b.ReportMetric(float64(b.N*len(rows))/b.Elapsed().Seconds(), "rows/s")
}

func BenchmarkMessagesBefore(b *testing.B) {
	rows := make([]Change, 5000)
	for i := range rows {
		rows[i] = Change{Op: "INSERT", Row: map[string]any{"id": i, "name": fmt.Sprintf("customer %d x", i), "price": "12.25", "note": fmt.Sprintf("note %d", i)}}
	}
	for b.Loop() {
		m := contract.Message{}
		for _, r := range rows {
			e, _ := eventOf(r, []string{"id"}, nil)
			m.Events = append(m.Events, e)
		}
		marshal(m)
	}
	b.ReportMetric(float64(b.N*len(rows))/b.Elapsed().Seconds(), "rows/s")
}
