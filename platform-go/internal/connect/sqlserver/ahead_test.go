package sqlserver

import (
	"context"
	"errors"
	"math/rand/v2"
	"sync"
	"testing"
	"time"

	"dcraft/platform/internal/connect"
)

func place(n int) (l lsn) {
	l[8], l[9] = byte(n>>8), byte(n)
	return l
}

func TestSpreadLeavesNoHole(t *testing.T) {
	for _, many := range []int{1, 2, 31, 32, 33, 500} {
		times := map[lsn]int64{}
		for i := range many + 10 {
			times[place(100+i)] = 1
		}
		a := newAhead(place(50), place(2000))
		end, ok := a.spread(place(109), times)
		if !ok || end != place(110) || a.parts[0].to != place(109) {
			t.Fatal(many, ok, end, a.parts[0].to)
		}
		if len(a.parts) > mostParts+1 {
			t.Fatal(many, len(a.parts))
		}
		for i := 1; i < len(a.parts); i++ {
			if a.parts[i].from != a.parts[i-1].to.next() {
				t.Fatalf("%d: part %d begins at %x, the one before ends at %x", many, i, a.parts[i].from, a.parts[i-1].to)
			}
		}
		if a.parts[len(a.parts)-1].to != place(2000) {
			t.Fatal(many, "the end of the window is not read")
		}
		if _, ok := a.spread(place(3000), times); ok {
			t.Fatal("nothing is left after the last transaction")
		}
	}
}

func filled(parts, pages int) (*ahead, []int) {
	a, want := newAhead(lsn{}, lsn{}), []int{}
	for n := range parts {
		if n > 0 {
			a.parts = append(a.parts, &part{})
		}
		for i := range pages {
			want = append(want, n*1000+i)
		}
	}
	return a, want
}

func rowsOf(n int) page {
	return page{rows: []connect.Change{{TS: int64(n)}}, size: aheadBytes/5 + 1}
}

func TestPagesComeInTheOrderOfTheLog(t *testing.T) {
	a, want := filled(9, 11)
	ctx, stop := context.WithTimeout(context.Background(), 10*time.Second)
	defer stop()
	defer context.AfterFunc(ctx, a.wake)()
	var all sync.WaitGroup
	read := func(n int) {
		for i := range 11 {
			time.Sleep(rand.N(200 * time.Microsecond))
			if err := a.put(ctx, n, rowsOf(n*1000+i)); err != nil {
				t.Error(err)
			}
		}
		a.finish(n, nil)
	}
	all.Go(func() { read(0) })
	for range readers {
		all.Go(func() {
			for n, _, ok := a.claim(); ok; n, _, ok = a.claim() {
				read(n)
			}
		})
	}
	for _, w := range want {
		p, err := a.take(ctx)
		if err != nil || p.rows[0].TS != int64(w) {
			t.Fatal(w, p, err)
		}
	}
	if p, err := a.take(ctx); err != nil || len(p.rows) != 0 {
		t.Fatal(p, err)
	}
	all.Wait()
	if a.rows != 0 || a.size != 0 {
		t.Fatal(a.rows, a.size)
	}
}

func TestAPartThatFailsEndsAfterThePartsBeforeIt(t *testing.T) {
	a, _ := filled(3, 0)
	bad, ctx := errors.New("bad"), context.Background()
	a.finish(1, bad)
	_ = a.put(ctx, 0, rowsOf(1))
	a.finish(0, nil)
	if p, err := a.take(ctx); err != nil || len(p.rows) != 1 {
		t.Fatal(p, err)
	}
	if _, err := a.take(ctx); !errors.Is(err, bad) {
		t.Fatal(err)
	}
}

func TestWaitingEndsWithTheContext(t *testing.T) {
	a, _ := filled(2, 0)
	ctx, stop := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer stop()
	defer context.AfterFunc(ctx, a.wake)()
	for i := range 5 {
		_ = a.put(ctx, 1, rowsOf(i))
	}
	if err := a.put(ctx, 1, rowsOf(9)); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal(err)
	}
	if _, err := a.take(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal(err)
	}
}

func TestSpanFollowsTheRows(t *testing.T) {
	for _, x := range [][3]int{{1000, 0, 2000}, {mostTx, 10, mostTx}, {1000, windowRows, 1000}, {1000, 100_000_000, 250}, {1, 100_000_000, 1}} {
		if got := nextSpan(x[0], x[1]); got != x[2] {
			t.Error(x, got)
		}
	}
}
