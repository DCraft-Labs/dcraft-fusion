package vectors

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"dcraft/platform/internal/connect"
	_ "dcraft/platform/internal/connect/localtest"
	"dcraft/platform/internal/connect/vectors/storetest"
)

// memory is a Store in maps.
type memory struct {
	recs   map[string]map[string]Record
	pieces map[string]map[string]Piece
	writes int
	fail   func(call string) error
	hits   []Hit  // what Find returns, whoever asks
	refuse string // a name that does not fit into this store
}

func (m *memory) refuses(text string) error {
	if m.refuse != "" && strings.Contains(text, m.refuse) {
		return fmt.Errorf("%w: too long", ErrContent)
	}
	return nil
}

func newMemory() *memory {
	return &memory{recs: map[string]map[string]Record{}, pieces: map[string]map[string]Piece{}, fail: func(string) error { return nil }}
}

func (m *memory) Check(context.Context) error { return nil }
func (m *memory) Close() error                { return nil }
func (m *memory) Column(_ context.Context, p *Place, c connect.Column, each func(any) error) error {
	at := slices.IndexFunc(p.Columns, func(x connect.Column) bool { return x.Name == c.Name })
	for _, x := range m.pieces[p.Name()] {
		if err := each(x.Meta[at]); err != nil {
			return err
		}
	}
	return nil
}
func (m *memory) Ready(context.Context) error                        { return nil }
func (m *memory) Words(context.Context, *Place) (bool, error)        { return false, nil }
func (m *memory) Find(context.Context, *Place, Query) ([]Hit, error) { return m.hits, m.fail("Find") }
func (m *memory) Remove(_ context.Context, p *Place) error {
	delete(m.recs, p.Name())
	delete(m.pieces, p.Name())
	return nil
}
func (m *memory) Create(_ context.Context, p *Place) error {
	if m.recs[p.Name()] == nil {
		m.recs[p.Name()], m.pieces[p.Name()] = map[string]Record{}, map[string]Piece{}
	}
	return nil
}
func (m *memory) Records(_ context.Context, p *Place, ids []string) (out []Record, err error) {
	for _, id := range ids {
		if r, ok := m.recs[p.Name()][id]; ok {
			out = append(out, r)
		}
	}
	return out, m.fail("Records")
}
func (m *memory) PutRecords(_ context.Context, p *Place, recs []Record) error {
	m.writes++
	for _, r := range recs {
		if err := m.refuses(r.Body); err != nil {
			return err
		}
		m.recs[p.Name()][r.ID] = r
	}
	return m.fail("PutRecords")
}
func (m *memory) DropRecords(_ context.Context, p *Place, ids []string) error {
	for _, id := range ids {
		delete(m.recs[p.Name()], id)
	}
	return nil
}
func (m *memory) Search(_ context.Context, p *Place, find []string, _ string) (out []Record, next string, err error) {
	for _, r := range m.recs[p.Name()] {
		if find == nil || slices.ContainsFunc(r.Find, func(f string) bool { return slices.Contains(find, f) }) {
			out = append(out, r)
		}
	}
	return out, "", nil
}
func (m *memory) Put(_ context.Context, p *Place, list []Piece) error {
	for _, x := range list {
		m.writes++
		m.pieces[p.Name()][PieceID(x.Doc, x.No)] = x
		if err := m.fail("Put " + x.Text); err != nil {
			return err
		}
	}
	return nil
}
func (m *memory) Patch(_ context.Context, p *Place, patches []Patch) error {
	for _, x := range patches {
		if err := m.refuses(strings.Join(x.Access.Readers, " ")); err != nil {
			return err
		}
		for no := range x.Pieces {
			if old, ok := m.pieces[p.Name()][PieceID(x.Doc, no)]; ok {
				if old.Access = x.Access; x.Meta != nil {
					old.Meta = x.Meta
				}
				m.pieces[p.Name()][PieceID(x.Doc, no)] = old
			}
		}
	}
	return m.fail("Patch")
}
func (m *memory) Drop(_ context.Context, p *Place, drops []Drop) error {
	for _, x := range drops {
		for no := x.From; no < x.To; no++ {
			delete(m.pieces[p.Name()], PieceID(x.Doc, no))
		}
	}
	return m.fail("Drop")
}
func (m *memory) Left(_ context.Context, p *Place, docs []string) (n int64, err error) {
	for _, x := range m.pieces[p.Name()] {
		if slices.Contains(docs, x.Doc) {
			n++
		}
	}
	return n, nil
}
func (m *memory) Empty(_ context.Context, p *Place) error {
	clear(m.recs[p.Name()])
	clear(m.pieces[p.Name()])
	return nil
}
func (m *memory) Purge(context.Context, *Place) error { return nil }

func (m *memory) files() map[string]Piece { return m.pieces[storetest.Schema+".files"] }

func openWith(t *testing.T, m *memory, s connect.Settings) *Dest {
	t.Helper()
	d, err := New(context.Background(), s, func(context.Context, connect.Settings, Config) (Store, error) { return m, nil })
	if err != nil {
		t.Fatal(err)
	}
	return d.(*Dest)
}

func TestScenario(t *testing.T) {
	m, e := newMemory(), storetest.NewEmbeds(t)
	storetest.Run(t, e, nil, func(s connect.Settings) (connect.Destination, error) {
		return openWith(t, m, s), nil
	}, func(table string) (out []storetest.Found) {
		for x := range maps.Values(m.pieces[storetest.Schema+"."+table]) {
			// owner is the second kept column: id, owner, price, ...
			out = append(out, storetest.Found{Text: x.Text, Readers: x.Access.Readers, Limited: x.Access.Limited, Owner: x.Meta[1].(string)})
		}
		return out
	})
}

func TestRepeatWritesNothing(t *testing.T) {
	m, e, ctx := newMemory(), storetest.NewEmbeds(t), context.Background()
	d := openWith(t, m, storetest.Settings(e, nil))
	rows := []connect.Row{storetest.File(1, storetest.Paragraph("aaaa"), "ann", 5)}
	for i := range 2 {
		if err := d.Apply(ctx, storetest.Files(), rows); err != nil {
			t.Fatal(err)
		}
		if i == 0 {
			m.writes = 0
		}
	}
	if m.writes != 0 {
		t.Fatalf("a repeat made %d writes", m.writes)
	}
}

// A crash in the middle of a write, and then the person is gone: no piece may stay behind.
func TestCrashThenDelete(t *testing.T) {
	m, e, ctx := newMemory(), storetest.NewEmbeds(t), context.Background()
	d := openWith(t, m, storetest.Settings(e, nil))
	text := storetest.Paragraph("aaaa") + storetest.Paragraph("bbbb") + storetest.Paragraph("cccc")
	m.fail = func(call string) error {
		if strings.HasPrefix(call, "Put bbbb") {
			return errors.New("the connection is lost")
		}
		return nil
	}
	if err := d.Apply(ctx, storetest.Files(), []connect.Row{storetest.File(1, text, "ann", 5)}); err == nil || len(m.files()) != 2 {
		t.Fatalf("%v with %d pieces", err, len(m.files()))
	}
	m.fail = func(string) error { return nil }
	n, err := d.Erase(ctx, storetest.Files(), "OWNER", []string{"Ann"})
	if err != nil || n != 1 || len(m.files()) != 0 {
		t.Fatalf("%d rows erased, %v, %d pieces left", n, err, len(m.files()))
	}
}

func TestInterruptedRightsAreFinished(t *testing.T) {
	m, e, ctx := newMemory(), storetest.NewEmbeds(t), context.Background()
	d := openWith(t, m, storetest.Settings(e, nil))
	grant := []connect.Row{storetest.Right(1, "x", "user", "ann", 5)}
	revoke := []connect.Row{{Key: []any{int64(1), "x"}, Delete: true, TS: storetest.At(6), Pos: storetest.Pos(6)}}
	for _, err := range []error{d.Apply(ctx, storetest.Files(), []connect.Row{storetest.File(1, "text", "ann", 5)}), d.Apply(ctx, storetest.Rights(), grant)} {
		if err != nil {
			t.Fatal(err)
		}
	}
	lost := errors.New("lost")
	for i := range 3 { // before the pieces, then after them
		m.fail = func(call string) error {
			if i == 0 && call == "PutRecords" || i == 1 && call == "Patch" {
				return lost
			}
			return nil
		}
		if err := d.Apply(ctx, storetest.Rights(), revoke); (err == nil) != (i == 2) {
			t.Fatal(i, err)
		}
	}
	for _, p := range m.files() {
		if len(p.Access.Readers) != 0 {
			t.Fatalf("%v can still see it", p.Access.Readers)
		}
	}
}

// One text that the server refuses must not hold back the others, and must not be quoted.
func TestRefusedText(t *testing.T) {
	m, e, ctx := newMemory(), storetest.NewEmbeds(t), context.Background()
	d := openWith(t, m, storetest.Settings(e, nil))
	var rows []connect.Row
	for i := range int64(9) {
		rows = append(rows, storetest.File(i, fmt.Sprintf("text %d", i), "ann", 5))
	}
	if err := d.Apply(ctx, storetest.Files(), rows); err != nil || len(m.files()) != 9 {
		t.Fatal(err, len(m.files()))
	}
	rows[4] = storetest.File(4, "REFUSE secret", "ann", 6)
	rows[5] = storetest.File(5, "new", "ann", 6)
	err := d.Apply(ctx, storetest.Files(), rows)
	if err == nil || strings.Contains(err.Error(), "secret") || !strings.Contains(err.Error(), "invalid_request_error") {
		t.Fatalf("got %v", err)
	}
	if len(m.files()) != 8 {
		t.Fatalf("%d pieces; the old text of the refused one must be gone", len(m.files()))
	}
}

func TestOtherModelIsRefused(t *testing.T) {
	m, e, ctx := newMemory(), storetest.NewEmbeds(t), context.Background()
	if err := openWith(t, m, storetest.Settings(e, nil)).Prepare(ctx, storetest.Files()); err != nil {
		t.Fatal(err)
	}
	if err := openWith(t, m, storetest.Settings(e, connect.Settings{"embed_model": "other"})).Prepare(ctx, storetest.Files()); err == nil {
		t.Fatal("two models were mixed")
	}
	if err := openWith(t, newMemory(), storetest.Settings(e, connect.Settings{"embed_dimensions": 9})).Check(ctx); err == nil {
		t.Fatal("the wrong number of dimensions was accepted")
	}
}

// A loaded row has the worker's clock, the change after it the source's, in whole seconds. The
// change is newer although its time is not, and taking a right away must never be lost.
func TestClocksThatDisagree(t *testing.T) {
	m, e, ctx := newMemory(), storetest.NewEmbeds(t), context.Background()
	d := openWith(t, m, storetest.Settings(e, nil))
	loaded, live := storetest.File(1, "loaded", "ann", 5), storetest.File(1, "live", "ann", 5)
	live.TS, live.Pos = live.TS-900, storetest.Pos(6)
	grant, revoke := storetest.Right(1, "x", "user", "ann", 5), connect.Row{Key: []any{int64(1), "x"}, Delete: true, TS: storetest.At(5) - 900, Pos: storetest.Pos(6)}
	for _, r := range []connect.Row{loaded, live, loaded} { // at last the old one again, from the rows that were set aside
		if err := d.Apply(ctx, storetest.Files(), []connect.Row{r}); err != nil {
			t.Fatal(err)
		}
	}
	for _, r := range []connect.Row{grant, revoke, grant} {
		if err := d.Apply(ctx, storetest.Rights(), []connect.Row{r}); err != nil {
			t.Fatal(err)
		}
	}
	for _, p := range m.files() {
		if p.Text != "live" || len(p.Access.Readers) != 0 {
			t.Fatalf("%q, visible to %v", p.Text, p.Access.Readers)
		}
	}
}

func TestMoments(t *testing.T) {
	a := when(connect.Row{TS: 9, Epoch: 1, Pos: storetest.Pos(7)})
	b := when(connect.Row{TS: 5, Epoch: 2, Pos: storetest.Pos(3)})
	if !a.before(b) || b.before(a) || a.before(a) {
		t.Fatal("the epoch decides, then the position, never the clock")
	}
	raw, _ := json.Marshal(state{moment: b, Pieces: 1})
	var back state
	if err := json.Unmarshal(raw, &back); err != nil || back.moment != b {
		t.Fatalf("%s became %v, %v", raw, back, err)
	}
}

func TestRightsInAColumn(t *testing.T) {
	for in, want := range map[any]string{nil: "", "": "", "Ann@x.com, group:Sales": "ann@x.com+group:sales", `["user:b","user:a","user:a"]`: "user:a+user:b", `[1,{"a":2}]`: "", `{"a":1}`: "", `["broken`: ""} {
		if got := strings.Join(listed(in), "+"); got != want {
			t.Errorf("%v: got %q, want %q", in, got, want)
		}
	}
	if got := strings.Join(listed(json.RawMessage(`["x"]`)), "+"); got != "x" {
		t.Error(got)
	}
	if grantee("user", "") != "" || grantee("", "") != "" || grantee(Anyone, "x") != Anyone {
		t.Error("a right for nobody in particular must count for nobody")
	}
}

func TestCut(t *testing.T) {
	text := strings.Repeat("Ein Satz über Äpfel. ", 200)
	parts := Cut(text, 300, 50)
	if len(parts) < 14 || !slices.Equal(parts, Cut(text, 300, 50)) {
		t.Fatal(len(parts))
	}
	for i, p := range parts {
		if n := len([]rune(p)); n > 300 || n == 0 {
			t.Fatalf("piece %d has %d characters", i, n)
		}
		if i > 0 && !strings.Contains(parts[i-1], string([]rune(p)[:20])) {
			t.Fatalf("piece %d does not overlap the one before", i)
		}
	}
	if long := strings.Repeat("x", 1000); len(strings.Join(Cut(long, 300, 0), "")) != 1000 {
		t.Fatal("text without spaces lost characters")
	}
	if len(Cut(" \n\x00 ", 100, 10)) != 0 {
		t.Fatal("an empty text has no pieces")
	}
}

// A server with a small batch limit, that is busy at first, and one that points elsewhere.
func TestEmbeddingServer(t *testing.T) {
	calls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		var in struct{ Input []string }
		_ = json.NewDecoder(r.Body).Decode(&in)
		if calls == 1 {
			w.Header().Set("Retry-After", "0.01")
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		if len(in.Input) > 4 {
			w.WriteHeader(http.StatusRequestEntityTooLarge)
			return
		}
		data := []any{}
		for i, x := range in.Input {
			data = append(data, map[string]any{"index": i, "embedding": storetest.Vector(x)})
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": data})
	}))
	defer server.Close()
	s := connect.Settings{"embed_url": server.URL + "/v1", "allow_http": "true", "embed_parallel": "1"}
	e, err := newEmbedder(s, Config{Model: "m", Dims: storetest.Dims})
	if err != nil {
		t.Fatal(err)
	}
	texts := strings.Split("a b c d e f g h i j a", " ")
	out, refused, err := e.All(context.Background(), texts)
	if err != nil || refused != nil {
		t.Fatal(refused, err)
	}
	for i, x := range texts {
		if !slices.Equal(out[i], storetest.Vector(x)) {
			t.Fatalf("text %d has the embedding of another", i)
		}
	}
	if e.batch.Load() > 5 {
		t.Fatalf("the batch stayed at %d", e.batch.Load())
	}

	moved := httptest.NewServer(http.RedirectHandler(server.URL+"/v1/embeddings", http.StatusTemporaryRedirect))
	defer moved.Close()
	s["embed_url"] = moved.URL
	if e, err = newEmbedder(s, Config{Model: "m", Dims: storetest.Dims}); err != nil {
		t.Fatal(err)
	}
	if err := e.Probe(context.Background()); err == nil {
		t.Fatal("text was sent on to another address")
	}
	s["allow_http"] = false
	if _, err := newEmbedder(s, Config{}); err == nil {
		t.Fatal("an address without encryption was accepted")
	}
}
