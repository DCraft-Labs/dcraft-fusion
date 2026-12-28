package appkit

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// list is a system with numbered rows. short is a page that has only one row although others follow.
type list struct {
	rows, size, short int
	large             int // the page whose answer is large
	mu                sync.Mutex
	asked             []int
	now, most         atomic.Int32
}

func (l *list) fetch(ctx context.Context, at any, limit int64) (Page, error) {
	from := 0
	if at != nil {
		from = at.(int)
	}
	l.most.Store(max(l.most.Load(), l.now.Add(1)))
	defer l.now.Add(-1)
	l.mu.Lock()
	l.asked = append(l.asked, from)
	l.mu.Unlock()
	time.Sleep(2 * time.Millisecond)
	p, n := Page{Size: 1}, l.size
	if l.large > 0 && from == l.large {
		if p.Size = aheadCap + 1; limit > 0 {
			return Page{}, fmt.Errorf("page: %w", ErrTooLarge)
		}
	}
	if l.short > 0 && from == l.short {
		n = 1
	}
	for i := from; i < min(from+n, l.rows); i++ {
		p.Rows = append(p.Rows, map[string]any{"id": i})
	}
	if len(p.Rows) > 0 {
		p.Next = from + len(p.Rows)
	}
	return p, ctx.Err()
}

func TestPagesComeWholeAndInOrder(t *testing.T) {
	for _, c := range []struct {
		name   string
		l      *list
		atOnce int
	}{
		{"one after another", &list{rows: 95, size: 10}, 1},
		{"many at once", &list{rows: 395, size: 10}, 8},
		{"a short page in the middle", &list{rows: 395, size: 10, short: 100}, 8},
		{"a large page in the middle", &list{rows: 395, size: 10, large: 100}, 8},
		{"nothing", &list{size: 10}, 8},
	} {
		t.Run(c.name, func(t *testing.T) {
			var got []int
			err := Pages{Most: 1000, AtOnce: c.atOnce, Fetch: c.l.fetch,
				Guess: func(p Page, n int) any { return p.Next.(int) + n*len(p.Rows) },
				Take: func(rows []map[string]any, _ any) error {
					for _, row := range rows {
						got = append(got, row["id"].(int))
					}
					return nil
				}}.Read(context.Background(), nil)
			want := make([]int, 0, c.l.rows)
			for i := range c.l.rows {
				want = append(want, i)
			}
			if err != nil || !slices.Equal(got, want) {
				t.Fatalf("%v, rows %v", err, got)
			}
			if most := int(c.l.most.Load()); most > c.atOnce || c.atOnce > 1 && c.l.rows > 100 && most < 4 {
				t.Errorf("%d requests ran at once", most)
			}
			if c.l.now.Load() != 0 {
				t.Error("a request still runs")
			}
		})
	}
}

func TestALookCostsOneRequest(t *testing.T) {
	l, enough := &list{rows: 100, size: 10}, errors.New("enough")
	err := Pages{Most: 10, AtOnce: 8, Fetch: l.fetch, Take: func([]map[string]any, any) error { return enough }}.Read(context.Background(), nil)
	if err != enough || len(l.asked) != 1 {
		t.Errorf("%v after %d requests", err, len(l.asked))
	}
}

func TestPagesThatDoNotEnd(t *testing.T) {
	take := func([]map[string]any, any) error { return nil }
	circle := Pages{Most: 10, Take: take, Fetch: func(context.Context, any, int64) (Page, error) { return Page{Next: "a"}, nil }}
	if err := circle.Read(context.Background(), nil); err != ErrCircle {
		t.Error(err)
	}
	if err := (Pages{Most: 5, Take: take, Fetch: (&list{rows: 100, size: 10}).fetch}).Read(context.Background(), nil); err != ErrEndless {
		t.Error(err)
	}
}

func TestAPageThatFailsComesAfterThoseBeforeIt(t *testing.T) {
	broken, rows := errors.New("broken"), 0
	l := &list{rows: 1000, size: 10}
	err := Pages{Most: 100, AtOnce: 8, Guess: func(p Page, n int) any { return p.Next.(int) + n*len(p.Rows) },
		Fetch: func(ctx context.Context, at any, limit int64) (Page, error) {
			if at != nil && at.(int) >= 500 {
				return Page{}, broken
			}
			return l.fetch(ctx, at, limit)
		},
		Take: func(got []map[string]any, _ any) error { rows += len(got); return nil }}.Read(context.Background(), nil)
	if err != broken || rows != 500 {
		t.Errorf("%v after %d rows", err, rows)
	}
}
