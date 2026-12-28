package motherduck

import (
	"context"
	"fmt"
	"testing"

	"dcraft/platform/internal/connect"
)

// Not a measurement of MotherDuck: it shows how the time of a batch grows in DuckDB on this computer.
func BenchmarkBatch(b *testing.B) {
	open := server(b)
	d, ctx := open(), context.Background()
	defer d.Close()
	target := &connect.Target{Schema: "cdc_trial", Name: "speed", Keys: []string{"id"}, Columns: []connect.Column{{Name: "id", Type: connect.Long}, {Name: "mail", Type: connect.String}}}
	if err := d.Prepare(ctx, target); err != nil {
		b.Fatal(err)
	}
	next := 0
	for _, size := range []int{5_000, 100_000} {
		b.Run(fmt.Sprint(size), func(b *testing.B) {
			for b.Loop() {
				rows := make([]connect.Row, size)
				for i := range rows {
					id := int64(next)
					if i%2 == 0 {
						id = int64(next / 2)
					}
					rows[i], next = connect.Row{Key: []any{id}, Values: []any{id, fmt.Sprint("m", next)}}, next+1
				}
				seen, unique := map[any]bool{}, rows[:0]
				for _, r := range rows {
					if !seen[r.Key[0]] {
						seen[r.Key[0]], unique = true, append(unique, r)
					}
				}
				if err := d.Apply(ctx, target, unique); err != nil {
					b.Fatal(err)
				}
			}
			b.ReportMetric(float64(b.N*size)/b.Elapsed().Seconds(), "changes/s")
		})
	}
}
