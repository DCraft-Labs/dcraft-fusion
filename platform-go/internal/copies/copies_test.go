package copies

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"

	"dcraft/platform/internal/connect"
	"dcraft/platform/internal/contract"
	"dcraft/platform/internal/cp"
	"dcraft/platform/internal/erase"
)

var key = strings.Repeat("k", 32)

const person = "secret.person@example.test"

// plane answers like the control plane and keeps everything it is told.
type plane struct {
	sync.Mutex
	hold   bool
	who    string
	hashes bool // the requests are closed, so only the hash is left
	place  map[string]any
	ledger []string

	column   string // the person key; empty: MAIL
	optional bool   // that column may be missing
}

func (p *plane) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	p.Lock()
	defer p.Unlock()
	switch {
	case strings.HasSuffix(r.URL.Path, "/person"):
		if p.hold {
			w.WriteHeader(http.StatusLocked)
			return
		}
		one := map[string]any{"erasure_request_id": "r1", "person_hash": erase.Hash([]byte(key), p.who)}
		if !p.hashes {
			one["person"] = p.who
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"people": []any{one}, "person_key": cmp.Or(p.column, "MAIL"), "column_may_be_missing": p.optional, "key_check": erase.Hash([]byte(key), "key check")})
	case strings.HasSuffix(r.URL.Path, "/copy"):
		_ = json.NewEncoder(w).Encode(p.place)
	case strings.HasSuffix(r.URL.Path, "/evidence"):
		var in map[string]any
		_ = json.NewDecoder(r.Body).Decode(&in)
		raw, _ := json.Marshal(in)
		p.ledger = append(p.ledger, string(raw))
		w.WriteHeader(204)
	}
}

type fake struct {
	left   []string
	fail   error
	closed int
	during func()
}

func (f *fake) Close() error { f.closed++; return nil }
func (f *fake) Erase(_ context.Context, _ *connect.Target, _ string, values []string) (n int64, err error) {
	if f.during != nil {
		f.during()
	}
	var kept []string
	for _, v := range f.left {
		if slices.ContainsFunc(values, func(w string) bool { return strings.EqualFold(v, w) }) {
			n++
		} else {
			kept = append(kept, v)
		}
	}
	f.left = kept
	return n, f.fail
}

type lister struct{ *fake }

func (l lister) Values(_ context.Context, _ *connect.Target, _ string, each func(string) error) error {
	for _, v := range l.left {
		if err := each(v); err != nil {
			return err
		}
	}
	return nil
}

func setup(t *testing.T, c copyOf) (*plane, *runner, *contract.Job) {
	t.Setenv("PERSON_HASH_KEY", key)
	p := &plane{who: person, place: map[string]any{"kind": "fake", "schema": "d", "table": "t", "keys": []string{"id"}, "connections": []string{"c1"},
		"columns": []map[string]any{{"name": "id", "type": "long"}, {"name": "mail", "type": "string"}}}}
	s := httptest.NewServer(p)
	t.Cleanup(s.Close)
	ref := "d.t"
	return p, &runner{cp: cp.New(s.URL, "x"), open: func(context.Context, *place) (copyOf, error) { return c, nil }},
		&contract.Job{ID: "j1", TableRef: &ref, Attempt: 1}
}

func TestEraseThenVerify(t *testing.T) {
	f := &fake{left: []string{person, strings.ToUpper(person), "other@example.test"}}
	p, r, job := setup(t, lister{f})
	out, err := r.guarded(r.verify)(context.Background(), job)
	if err != nil || *out.(*result).Found != 2 || out.(*result).ValuesRead != 3 {
		t.Fatalf("before: %+v, %v", out, err)
	}
	if out, err = r.guarded(r.erase)(context.Background(), job); err != nil || out.(*result).RowsRemoved != 2 {
		t.Fatalf("erase: %+v, %v", out, err)
	}
	if len(p.ledger) != 1 || strings.Contains(p.ledger[0], "secret") || !strings.Contains(p.ledger[0], `"rows":2`) {
		t.Fatalf("ledger: %v", p.ledger)
	}
	if out, err = r.guarded(r.verify)(context.Background(), job); err != nil || *out.(*result).Found != 0 || out.(*result).ValuesRead != 1 {
		t.Fatalf("after: %+v, %v", out, err)
	}
	if f.closed != 3 {
		t.Fatalf("closed %d times", f.closed)
	}
}

func TestVerifyWithoutAList(t *testing.T) {
	f := &fake{left: []string{person}}
	p, r, job := setup(t, f)
	for _, want := range []int64{1, 0} { // what the second erasure finds counts as found, and is recorded
		out, err := r.guarded(r.verify)(context.Background(), job)
		if err != nil || *out.(*result).Found != want {
			t.Fatalf("got %+v, %v", out, err)
		}
	}
	if len(p.ledger) != 1 {
		t.Fatalf("ledger: %v", p.ledger)
	}
}

func TestStopsAndHides(t *testing.T) {
	f := &fake{left: []string{person}, fail: errors.New("cannot delete " + strings.ToUpper(person))}
	p, r, job := setup(t, f)
	if _, err := r.guarded(r.erase)(context.Background(), job); err == nil || strings.Contains(strings.ToLower(err.Error()), "secret") {
		t.Fatalf("got %v", err)
	}
	if len(p.ledger) != 1 { // the row was gone before it failed
		t.Fatalf("ledger: %v", p.ledger)
	}
	f.during = func() { panic("while reading " + person) }
	if _, err := r.guarded(r.erase)(context.Background(), job); err == nil || strings.Contains(err.Error(), "secret") {
		t.Fatalf("got %v", err)
	}

	f.during, f.fail, f.left = nil, nil, []string{person}
	p.hold = true
	if _, err := r.guarded(r.erase)(context.Background(), job); err == nil || len(f.left) != 1 {
		t.Fatalf("a legal hold was ignored: %v", err)
	}
	p.hold = false
	p.place["columns"] = []any{}
	if out, err := r.guarded(r.verify)(context.Background(), job); err != nil || !out.(*result).NeverLoaded || len(f.left) != 1 {
		t.Fatalf("got %+v, %v", out, err)
	}
	p.place["columns"] = []map[string]any{{"name": "id", "type": "long"}}
	if _, err := r.guarded(r.erase)(context.Background(), job); err == nil || !strings.Contains(err.Error(), "no column") {
		t.Fatalf("got %v", err)
	}
}

// A hold that is placed while we wait for the writer must stop the erasure.
func TestHoldWhileWaiting(t *testing.T) {
	f := &fake{left: []string{person}}
	p, r, job := setup(t, f)
	inside, release, done := make(chan struct{}), make(chan struct{}), make(chan error, 1)
	go func() {
		_ = connect.Alone(context.Background(), []string{"c1"}, func(context.Context) error { close(inside); <-release; return nil })
	}()
	<-inside
	go func() { _, err := r.guarded(r.erase)(context.Background(), job); done <- err }()
	p.Lock()
	p.hold = true
	p.Unlock()
	close(release)
	if err := <-done; err == nil || len(f.left) != 1 {
		t.Fatalf("erased in spite of the hold: %v", err)
	}
}

func TestIsPerson(t *testing.T) {
	const id = "7c9e6679-7425-40de-944b-e07fc1f90ae7"
	for _, c := range []struct {
		kind, stored, person string
		want                 bool
	}{
		{connect.String, " A@b.C", "a@b.c", true}, {connect.Decimal, "7.00", "7", true}, {connect.Decimal, "007.50", "7.5", true},
		{connect.Binary, "\x7c\x9e\x66\x79\x74\x25\x40\xde\x94\x4b\xe0\x7f\xc1\xf9\x0a\xe7", id, true}, {connect.Binary, "7C9E6679742540DE944BE07FC1F90AE7", id, true}, // ClickHouse, Snowflake
		{connect.Binary, "fJ5meXQlQN6US+B/wfkK5w==", id, true}, {connect.Binary, "[124 158 102 121 116 37 64 222 148 75 224 127 193 249 10 231]", id, true}, // Qdrant, Delta
		{connect.Binary, "[124 158 102 121 116 37 64 222 148 75 224 127 193 249 10 232]", id, false}, {connect.Binary, "[1 300]", id, false},
		{connect.String, "7.00", "7", false}, {connect.String, "ab", "a", false},
	} {
		f := &fake{left: []string{c.stored}}
		p, r, job := setup(t, lister{f})
		p.who = c.person
		p.place["columns"] = []map[string]any{{"name": "id", "type": "long"}, {"name": "mail", "type": c.kind}}
		out, err := r.guarded(r.verify)(context.Background(), job)
		if err != nil || (*out.(*result).Found == 1) != c.want {
			t.Errorf("%+v", c)
		}
	}
}

// The destination compares texts, and 7.00 is not the text 7: the stored spelling has to be found first.
func TestErasesWhatIsWrittenInAnotherWay(t *testing.T) {
	const id = "7c9e6679-7425-40de-944b-e07fc1f90ae7"
	for _, c := range []struct{ kind, stored, person string }{
		{connect.Decimal, "7.00", "7"}, {connect.Binary, "[124 158 102 121 116 37 64 222 148 75 224 127 193 249 10 231]", id},
		{connect.String, "7C9E6679742540DE944BE07FC1F90AE7", id}, {connect.String, "jose\u0301", "jos\u00e9"},
	} {
		f := &fake{left: []string{c.stored, "other"}}
		p, r, job := setup(t, lister{f})
		p.who = c.person
		p.place["columns"] = []map[string]any{{"name": "id", "type": "long"}, {"name": "mail", "type": c.kind}}
		out, err := r.guarded(r.erase)(context.Background(), job)
		if err != nil || out.(*result).RowsRemoved != 1 || len(f.left) != 1 {
			t.Errorf("%s %s: %+v, %v", c.kind, c.stored, out, err)
		}
	}
	// 7 would be erased, but could not be kept out: only a hash of "7.0" is on the list.
	p, r, job := setup(t, lister{&fake{left: []string{"7.00"}}})
	p.who = "7.0"
	p.place["columns"] = []map[string]any{{"name": "id", "type": "long"}, {"name": "mail", "type": connect.Decimal}}
	if _, err := r.guarded(r.erase)(context.Background(), job); err == nil || !strings.Contains(err.Error(), "plain number") {
		t.Fatalf("got %v", err)
	}
}

func TestOnlyTheHashIsLeft(t *testing.T) {
	f := &fake{left: []string{strings.ToUpper(person), " " + person, "other@example.test"}}
	p, r, job := setup(t, lister{f})
	p.hashes = true
	out, err := r.guarded(r.erase)(context.Background(), job)
	if err != nil || out.(*result).RowsRemoved != 2 || len(f.left) != 1 || len(p.ledger) != 1 {
		t.Fatalf("%+v, %v, left %d", out, err, len(f.left))
	}
	if out, err = r.guarded(r.verify)(context.Background(), job); err != nil || *out.(*result).Found != 0 {
		t.Fatalf("%+v, %v", out, err)
	}
	f.left, f.fail = []string{person}, errors.New("cannot delete "+person)
	if _, err = r.guarded(r.erase)(context.Background(), job); err == nil || strings.Contains(err.Error(), "secret") {
		t.Fatalf("got %v", err)
	}

	p, r, job = setup(t, &fake{left: []string{person}}) // it cannot list its values
	p.hashes = true
	if _, err = r.guarded(r.erase)(context.Background(), job); err == nil || !strings.Contains(err.Error(), "Load this table again") {
		t.Fatalf("got %v", err)
	}
}

type unlisted struct{ *fake }

func (unlisted) Values(context.Context, *connect.Target, string, func(string) error) error {
	return connect.Fatal(errors.New("only a hash of the column is stored"))
}

// A vector store cannot list a column that is not kept next to the text, but it can erase by it.
func TestVerifyAColumnThatCannotBeListed(t *testing.T) {
	f := &fake{left: []string{person}}
	p, r, job := setup(t, unlisted{f})
	for _, want := range []int64{1, 0} {
		out, err := r.guarded(r.verify)(context.Background(), job)
		if err != nil || *out.(*result).Found != want || !strings.Contains(out.(*result).Method, "second time") {
			t.Fatalf("got %+v, %v", out, err)
		}
	}
	p.hashes = true // only the hash is left: nothing can be found then, and it must say so
	if _, err := r.guarded(r.erase)(context.Background(), job); err == nil || !strings.Contains(err.Error(), "only a hash") {
		t.Fatal(err)
	}
}

func TestSideTable(t *testing.T) { // the same names as side_table in transform-worker/postgres_reload.py
	for name, want := range map[string]string{
		"people":                      "_cdc_reload_people",
		strings.Repeat("x", 51):       "_cdc_reload_" + strings.Repeat("x", 51),
		strings.Repeat("x", 52):       "_cdc_reload_xxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxx_f43f0afcb0",
		"a" + strings.Repeat("ü", 30): "_cdc_reload_aüüüüüüüüüüüüüüüüüüü_9b765e94b4",
	} {
		if got := sideTable(name); got != want {
			t.Errorf("%s: %s", name, got)
		}
	}
}
