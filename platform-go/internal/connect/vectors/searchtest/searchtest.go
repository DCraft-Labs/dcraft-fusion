// Package searchtest is the test of searching that every vector store has to pass. Only tests
// import it.
package searchtest

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"dcraft/platform/internal/connect"
	"dcraft/platform/internal/connect/vectors"
	"dcraft/platform/internal/connect/vectors/storetest"
)

// Schema is used for all tables here.
const Schema = "Look up"

// Tables are the names that Run writes to, without the endings of their copies.
var Tables = []string{"pages", "access", "principals", "papers", "grants", "letters", "seals", "letters__w1", "letters__w2", "seals__w1", "seals__w2"}

// Copy is the name of the second copy.
const Copy = "m2"

func in(t *connect.Target) *connect.Target { t.Schema = Schema; return t }

func people() *connect.Target {
	return in(&connect.Target{Name: "principals", Keys: []string{"principal_id"}, Columns: []connect.Column{{Name: "principal_id", Type: connect.String},
		{Name: "kind", Type: connect.String}, {Name: "name", Type: connect.String}, {Name: "email", Type: connect.String},
		{Name: "matches", Type: connect.List}, {Name: "state", Type: connect.String}, {Name: "note", Type: connect.String}}})
}

func person(id, mail, matches string, ts int64) connect.Row {
	raw, _ := json.Marshal(append([]string{}, strings.Fields(matches)...))
	return connect.Row{Key: []any{id}, TS: storetest.At(ts), Pos: storetest.Pos(ts), Values: []any{id, "person", "Name of " + id, mail, json.RawMessage(raw), "known", nil}}
}

type run struct {
	t    *testing.T
	ctx  context.Context
	open vectors.Opener
	d    connect.Destination
	s    connect.Settings

	visible func()
}

func (r *run) must(what string, err error) {
	r.t.Helper()
	if err != nil {
		r.t.Fatalf("%s: %v", what, err)
	}
}

func (r *run) writer(s connect.Settings) {
	r.t.Helper()
	if r.d != nil {
		_ = r.d.Close()
	}
	var err error
	r.s = s
	r.d, err = vectors.New(r.ctx, s, r.open)
	r.must("open", err)
}

func (r *run) apply(t *connect.Target, rows ...connect.Row) {
	r.t.Helper()
	r.must("prepare", r.d.Prepare(r.ctx, t))
	r.must("write", r.d.Apply(r.ctx, t, rows))
	r.visible()
}

func (r *run) reader(table string, next bool) *vectors.Reader {
	r.t.Helper()
	out, err := vectors.Read(r.ctx, r.open, r.s, Schema, table, next)
	r.must("open for reading", err)
	r.t.Cleanup(func() { _ = out.Close() })
	return out
}

// sees compares the first words of the hits, in any order.
func (r *run) sees(what string, from *vectors.Reader, a vectors.Ask, want string) vectors.Found {
	r.t.Helper()
	if a.Question == "" {
		a.Question = "everything"
	}
	if a.Limit == 0 {
		a.Limit = 10
	}
	r.visible()
	found, err := from.Search(r.ctx, a)
	r.must(what, err)
	var got []string
	for _, h := range found.Hits {
		name, _, _ := strings.Cut(h.Text, " ")
		got = append(got, name)
	}
	slices.Sort(got)
	if strings.Join(got, " ") != want {
		r.t.Fatalf("%s: got %q, want %q (%+v)", what, got, want, found)
	}
	return found
}

func mail(list ...string) (out []vectors.Principal) {
	for _, m := range list {
		out = append(out, vectors.Principal{Email: m, Own: []string{"anyone", "user:" + m}})
	}
	return out
}

// Run writes documents and searches them. own are the settings of the store itself. visible waits
// until readers see what was written; nil when a store shows it at once.
func Run(t *testing.T, e *storetest.Embeds, own connect.Settings, open vectors.Opener, visible func()) {
	if visible == nil {
		visible = func() {}
	}
	ctx, stop := context.WithTimeout(context.Background(), 5*time.Minute)
	defer stop()
	r := &run{t: t, ctx: ctx, open: open, visible: visible}
	defer func() { _ = r.d.Close() }()
	s := storetest.Settings(e, own)
	s["rights"], s["replace_personal"], s["filter_columns"] = "access", "email, phone", "owner"
	r.app(s)
	r.change(s)
	r.table(storetest.Settings(e, own))
	e.Texts()
}

func (r *run) app(s connect.Settings) {
	r.writer(s)
	pages, rights, who := in(storetest.Items("pages")), in(storetest.Access()), people()
	r.apply(rights, storetest.Seen("pages", "1", "g/Sales", "anyone", "known", 10), storetest.Seen("pages", "2", "u/Ann", "g/Lead", "known", 10),
		storetest.Seen("pages", "3", "anyone", "anyone", "known", 10))
	mine := storetest.Item("1", storetest.Paragraph("aaaa")+"Write to ann@example.com today.", 11)
	r.apply(pages, mine, storetest.Item("2", storetest.Paragraph("bbbb"), 11), storetest.Item("3", storetest.Paragraph("cccc"), 11),
		storetest.Item("4", storetest.Paragraph("dddd"), 11))
	r.apply(who, person("a", " Ann@Example.com", "u/Ann g/Sales anyone", 10), person("b", "bob@example.com", "u/Bob anyone", 10),
		person("c", "twin@example.com", "u/T1 anyone", 10), person("d", "twin@example.com", "u/T2 anyone", 10))
	from := r.reader("pages", false)

	first := r.sees("a group and everybody", from, vectors.Ask{Principals: mail("ann@example.com")}, "Write aaaa cccc")
	if about, known := from.About(); !known || about.Text[0] != "body" || about.Keys[0] != "id" {
		r.t.Fatalf("the note about the table: %+v", about)
	}
	for _, h := range first.Hits {
		if strings.Contains(h.Text, "ann@") || h.Columns["owner"] != "ann" || h.Columns["id"] == nil {
			r.t.Fatalf("a hit is not as it should be: %+v", h)
		}
	}
	r.sees("only for everybody", from, vectors.Ask{Principals: mail("bob@example.com")}, "cccc")
	r.sees("all callers have to be allowed", from, vectors.Ask{Principals: mail("ann@example.com", "bob@example.com")}, "cccc")
	for _, m := range []string{"carl@example.com", "twin@example.com", "", "g/Sales", "name of a"} {
		if f := r.sees("a stranger "+m, from, vectors.Ask{Principals: mail(m)}, ""); f.Note == "" {
			r.t.Fatal("nobody says why nothing is shown")
		}
	}
	r.sees("no caller", from, vectors.Ask{}, "")
	owner := vectors.Equal{Column: connect.Column{Name: "owner", Type: connect.String}, Value: "ann"}
	r.sees("a condition that fits", from, vectors.Ask{Principals: mail("bob@example.com"), Where: []vectors.Equal{owner}}, "cccc")
	owner.Value = "x"
	r.sees("a condition that does not", from, vectors.Ask{Principals: mail("bob@example.com"), Where: []vectors.Equal{owner}}, "")
	byWords, err := from.Search(r.ctx, vectors.Ask{Question: "AAAA!", Principals: mail("ann@example.com"), Limit: 1})
	r.must("words", err)
	if byWords.Words && (len(byWords.Hits) != 1 || !strings.HasPrefix(byWords.Hits[0].Text, "aaaa")) || !byWords.Words && byWords.Note == "" {
		r.t.Fatalf("words: %+v", byWords)
	}
	r.t.Logf("finds words: %v", byWords.Words)

	// A right is taken away. The next question must not find the document.
	r.apply(rights, storetest.Seen("pages", "3", "u/Bob", "g/Sales", "known", 12))
	stored := time.Now()
	r.sees("a right that was taken away", from, vectors.Ask{Principals: mail("ann@example.com")}, "Write aaaa")
	r.t.Logf("gone %v after the change was written", time.Since(stored))
	r.apply(who, person("a", "ann@example.com", "u/Ann g/Lead", 13))
	r.sees("a group that was left, and another", from, vectors.Ask{Principals: mail("ann@example.com")}, "bbbb")
	r.apply(who, connect.Row{Key: []any{"a"}, Delete: true, TS: storetest.At(14), Pos: storetest.Pos(14)})
	r.sees("a person who left", from, vectors.Ask{Principals: mail("ann@example.com")}, "")
	r.apply(who, person("a", "ann@example.com", "u/Ann g/Sales anyone", 15))
	r.apply(rights, storetest.Seen("pages", "3", "anyone", "anyone", "known", 15))
	r.half(from)

	// Few documents for one person among many others.
	var rows, seen []connect.Row
	for i := range 300 {
		id := fmt.Sprintf("m%d", i)
		rows, seen = append(rows, storetest.Item(id, storetest.Paragraph(fmt.Sprintf("n%04d", i)), 16)), append(seen, storetest.Seen("pages", id, "g/Other", "anyone", "known", 16))
	}
	r.apply(rights, seen...)
	r.apply(pages, rows...)
	r.sees("few among many", from, vectors.Ask{Principals: mail("ann@example.com"), Limit: 5}, "Write aaaa cccc")
	r.apply(pages, connect.Row{Key: []any{"3"}, Delete: true, TS: storetest.At(17), Pos: storetest.Pos(17)})
	r.sees("a deleted document", from, vectors.Ask{Principals: mail("ann@example.com")}, "Write aaaa")

	r.values(pages, "owner", "ann")
	r.values(rights, "readers", "g/Lead g/Other g/Sales u/Ann")
	r.values(who, "email", "ann@example.com bob@example.com twin@example.com")
	if r.d.(lister).Values(r.ctx, pages, "body", func(string) error { return nil }) == nil {
		r.t.Fatal("the values of a column that is not kept were listed")
	}
	n, err := r.d.(connect.Eraser).Erase(r.ctx, who, "email", []string{"twin@example.com"})
	if err != nil || n != 2 {
		r.t.Fatalf("erasing people: %d, %v", n, err)
	}
}

type lister interface {
	Values(ctx context.Context, t *connect.Target, column string, each func(string) error) error
}

func (r *run) values(t *connect.Target, column, want string) {
	r.t.Helper()
	seen := map[string]bool{}
	r.must("values", r.d.(lister).Values(r.ctx, t, column, func(v string) error { seen[v] = true; return nil }))
	if got := strings.Join(slices.Sorted(maps.Keys(seen)), " "); got != want {
		r.t.Fatalf("values of %s: got %q, want %q", column, got, want)
	}
}

// half puts the store into the states that a reader can meet while a document is written.
func (r *run) half(from *vectors.Reader) {
	r.t.Helper()
	place := &vectors.Place{Schema: Schema, Table: "pages", Dims: storetest.Dims, Metric: "cosine"}
	raw, err := r.open(r.ctx, r.s, vectors.Config{Dims: storetest.Dims, Metric: "cosine"})
	r.must("open the store", err)
	defer raw.Close()
	r.must("ready", raw.Create(r.ctx, place))
	doc := from.DocID("3")
	recs, err := raw.Records(r.ctx, place, []string{doc})
	if err != nil || len(recs) != 1 {
		r.t.Fatalf("the record: %v %v", recs, err)
	}
	ask := vectors.Ask{Principals: mail("ann@example.com")}
	whole := recs[0]
	recs[0].Body = strings.Replace(whole.Body, `"w":true`, `"w":false`, 1)
	r.must("open the record", raw.PutRecords(r.ctx, place, recs))
	if f := r.sees("a document that is being written", from, ask, "Write aaaa"); f.Held != 1 {
		r.t.Fatalf("held back: %d", f.Held)
	}
	r.must("close the record", raw.PutRecords(r.ctx, place, []vectors.Record{whole}))
	r.sees("a whole document", from, ask, "Write aaaa cccc")
	everybody := vectors.Access{Readers: []string{"anyone"}, Limited: []string{"anyone"}}
	r.must("text of another version", raw.Put(r.ctx, place, []vectors.Piece{{Doc: doc, Text: "zzzz old", Vector: storetest.Vector("zzzz old"), Access: everybody}}))
	if f := r.sees("old and new together", from, ask, "Write aaaa"); f.Held != 1 {
		r.t.Fatalf("held back: %d", f.Held)
	}
	text := strings.TrimSpace(storetest.Paragraph("cccc"))
	r.must("the right text", raw.Put(r.ctx, place, []vectors.Piece{{Doc: doc, Text: text, Vector: storetest.Vector(text), Access: everybody}}))
	// Rights on the piece that are wider than the record says.
	doc = from.DocID("2")
	r.must("wider rights", raw.Patch(r.ctx, place, []vectors.Patch{{Doc: doc, Pieces: 1, Access: everybody}}))
	if f := r.sees("rights that the record does not know", from, ask, "Write aaaa cccc"); f.Held != 1 {
		r.t.Fatalf("held back: %d", f.Held)
	}
	r.must("the right rights", raw.Patch(r.ctx, place, []vectors.Patch{{Doc: doc, Pieces: 1, Access: vectors.Access{Readers: []string{"u/Ann"}, Limited: []string{"g/Lead"}}}}))
}

// change goes from one model to another.
func (r *run) change(s connect.Settings) {
	pages, rights, who := in(storetest.Items("pages")), in(storetest.Access()), people()
	two := maps.Clone(s)
	maps.Copy(two, connect.Settings{"change_model": true, "next_copy": Copy, "next_embed_url": s["embed_url"], "next_embed_model": "newer",
		"next_embed_dimensions": s["embed_dimensions"], "next_piece_size": "100", "next_piece_overlap": "0"})
	r.writer(two)
	r.apply(pages, storetest.Item("5", storetest.Paragraph("eeee"), 20))
	r.apply(rights, storetest.Seen("pages", "5", "u/Ann", "anyone", "known", 20))
	now, next := r.reader("pages", false), r.reader("pages", true)
	ask := vectors.Ask{Principals: mail("ann@example.com")}
	r.sees("the old copy goes on", now, ask, "Write aaaa eeee")
	r.sees("people are not in the new one yet", next, ask, "")
	_, diff, err := now.Count(r.ctx, next)
	r.must("compare", err)
	if diff.Missing != 303 || diff.Extra != 0 || len(diff.IDs) != 50 {
		r.t.Fatalf("compared: %+v", diff)
	}
	// Loading again fills it.
	rows := []connect.Row{storetest.Item("1", storetest.Paragraph("aaaa")+"Write to ann@example.com today.", 21), storetest.Item("2", storetest.Paragraph("bbbb"), 21),
		storetest.Item("4", storetest.Paragraph("dddd"), 21)}
	seen := []connect.Row{storetest.Seen("pages", "1", "g/Sales", "anyone", "known", 21), storetest.Seen("pages", "2", "u/Ann", "g/Lead", "known", 21)}
	for i := range 300 {
		id := fmt.Sprintf("m%d", i)
		rows, seen = append(rows, storetest.Item(id, storetest.Paragraph(fmt.Sprintf("n%04d", i)), 21)), append(seen, storetest.Seen("pages", id, "g/Other", "anyone", "known", 21))
	}
	r.apply(rights, seen...)
	r.apply(who, person("a", "ann@example.com", "u/Ann g/Sales anyone", 21))
	r.apply(pages, rows...)
	c, diff, err := now.Count(r.ctx, next)
	r.must("compare", err)
	if diff.Missing+diff.Extra+diff.Rights != 0 || c.Documents != 304 || c.Replaced["email"] != 1 || c.Nobody != 1 || c.Unfinished != 0 {
		r.t.Fatalf("compared: %+v %+v", c, diff)
	}
	r.apply(rights, storetest.Seen("pages", "5", "u/Bob", "anyone", "known", 22))
	r.sees("both copies follow the rights", now, ask, "Write aaaa")
	r.sees("both copies follow the rights", next, ask, "Write aaaa")

	// At the end of a reload, people and documents that did not come again are gone from both.
	r.apply(who, person("z", "zoe@example.com", "u/Bob anyone", 22))
	r.sees("before the reload", next, vectors.Ask{Principals: mail("zoe@example.com")}, "eeee")
	for t, rows := range map[*connect.Target][]connect.Row{who: {person("a", "ann@example.com", "u/Ann g/Sales anyone", 20)}, pages: {rows[0], rows[1]}} {
		names := &connect.Target{Schema: t.Schema, Name: t.Name, Keys: t.Keys}
		mark, err := r.d.(connect.Reloader).StartReload(r.ctx, names, "again")
		r.must("start of a reload", err)
		t.Mark = mark
		r.apply(t, rows...)
		_, err = r.d.(connect.Reloader).EndReload(r.ctx, names, mark, true)
		r.must("end of a reload", err)
		t.Mark = ""
	}
	for _, from := range []*vectors.Reader{now, next} {
		r.sees("somebody who did not come again", from, vectors.Ask{Principals: mail("zoe@example.com")}, "")
		r.sees("somebody who did", from, ask, "Write aaaa")
		if about, known := from.About(); !known || about.Table != "pages" {
			r.t.Fatal("the note about the table is gone")
		}
	}
	if c, _, err := now.Count(r.ctx, nil); err != nil || c.Documents != 2 {
		r.t.Fatalf("after the reload: %+v %v", c, err)
	}

	mixed := maps.Clone(two)
	mixed["embed_model"] = "newer"
	if _, err := vectors.Read(r.ctx, r.open, mixed, Schema, "pages", false); !errors.Is(err, vectors.ErrNotReady) {
		r.t.Fatalf("another model than the one of the documents: %v", err)
	}
	last := maps.Clone(s)
	last["copy"], last["embed_model"] = Copy, "newer"
	tables := [][2]string{{Schema, "pages"}}
	if vectors.Remove(r.ctx, r.open, last, Copy, "", tables) == nil || vectors.Remove(r.ctx, r.open, two, "", "", tables) == nil {
		r.t.Fatal("a copy in use was removed")
	}
	r.writer(last)
	r.must("remove the old copy", vectors.Remove(r.ctx, r.open, last, "", "", tables))
	r.visible()
	r.must("again", vectors.Remove(r.ctx, r.open, last, "", "", tables))
	if _, err := now.Search(r.ctx, vectors.Ask{Question: "x", Limit: 1, Principals: mail("ann@example.com")}); err == nil {
		f, _ := now.Search(r.ctx, vectors.Ask{Question: "x", Limit: 1, Principals: mail("ann@example.com")})
		if len(f.Hits) > 0 {
			r.t.Fatal("the old copy is still there")
		}
	}
	r.sees("the new copy is the only one", r.reader("pages", false), ask, "Write aaaa")
}

// table is about rights in a table of the customer.
func (r *run) table(s connect.Settings) {
	s["rights_table"], s["rights_documents_table"], s["filter_columns"] = "grants", "papers", ""
	r.writer(s)
	papers, grants := in(storetest.Files()), in(storetest.Rights())
	papers.Name, grants.Name = "papers", "grants"
	r.apply(papers, storetest.File(1, storetest.Paragraph("aaaa"), "x", 10), storetest.File(2, storetest.Paragraph("bbbb"), "x", 10), storetest.File(3, storetest.Paragraph("cccc"), "x", 10))
	r.apply(grants, storetest.Right(1, "a", "user", "Ann@example.com", 11), storetest.Right(2, "a", "group", "Sales", 11), storetest.Right(3, "a", "anyone", "", 11))
	from := r.reader("papers", false)
	own := func(names ...string) vectors.Ask { return vectors.Ask{Principals: []vectors.Principal{{Own: names}}} }
	r.sees("a person", from, own("anyone", "user:ann@example.com"), "aaaa cccc")
	r.sees("a group", from, own("anyone", "group:sales"), "bbbb cccc")
	r.sees("an agent on its own", from, own("agent:x"), "")
	r.sees("nobody", from, own(), "")
	r.apply(grants, connect.Row{Key: []any{int64(1), "a"}, Delete: true, TS: storetest.At(12), Pos: storetest.Pos(12)})
	r.sees("taken away", from, own("anyone", "user:ann@example.com"), "cccc")
}
