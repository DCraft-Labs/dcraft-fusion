package connect

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"dcraft/platform/internal/cp"
)

// busy is a destination with work of its own.
type busy struct {
	*memory
	left   int
	worked int
	err    error
}

func (b *busy) Work(context.Context) (bool, error) {
	b.worked++
	b.left--
	return b.left > 0, b.err
}

func choreRun(t *testing.T, dest Destination, answer func() (int, string), look, most time.Duration) error {
	b := newBench(t)
	plane := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.Contains(r.URL.Path, "/connect/destinations/") {
			_, _ = w.Write([]byte("{}"))
			return
		}
		code, secret := answer()
		w.WriteHeader(code)
		_ = json.NewEncoder(w).Encode(map[string]any{"connector_type": "chores", "settings": map[string]any{"a": secret}})
	}))
	defer plane.Close()
	theChores = dest
	ctx, stop := context.WithTimeout(context.Background(), most)
	defer stop()
	d := &delivery{w: &Writer{CP: cp.New(plane.URL, "x"), Redis: b.rdb, Batch: 10, Wait: 1, Look: look}, conn: "c", log: slog.New(slog.DiscardHandler)}
	return d.run(ctx, func() {})
}

var theChores Destination

func init() {
	RegisterDestination("chores", func(context.Context, Settings) (Destination, error) { return theChores, nil })
}

func same() (int, string) { return http.StatusOK, "1" }

func TestWorkBetweenBatches(t *testing.T) {
	one := &busy{memory: &memory{rows: map[string]Row{}}, left: 3}
	if err := choreRun(t, one, same, 0, 4*time.Second); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal(err)
	}
	if one.worked != 3 { // at once while there is more, and then not for ten seconds
		t.Fatalf("worked %d times", one.worked)
	}
	one.err = errors.New("no")
	if err := choreRun(t, one, same, 0, 4*time.Second); !errors.Is(err, one.err) {
		t.Fatal(err)
	}
}

func TestChangedSettings(t *testing.T) {
	mem, asked := &memory{rows: map[string]Row{}}, 0
	later := func(code int, secret string) func() (int, string) {
		asked = 0
		return func() (int, string) {
			if asked++; asked < 3 {
				return http.StatusOK, "1"
			}
			return code, secret
		}
	}
	if err := choreRun(t, mem, later(http.StatusOK, "2"), time.Millisecond, 10*time.Second); err != errChanged {
		t.Fatal(err)
	}
	if err := choreRun(t, mem, later(http.StatusNotFound, ""), time.Millisecond, 10*time.Second); err != errChanged {
		t.Fatal(err)
	}
	if err := choreRun(t, mem, later(http.StatusBadGateway, ""), time.Millisecond, 3*time.Second); !errors.Is(err, context.DeadlineExceeded) || asked < 4 {
		t.Fatal(err, asked) // the present settings stay
	}
}
