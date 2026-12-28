package delta

import (
	"context"
	"reflect"
	"strings"
	"testing"

	"dcraft/platform/internal/connect"
)

// Every call to the storage fails once during a reload, before or after it did its work. What
// failed is done again on a new destination, as the base does it.
func TestReloadCrashAnywhere(t *testing.T) {
	ctx := context.Background()
	run := func(failAt int, after bool) int {
		m, target := newRAM(), simple("t")
		d := m.destination()
		ok(t, d.Prepare(ctx, target))
		for n := range 9 { // enough files to be joined
			ok(t, d.Apply(ctx, target, []connect.Row{row(n, "old")}))
		}
		m.calls, m.failAt, m.after = 0, failAt, after
		again := func(step func() error) {
			t.Helper()
			for try := 0; ; try++ {
				err := step()
				if err == nil {
					return
				}
				if try > 1 || !strings.Contains(err.Error(), "broken") && !strings.Contains(err.Error(), "gone") {
					t.Fatalf("call %d (after %v): %v", failAt, after, err)
				}
				_ = d.Close()
				d = m.destination()
			}
		}
		again(func() (err error) {
			target.Mark, err = d.StartReload(ctx, target, "r")
			return err
		})
		for n := 3; n < 13; n++ {
			again(func() error { return d.Apply(ctx, target, []connect.Row{row(n, "new"), gone1(n - 1)}) })
		}
		again(func() error { _, err := d.EndReload(ctx, target, target.Mark, true); return err })
		calls := m.calls
		m.failAt = 0
		if got := mails(t, d, target); !reflect.DeepEqual(got, map[string]string{"12": "new"}) {
			t.Fatalf("call %d (after %v): there is %v", failAt, after, got)
		}
		_ = d.Close()
		return calls
	}
	all := run(0, false)
	for n := 1; n <= all; n++ {
		run(n, false)
		run(n, true)
	}
}

// Files of another program from the time of the reload could hold old rows or new ones.
func TestReloadWithAnotherProgram(t *testing.T) {
	ctx, d, target := context.Background(), newRAM().destination(), simple("t")
	defer d.Close()
	ok(t, d.Prepare(ctx, target))
	ok(t, d.Apply(ctx, target, []connect.Row{row(1, "old")}))
	mark, err := d.StartReload(ctx, target, "r")
	ok(t, err)
	x, err := d.table(target)
	ok(t, err)
	ok(t, x.change(ctx, "WRITE", func() ([]action, error) {
		var out []action
		for _, f := range x.snap.files {
			other := *f
			other.Path = "part-00000-other.snappy.parquet"
			out = append(out, action{Add: &other}, removal(f, true))
		}
		return out, nil
	}))
	if n, err := d.EndReload(ctx, target, mark, true); err == nil || n != 0 || !strings.Contains(err.Error(), "another program") {
		t.Fatal(n, err)
	}
	for path, want := range map[string]string{fileName("1", ""): "/true", fileName("1", "a-1"): "a-1/true", "x.snappy.parquet": "/false", "dir=1/" + fileName("2", "b"): "b/true"} {
		mark, own := markOf(path)
		if got := mark + map[bool]string{true: "/true", false: "/false"}[own]; got != want {
			t.Errorf("%s: %s", path, got)
		}
	}
}
