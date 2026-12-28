package vectors

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"

	"dcraft/platform/internal/connect"
	"dcraft/platform/internal/connect/vectors/storetest"
)

func openAccess(t *testing.T) (*Dest, *memory, map[string]Piece) {
	t.Helper()
	m, e := newMemory(), storetest.NewEmbeds(t)
	d := openWith(t, m, storetest.Settings(e, connect.Settings{"rights": "access"}))
	for _, err := range []error{d.Apply(context.Background(), storetest.Items("issues"), []connect.Row{storetest.Item("1", "one", 5), storetest.Item("2", "two", 5)}),
		d.Apply(context.Background(), storetest.Access(), []connect.Row{storetest.Seen("issues", "1", "g/all", "anyone", "known", 5), storetest.Seen("issues", "2", "g/all", "anyone", "known", 5)})} {
		if err != nil {
			t.Fatal(err)
		}
	}
	pieces := m.pieces[storetest.Schema+".issues"]
	for _, p := range pieces {
		if !slices.Equal(p.Access.Readers, []string{"g/all"}) {
			t.Fatal(p.Access)
		}
	}
	return d, m, pieces
}

// New rights that do not fit into the store must not leave the old, wider ones in place.
func TestRightsThatDoNotFit(t *testing.T) {
	ctx := context.Background()
	d, m, pieces := openAccess(t)
	rows := []connect.Row{storetest.Seen("issues", "1", "u/toolong", "anyone", "known", 6), storetest.Seen("issues", "2", "u/ann", "anyone", "known", 6)}
	for _, only := range []bool{true, false} { // the pieces refuse it, and then the record too
		m.refuse = "u/toolong"
		if only {
			m.refuse = "u/toolong " // never in a record, which has quotes around the name
			rows[0] = storetest.Seen("issues", "1", "u/toolong z", "anyone", "known", 6)
		}
		err := d.Apply(ctx, storetest.Access(), rows)
		if err == nil || strings.Contains(err.Error(), "u/") {
			t.Fatalf("got %v", err)
		}
		for _, p := range pieces {
			if want := map[string]int{"one": 0, "two": 1}[p.Text]; len(p.Access.Readers) != want || len(p.Access.Limited) != want {
				t.Fatalf("%s is visible to %v", p.Text, p.Access)
			}
		}
		m.refuse, rows[0] = "", storetest.Seen("issues", "1", "g/all", "anyone", "known", 6)
		if err := d.Apply(ctx, storetest.Access(), rows); err != nil {
			t.Fatal(err)
		}
		rows[0] = storetest.Seen("issues", "1", "u/toolong", "anyone", "known", 6)
	}
}

// Taking a right away is interrupted before and after the pieces, and comes again.
func TestInterruptedAccessIsFinished(t *testing.T) {
	ctx := context.Background()
	d, m, pieces := openAccess(t)
	row := []connect.Row{storetest.Seen("issues", "1", "", "anyone", "known", 6)}
	for i, stop := range []string{"PutRecords", "Patch", ""} {
		m.fail = func(call string) error {
			if call == stop {
				return errors.New("lost")
			}
			return nil
		}
		if err := d.Apply(ctx, storetest.Access(), row); (err == nil) != (stop == "") {
			t.Fatal(i, err)
		}
	}
	for _, p := range pieces {
		if p.Text == "one" && len(p.Access.Readers)+len(p.Access.Limited) != 0 {
			t.Fatalf("%v can still see it", p.Access)
		}
	}
}

func TestAccessLayout(t *testing.T) {
	ctx := context.Background()
	d, _, _ := openAccess(t)
	principals := &connect.Target{Schema: storetest.Schema, Name: "principals", Keys: []string{"principal_id"}, Columns: []connect.Column{{Name: "principal_id", Type: connect.String}, {Name: "matches", Type: connect.List}}}
	if err := d.Prepare(ctx, principals); err == nil || !strings.Contains(err.Error(), "kind, email, matches") {
		t.Fatal(err)
	}
	two := storetest.Items("two")
	two.Keys = append(two.Keys, "owner")
	if d.Prepare(ctx, two) == nil {
		t.Fatal("a key with two columns cannot be named by item_id")
	}
	other := storetest.Access()
	other.Columns = other.Columns[:3]
	if d.Prepare(ctx, other) == nil {
		t.Fatal("without limited_to, too many people would see the documents")
	}
	if _, err := d.Erase(ctx, storetest.Access(), "note", []string{"ann"}); err == nil {
		t.Fatal("nobody can be found by the note")
	}
	for in, want := range map[string]int{`["a"," A","a"]`: 3, `"a"`: 0, `a,b`: 0, ``: 0, `null`: 0, `[1,"",{"x":"y"}]`: 0} {
		if got := exact(json.RawMessage(in)); len(got) != want {
			t.Errorf("%s: got %q", in, got)
		}
	}
}
