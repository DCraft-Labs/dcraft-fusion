package erase

import (
	"encoding/json"
	"testing"
)

func TestResultsOfTheHistoryAreAdded(t *testing.T) {
	text := func(v any, err error) string {
		if err != nil {
			t.Fatal(err)
		}
		raw, _ := json.Marshal(v)
		return string(raw)
	}
	main := &outcome{RowsRemoved: 1, FolderListed: true, SnapshotsExpired: []string{"7"}, Requests: map[string]int64{"r": 1, "q": 0}}
	if got := text(withCopies(main, nil)); got != text(main, nil) {
		t.Errorf("without a history the result is %s", got)
	}
	copies := func(listed bool) map[string]any {
		return map[string]any{
			"s.t_history": &outcome{RowsRemoved: 5, FolderListed: true, Requests: map[string]int64{"r": 3, "q": 2}},
			"s.t_changes": &outcome{RowsRemoved: 2, FolderListed: listed, Requests: map[string]int64{"r": 2}},
		}
	}
	var got struct {
		outcome
		Copies map[string]outcome `json:"copies"`
	}
	read := func(main any, listed bool) {
		got.Copies, got.Requests = nil, nil
		if err := json.Unmarshal([]byte(text(withCopies(main, copies(listed)))), &got); err != nil {
			t.Fatal(err)
		}
	}
	read(main, true)
	if got.RowsRemoved != 8 || got.Requests["r"] != 6 || got.Requests["q"] != 2 || !got.FolderListed || got.Copies["s.t_history"].RowsRemoved != 5 || len(got.SnapshotsExpired) != 1 {
		t.Errorf("%+v", got)
	}
	if read(main, false); got.FolderListed {
		t.Error("one folder was not listed")
	}
	gone := map[string]any{"rows_removed": 0, "table_missing": true, "folder_listed": false, "requests": map[string]int64{"r": 0}}
	if read(gone, true); got.RowsRemoved != 7 || !got.FolderListed || got.Requests["r"] != 5 {
		t.Errorf("without the table itself: %+v", got)
	}
}
