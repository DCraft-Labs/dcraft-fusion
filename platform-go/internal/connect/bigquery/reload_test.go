package bigquery

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"dcraft/platform/internal/connect"
	"dcraft/platform/internal/connect/warehouse/trial"
)

// The stand-in answers every query with the key (1, a'\b). Whether BigQuery finds the right rows
// shows TestOnServer.
func TestReload(t *testing.T) {
	ctx, stop := context.WithTimeout(context.Background(), 30*time.Second)
	defer stop()
	d, w, calls := testServer(t)
	target := trial.Target("dw", "orders")
	for _, c := range target.Columns {
		w.known = append(w.known, name(c.Name))
	}
	only := &connect.Target{Schema: "dw", Name: "orders", Keys: target.Keys}
	if mark, err := d.StartReload(ctx, only, "x0"); err != nil || mark != "" {
		t.Fatal("a table that is gone has no old rows", mark, err)
	}
	ok := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	ok(d.Prepare(ctx, target))
	ok(d.Apply(ctx, target, []connect.Row{trial.Row(1, "one")}))
	for _, id := range []string{"x1", "x2"} { // the second time after a kill
		mark, err := d.StartReload(ctx, only, id)
		if err != nil || mark != id {
			t.Fatal(mark, err)
		}
		target.Mark = mark
	}
	made, dropped := 0, 0
	for _, c := range *calls {
		if strings.HasPrefix(c, "POST") && strings.Contains(c, "orders__cdc_reload_") {
			made++
		}
		if strings.HasPrefix(c, "DELETE") && strings.Contains(c, "orders__cdc_reload_x1") {
			dropped++
		}
	}
	if made != 2 || dropped != 1 {
		t.Fatalf("%d tables made, %d dropped", made, dropped)
	}
	w.sent = nil
	ok(d.Apply(ctx, target, []connect.Row{trial.Row(2, "two"), trial.Row(3, "three"), trial.Gone(4)}))
	if want := []string{"orders__cdc_reload_x2 2", "orders 3"}; !slices.Equal(w.sent, want) { // the keys first
		t.Fatalf("sent %v", w.sent)
	}
	w.sent = nil
	if n, err := d.EndReload(ctx, only, "x2", true); err != nil || n != 1 || w.rows["1"] != nil || !slices.Equal(w.sent, []string{"orders 1"}) {
		t.Fatal(n, err, w.rows, w.sent)
	}
	all := strings.Join(*calls, "\n")
	if want := "WHERE NOT EXISTS (SELECT 1 FROM `proj.dw.orders__cdc_reload_x2` AS w WHERE w.`id` = t.`id` AND w.`Part _x` = t.`Part _x`)"; !strings.Contains(strings.ReplaceAll(all, `\u0026`, "&"), want) {
		t.Fatalf("the calls were %s", all)
	}
	w.sent = nil
	if n, err := d.EndReload(ctx, only, "x2", true); err != nil || n != 0 || len(w.sent) > 0 {
		t.Fatal("a reload that has ended must remove nothing", n, err, w.sent)
	}
	ok(d.Apply(ctx, target, []connect.Row{trial.Row(5, "five")})) // comes once more after the end
	if !slices.Equal(w.sent, []string{"orders 1"}) {
		t.Fatalf("sent %v", w.sent)
	}
}
