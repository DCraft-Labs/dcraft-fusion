package spread

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestEachDoesEveryNumberOnce(t *testing.T) {
	for _, n := range []int{0, 1, 7, 99, 100, 101, 5003} {
		done := make([]int, n)
		Each(n, 10, func(i int) { done[i]++ })
		for i, times := range done {
			if times != 1 {
				t.Fatalf("%d of %d was done %d times", i, n, times)
			}
		}
	}
}

func TestAheadKeepsTheOrder(t *testing.T) {
	made, taken := 0, 0
	err := Ahead(context.Background(), 2, func(context.Context) (int, bool) { made++; return made, made < 100 }, func(n int) error {
		if taken++; n != taken {
			t.Fatalf("%d came as number %d", n, taken)
		}
		return nil
	})
	if err != nil || taken != 100 {
		t.Errorf("%v after %d", err, taken)
	}
}

func TestAheadStops(t *testing.T) {
	broken := errors.New("broken")
	forever := func(context.Context) (int, bool) { return 0, true }
	if err := Ahead(context.Background(), 2, forever, func(int) error { return broken }); err != broken {
		t.Error(err)
	}
	ctx, stop := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer stop()
	if err := Ahead(ctx, 1, forever, func(int) error { return nil }); !errors.Is(err, context.DeadlineExceeded) {
		t.Error(err)
	}
}

func TestPortions(t *testing.T) {
	sizes := []int{1, 1, 1, 50, 1, 200, 1}
	var got [][2]int
	_ = Portions(len(sizes), 3, 50, func(i int) int { return sizes[i] }, func(from, to int) error { got = append(got, [2]int{from, to}); return nil })
	want := [][2]int{{0, 3}, {3, 4}, {4, 6}, {6, 7}}
	if len(got) != len(want) {
		t.Fatal(got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Error(got)
		}
	}
}
