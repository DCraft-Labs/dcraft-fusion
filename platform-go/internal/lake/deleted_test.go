package lake_test

import (
	"context"
	"fmt"
	"maps"
	"math/rand/v2"
	"testing"

	"dcraft/platform/internal/lake"
	"dcraft/platform/internal/lake/laketest"
	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/iceberg-go"
)

func read(t *testing.T, tbl *lake.Table, room lake.Room) map[string]string {
	t.Helper()
	ctx, got := context.Background(), map[string]string{}
	files, _, err := tbl.Files(ctx)
	if err != nil {
		t.Fatal(err)
	}
	tasks := files.Tasks()
	rows, err := tbl.Rows(ctx, files, tasks, room)
	if err != nil {
		t.Fatal(err)
	}
	err = rows.Each(ctx, tasks, nil, func(rec arrow.RecordBatch) error {
		ids, vals := rec.Column(0), rec.Column(1).(*array.String)
		for i := range ids.Len() {
			if _, twice := got[ids.ValueStr(i)]; twice {
				return fmt.Errorf("key %s twice", ids.ValueStr(i))
			}
			got[ids.ValueStr(i)] = vals.Value(i)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return got
}

// The rows must be the same whether all keys fit in memory, few do or hardly any, and whatever kinds of deletes there are.
func TestRowsWithMoreDeletesThanFit(t *testing.T) {
	for _, c := range []struct {
		version int
		mixed   bool // deletion vectors and equality deletes for the same files
	}{{2, false}, {3, false}, {3, true}} {
		w, r := laketest.New(t, c.version), rand.New(rand.NewPCG(7, uint64(c.version)))
		w.Equality = true
		for i := range 8 {
			if c.mixed {
				w.Equality = i%3 != 0
			}
			if err := w.Batch(r, 800, 1500); err != nil {
				t.Fatal(err)
			}
		}
		tbl := w.Table(t)
		for _, keys := range []int64{1 << 30, 2000, 50} {
			if got := read(t, tbl, lake.Room{Keys: keys, Filter: 1 << 20, Dir: t.TempDir()}); !maps.Equal(got, w.Model) {
				t.Fatalf("format %d, mixed %v, room for %d keys: %d rows, want %d", c.version, c.mixed, keys, len(got), len(w.Model))
			}
		}
		// A filter that is far too small lets everything through, but changes no result.
		if got := read(t, tbl, lake.Room{Keys: 100, Filter: 64}); !maps.Equal(got, w.Model) {
			t.Fatalf("format %d with a small filter: %d rows, want %d", c.version, len(got), len(w.Model))
		}
	}
}

func TestBefore(t *testing.T) {
	bound := func(l iceberg.Literal) []byte {
		b, err := l.MarshalBinary()
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	long, small := bound(iceberg.NewLiteral(int64(300))), bound(iceberg.NewLiteral(int32(-5)))
	p := iceberg.PrimitiveTypes
	for i, c := range []struct {
		typ  iceberg.Type
		a, b []byte
		want bool
	}{
		{p.Int64, small, long, true}, {p.Int64, long, small, false}, {p.Int64, nil, long, false}, {p.Int64, small, nil, false},
		{p.String, []byte("a"), []byte("b"), true}, {p.String, []byte("b"), []byte("a"), false}, {p.String, nil, []byte("a"), false},
		{p.Float64, bound(iceberg.NewLiteral(1.0)), bound(iceberg.NewLiteral(2.0)), false},
	} {
		if got := lake.Before(c.typ, c.a, c.b); got != c.want {
			t.Errorf("%d: %v", i, got)
		}
	}
}
