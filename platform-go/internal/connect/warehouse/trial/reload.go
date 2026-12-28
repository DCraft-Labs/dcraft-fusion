package trial

import (
	"context"
	"fmt"
	"maps"
	"testing"

	"dcraft/platform/internal/connect"
)

// reload sends every row of the source again, as after a pause. The table holds old. open closes
// the destination and gives a new one, as after a kill.
func reload(ctx context.Context, t *testing.T, open func() connect.Reloader, schema, name string, target *connect.Target, old map[string]string, see func(string, map[string]string)) {
	names := &connect.Target{Schema: schema, Name: name, Keys: target.Keys} // all that is known at the start
	dest := open()
	must := func(what string, err error) {
		t.Helper()
		if err != nil {
			t.Fatalf("%s: %v", what, err)
		}
	}
	begin := func(id string) {
		t.Helper()
		mark, err := dest.StartReload(ctx, names, id)
		if must("start of a reload", err); mark == "" {
			t.Fatal("the table is there, but the reload got no mark")
		}
		target.Mark = mark
	}
	apply := func(what string, rows ...connect.Row) {
		t.Helper()
		for i := range rows {
			if !rows[i].Delete {
				rows[i].Values = append(rows[i].Values, nil)
			}
		}
		must(what, dest.(connect.Destination).Apply(ctx, target, rows))
	}
	end := func(what string, remove bool, want int, left map[string]string) {
		t.Helper()
		n, err := dest.EndReload(ctx, names, target.Mark, remove)
		if must(what, err); n != int64(want) {
			t.Fatalf("%s: %d rows were removed, wanted %d", what, n, want)
		}
		see(what, left)
	}

	begin("first") // killed before its beginning was stored: it begins once more
	dest = open()
	must("prepare", dest.(connect.Destination).Prepare(ctx, target))
	begin("second")
	apply("loaded", Row(2, "two"), Row(3, "three"), Row(100, "m100"), Row(101, "m101"))
	apply("changed meanwhile", Row(9000, "new"), Row(3, "THREE"), Gone(100), Row(102, "live"))
	dest = open()
	must("prepare after a restart", dest.(connect.Destination).Prepare(ctx, target))
	apply("the last batch again", Row(9000, "new"), Row(3, "THREE"), Gone(100), Row(102, "live"))
	apply("more is loaded", Row(103, "m103"), Row(104, "m104"))
	apply("deleted and there again", Gone(103), Gone(104))
	apply("deleted and there again", Row(104, "back"))
	now := map[string]string{"2": "two", "3": "THREE", "9000": "new", "101": "m101", "102": "live", "104": "back"}
	merged := maps.Clone(old)
	maps.Copy(merged, now)
	delete(merged, "100")
	delete(merged, "103")
	see("before the end nothing is removed", merged)
	end("the end of a reload", true, len(merged)-len(now), now)
	dest = open()
	must("prepare after the end", dest.(connect.Destination).Prepare(ctx, target))
	end("the end once more", true, 0, now)
	apply("a batch with the old mark", Row(2, "two"))
	target.Mark = ""
	apply("live again", Row(5000, "later"))
	now["5000"] = "later"

	begin("third")
	apply("a part of the rows", Row(2, "2"))
	now["2"] = "2"
	end("a reload that must not remove", false, 0, now)

	begin("fourth")
	for i := range 12 { // so many small batches that files are joined
		apply("small batches", Row(6000+i, fmt.Sprint(i)))
	}
	left := map[string]string{}
	for i := range 12 {
		left[fmt.Sprint(6000+i)] = fmt.Sprint(i)
	}
	end("a second reload", true, len(now), left)
	begin("fifth")
	end("a table that is empty now", true, 12, map[string]string{})
	target.Mark = ""
	must("a table that was never there", func() error {
		none := &connect.Target{Schema: schema, Name: "none", Keys: target.Keys}
		mark, err := dest.StartReload(ctx, none, "x")
		if err == nil && mark != "" {
			_, err = dest.EndReload(ctx, none, mark, true)
		}
		return err
	}())
}
