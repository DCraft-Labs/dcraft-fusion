package connect

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"dcraft/platform/internal/cp"
)

var testKey = []byte(strings.Repeat("k", 32))

func TestPersonTexts(t *testing.T) {
	for _, c := range []struct {
		kind string
		v    any
		want string
	}{
		{String, "  A@B.c ", "a@b.c"}, {String, "1.0", "1.0"}, {String, "1e3", "1e3"}, {Long, int64(7), "7"},
		{Double, 7.0, "7"}, {Double, 7.5, "7.5"}, {Decimal, "7.00", "7"}, {Decimal, "7.10", "7.10"},
		{Decimal, "12345678901234567890123.0", "12345678901234567890123"}, {Decimal, "7e0", "7"},
		{Binary, []byte("ab"), "ywi="}, {Binary, []byte("ab"), "6162"}, {Binary, []byte("ab\x00"), "ab"},
		{Binary, []byte("0123456789abcdef"), "30313233-3435-3637-3839-616263646566"},
	} {
		found := false
		for _, text := range PersonTexts(c.kind, c.v) {
			found = found || text == c.want
		}
		if !found {
			t.Errorf("%s %v gives %v, not %q", c.kind, c.v, PersonTexts(c.kind, c.v), c.want)
		}
	}
	if PersonTexts(String, nil) != nil {
		t.Error("an empty value is nobody")
	}
}

// listServer answers like the control plane. field "" stands for a column that is not known any more.
func listServer(t *testing.T, field string, down *atomic.Bool, held *atomic.Int64, persons ...string) *erasedPeople {
	hashes := []string{}
	for _, p := range persons {
		hashes = append(hashes, PersonHash(testKey, p))
	}
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case down.Load():
			w.WriteHeader(500)
		case strings.HasSuffix(r.URL.Path, "/held"):
			var in struct {
				Held []struct{ Count int64 }
			}
			_ = json.NewDecoder(r.Body).Decode(&in)
			for _, h := range in.Held {
				held.Add(h.Count)
			}
			w.WriteHeader(204)
		default:
			table := map[string]any{"person_field": nil, "people": hashes}
			if field != "" {
				table["person_field"] = field
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"valid_for_seconds": 150, "tables": map[string]any{"d.t": table}})
		}
	}))
	t.Cleanup(s.Close)
	return &erasedPeople{cp: cp.New(s.URL, "x"), conn: "c", key: testKey}
}

func TestKeepOut(t *testing.T) {
	var down atomic.Bool
	var held atomic.Int64
	p := listServer(t, "MAIL", &down, &held, "gone@x.io")
	tb := &Target{Schema: "D", Name: "T", Keys: []string{"id"}, Columns: []Column{{Name: "id", Type: Long}, {Name: "mail", Type: String}}}
	rows := []Row{
		{Key: []any{int64(1)}, Values: []any{int64(1), " GONE@x.io"}},
		{Key: []any{int64(2)}, Values: []any{int64(2), "stays@x.io"}},
		{Key: []any{int64(3)}, Delete: true},
	}
	out, err := p.keepOut(context.Background(), tb, rows)
	if err != nil || len(out) != 3 || !out[0].Delete || out[0].Values != nil || out[1].Delete || !out[2].Delete || held.Load() != 1 {
		t.Fatalf("got %+v, held %d, %v", out, held.Load(), err)
	}

	// The person is the key: nothing is left to delete.
	byKey := &Target{Schema: "D", Name: "T", Keys: []string{"mail"}, Columns: []Column{{Name: "mail", Type: String}}}
	out, err = p.keepOut(context.Background(), byKey, []Row{{Key: []any{"gone@x.io"}, Values: []any{"gone@x.io"}}, {Key: []any{"b"}, Values: []any{"b"}}})
	if err != nil || len(out) != 1 || out[0].Key[0] != "b" {
		t.Fatalf("got %+v, %v", out, err)
	}

	// A list of people loses only the erased one, and the row that came in is not changed.
	list := &Target{Schema: "D", Name: "T", Keys: []string{"id"}, Columns: []Column{{Name: "id", Type: Long}, {Name: "mail", Type: List}}}
	in := []Row{{Key: []any{int64(1)}, Values: []any{int64(1), json.RawMessage(`["a@x.io","Gone@x.io"]`)}}}
	values := in[0].Values
	out, err = p.keepOut(context.Background(), list, in)
	if err != nil || string(out[0].Values[1].(json.RawMessage)) != `["a@x.io"]` || len(string(values[1].(json.RawMessage))) < 15 {
		t.Fatalf("got %+v, %v", out, err)
	}

	var fatal interface{ Error() string }
	unknown := listServer(t, "", &down, &held, "gone@x.io")
	if _, err = unknown.keepOut(context.Background(), tb, rows); !errors.As(err, &fatal) || !strings.Contains(err.Error(), "not in the rows") {
		t.Fatalf("an unknown column must stop the writer, got %v", err)
	}
	noKey := listServer(t, "mail", &down, &held, "gone@x.io")
	noKey.key = nil
	if _, err = noKey.keepOut(context.Background(), tb, rows); err == nil {
		t.Fatal("without the key nothing may be written")
	}
	down.Store(true)
	p.asked = time.Now().Add(-time.Minute) // the list is still valid for a while
	if _, err = p.keepOut(context.Background(), tb, nil); err != nil {
		t.Fatal(err)
	}
	p.until = time.Now()
	if _, err = p.keepOut(context.Background(), tb, nil); err == nil || strings.Contains(err.Error(), "gone@") {
		t.Fatalf("an old list must stop the writer, got %v", err)
	}
}

func TestAlone(t *testing.T) {
	ctx := context.Background()
	l := laneOf("alone-a")
	if err := l.enter(ctx); err != nil {
		t.Fatal(err)
	}
	before, ran := l.now(), make(chan error, 1)
	go func() {
		ran <- Alone(ctx, []string{"alone-b", "alone-a", "alone-a"}, func(context.Context) error { return nil })
	}()
	select {
	case <-ran:
		t.Fatal("it did not wait for the batch under way")
	case <-time.After(50 * time.Millisecond):
	}
	l.leave()
	if err := <-ran; err != nil {
		t.Fatal(err)
	}
	if l.now() != before+1 || laneOf("alone-b").now() != 1 {
		t.Fatal("the writers do not learn that their tables changed")
	}
	if err := l.enter(ctx); err != nil {
		t.Fatal(err)
	}
	short, stop := context.WithTimeout(ctx, 20*time.Millisecond)
	defer stop()
	if err := Alone(short, []string{"alone-a"}, func(context.Context) error { t.Error("it ran beside the writer"); return nil }); err == nil {
		t.Fatal("it must stop waiting")
	}
	l.leave()
	boom := errors.New("boom")
	if err := Alone(ctx, []string{"alone-a"}, func(context.Context) error { return boom }); !errors.Is(err, boom) || l.now() != before+2 {
		t.Fatalf("got %v; a failed erasure may have changed something too", err)
	}
}

// An erasure waits for a connection that has nothing to write, so it must ask for the list too.
func TestLookWithNothingToWrite(t *testing.T) {
	var down atomic.Bool
	var held atomic.Int64
	p := listServer(t, "mail", &down, &held, "gone@x.io")
	down.Store(true)
	p.look(context.Background()) // a failure is no reason to stop here
	if len(p.tables) != 0 {
		t.Fatal(p.tables)
	}
	down.Store(false)
	p.look(context.Background())
	if len(p.tables) != 0 {
		t.Fatal("asked again at once")
	}
	p.looked = time.Now().Add(-askAgain)
	p.look(context.Background())
	if len(p.tables) != 1 || time.Since(p.asked) > time.Minute {
		t.Fatal("the list was not loaded")
	}
	before := p.asked
	p.looked = time.Now().Add(-askAgain)
	if p.look(context.Background()); p.asked != before {
		t.Fatal("a fresh list was loaded again")
	}
}

// A table that was renamed gets its people from the control plane before its first row is written, not minutes later.
func TestAnUnknownNameLoadsTheListAgain(t *testing.T) {
	asked := 0
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/held") {
			w.WriteHeader(204)
			return
		}
		asked++
		table := map[string]any{"person_field": "mail", "people": []string{PersonHash(testKey, "gone@x.io")}}
		answer := map[string]any{"valid_for_seconds": 150, "writes": []string{"d.old"}, "tables": map[string]any{"d.old": table}}
		if asked > 1 {
			answer = map[string]any{"valid_for_seconds": 150, "writes": []string{"d.new"}, "tables": map[string]any{"d.old": table, "d.new": table}}
		}
		_ = json.NewEncoder(w).Encode(answer)
	}))
	defer s.Close()
	p := &erasedPeople{cp: cp.New(s.URL, "x"), conn: "c", key: testKey}
	write := func(name string) int {
		tb := &Target{Schema: "D", Name: name, Keys: []string{"id"}, Columns: []Column{{Name: "id", Type: Long}, {Name: "mail", Type: String}}}
		out, err := p.keepOut(t.Context(), tb, []Row{{Key: []any{int64(1)}, Values: []any{int64(1), "gone@x.io"}}})
		if err != nil {
			t.Fatal(err)
		}
		n := 0
		for _, r := range out {
			if !r.Delete {
				n++
			}
		}
		return n
	}
	if write("Old") != 0 || asked != 1 || write("New") != 0 || asked != 2 {
		t.Fatalf("a person was written, asked %d times", asked)
	}
	if write("Unknown"); write("Unknown") != 1 || asked != 3 {
		t.Fatalf("asked %d times: a name the control plane does not know is asked for once", asked)
	}
}
