package connect

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"dcraft/platform/internal/cp"
)

// An erasure and a running writer change the same table. The rows are in a map without a lock, so
// the race detector sees it when both do so at once.
func TestErasureBesideARunningWriter(t *testing.T) {
	s := newSweeper(t)
	ctx, stop := context.WithTimeout(context.Background(), 30*time.Second)
	defer stop()
	lives, ended := 0, make(chan error, 1)
	go func() {
		for {
			d := &delivery{w: s.w, conn: "c", log: slog.New(slog.DiscardHandler)}
			lives++
			if err := d.run(ctx, func() {}); !errors.Is(err, errChanged) {
				ended <- err
				return
			}
		}
	}()
	const rounds = 20
	for i := 1; i <= rounds; i++ {
		s.send(fmt.Sprintf("live t 1 %d %d", i, 100+i))
		busy := false
		if err := Alone(ctx, []string{"other", "c", "c"}, func(context.Context) error {
			busy = true
			for k := range s.dest.rows {
				if len(k) == len("t/100") {
					delete(s.dest.rows, k)
				}
			}
			time.Sleep(5 * time.Millisecond)
			busy = false
			return nil
		}); err != nil || busy {
			t.Fatal(err, busy)
		}
	}
	key := streamPrefix() + "c"
	for {
		if g := s.rdb.XInfoGroups(ctx, key).Val(); len(g) == 1 && g[0].Lag == 0 && g[0].Pending == 0 {
			break
		} else if ctx.Err() != nil {
			t.Fatal("the writer did not come to the end")
		}
		time.Sleep(20 * time.Millisecond)
	}
	stop()
	if err := <-ended; !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	for i := 1; i <= rounds; i++ { // no change was lost when the destination was opened again
		if _, ok := s.dest.rows[fmt.Sprint("t/", i)]; !ok {
			t.Fatalf("row %d is missing", i)
		}
	}
	if lives < 2 {
		t.Fatal("the destination was not opened again after the erasure")
	}
}

// An erasure waits until every connection has asked for the list, also one without new changes.
func TestIdleConnectionAsksWhoIsErased(t *testing.T) {
	b, asked := newBench(t), 0
	plane := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/privacy/suppressed") {
			asked++
			w.WriteHeader(http.StatusInternalServerError) // it may fail: nothing is written now
			return
		}
		_, _ = w.Write([]byte(`{"connector_type": "chores", "settings": {}}`))
	}))
	defer plane.Close()
	theChores = &memory{rows: map[string]Row{}}
	ctx, stop := context.WithTimeout(context.Background(), 2*time.Second)
	defer stop()
	d := &delivery{w: &Writer{CP: cp.New(plane.URL, "x"), Redis: b.rdb, Batch: 10, Wait: 1}, conn: "c", log: slog.New(slog.DiscardHandler)}
	if err := d.run(ctx, func() {}); !errors.Is(err, context.DeadlineExceeded) || asked != 1 {
		t.Fatal(err, asked)
	}
}
