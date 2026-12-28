// Package storetest is the test that every vector store has to pass. Only tests import it.
package storetest

import (
	"context"
	"encoding/json"
	"hash/fnv"
	"math"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"dcraft/platform/internal/connect"
	"dcraft/platform/internal/contract"
)

// Dims of the fake model.
const Dims = 8

// Embeds is a small embedding server. It refuses texts that contain "REFUSE".
type Embeds struct {
	*httptest.Server
	mu    sync.Mutex
	texts int
}

func NewEmbeds(t *testing.T) *Embeds {
	e := &Embeds{}
	e.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Input []string `json:"input"`
		}
		if err := json.NewDecoder(r.Body).Decode(&in); err != nil || r.URL.Path != "/v1/embeddings" {
			http.Error(w, "bad", http.StatusNotFound)
			return
		}
		data := []any{}
		for i, text := range in.Input {
			if strings.Contains(text, "REFUSE") {
				w.WriteHeader(http.StatusBadRequest)
				_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{"message": "cannot use " + text, "type": "invalid_request_error", "code": nil}})
				return
			}
			data = append(data, map[string]any{"index": i, "embedding": Vector(text)})
		}
		slices.Reverse(data) // the index counts, not the order
		e.mu.Lock()
		if len(in.Input) != 1 || in.Input[0] != "test" {
			e.texts += len(in.Input)
		}
		e.mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]any{"data": data})
	}))
	t.Cleanup(e.Close)
	return e
}

// Texts returns how many texts were embedded since the last call.
func (e *Embeds) Texts() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	n := e.texts
	e.texts = 0
	return n
}

// Vector is the embedding of the fake model.
func Vector(text string) []float32 {
	h := fnv.New64a()
	h.Write([]byte(text))
	sum, v := h.Sum64(), make([]float32, Dims)
	for i := range v {
		v[i] = float32(sum>>(8*i)&0xFF)/256 + 0.01
	}
	return v
}

// Cosine compares two embeddings the way a store does.
func Cosine(a, b []float32) float64 {
	var ab, aa, bb float64
	for i := range a {
		x, y := float64(a[i]), float64(b[i])
		ab, aa, bb = ab+x*y, aa+x*x, bb+y*y
	}
	return ab / math.Sqrt(aa*bb)
}

// Settings returns what all stores need, plus more.
func Settings(e *Embeds, more connect.Settings) connect.Settings {
	s := connect.Settings{"embed_url": e.URL + "/v1", "embed_model": "fake", "embed_dimensions": float64(Dims), "allow_http": true,
		"text_columns": "title, body", "piece_size": "100", "piece_overlap": "0", "filter_columns": "price, day",
		"rights": "table", "rights_table": "rights", "rights_documents_table": "files", "rights_document_columns": "file_id",
		"rights_grantee_column": "principal", "rights_type_column": "principal_type"}
	for k, v := range more {
		s[k] = v
	}
	return s
}

// Found is one piece as the store has it.
type Found struct {
	Text             string
	Readers, Limited []string
	Owner            string // the column "owner"
}

// Schema is used for all test tables. The test needs a store where it does not exist yet.
const Schema = "Vec test"

func Files() *connect.Target {
	return &connect.Target{Schema: Schema, Name: "files", Keys: []string{"id"}, Columns: []connect.Column{{Name: "id", Type: connect.Long},
		{Name: "title", Type: connect.String}, {Name: "body", Type: connect.String}, {Name: "owner", Type: connect.String},
		{Name: "price", Type: connect.Decimal}, {Name: "day", Type: connect.Date}, {Name: "more.info", Type: connect.Struct},
		{Name: "at", Type: connect.Timestamptz}, {Name: connect.Misfits, Type: connect.String}}}
}

func Rights() *connect.Target {
	return &connect.Target{Schema: Schema, Name: "rights", Keys: []string{"file_id", "right_id"}, Columns: []connect.Column{{Name: "file_id", Type: connect.Long},
		{Name: "right_id", Type: connect.String}, {Name: "principal_type", Type: connect.String}, {Name: "principal", Type: connect.String}}}
}

// At is a commit time. Two of them are an hour apart.
func At(n int64) int64 { return 1_798_131_600_000 + n*3_600_000 }

// Pos is the position of the change that was committed at At(n).
func Pos(n int64) contract.Pos { return contract.Pos{uint64(n)} }

func File(id int64, body, owner string, ts int64) connect.Row {
	day := time.Date(2026, 12, 24, 0, 0, 0, 0, time.UTC)
	return connect.Row{Key: []any{id}, TS: At(ts), Pos: Pos(ts), Values: []any{id, nil, body, owner, "19.90", day, json.RawMessage(`{"a":{"b":[1,2]}}`), day.Add(time.Hour), nil}}
}

func Right(file int64, right, kind, who string, ts int64) connect.Row {
	return connect.Row{Key: []any{file, right}, TS: At(ts), Pos: Pos(ts), Values: []any{file, right, kind, who}}
}

// Paragraph makes text that becomes exactly one piece.
func Paragraph(name string) string {
	return name + strings.Repeat(" "+name, (90-len(name))/(len(name)+1)) + ".\n\n"
}

// Run drives a store the way the connect service does. own are the settings of the store itself,
// look returns all pieces of a table.
func Run(t *testing.T, e *Embeds, own connect.Settings, open func(connect.Settings) (connect.Destination, error), look func(table string) []Found) {
	run(t, e, func() (connect.Destination, error) { return open(Settings(e, own)) }, look)
	s := Settings(e, own)
	s["rights"] = "" // the default
	runAccess(t, e, func() (connect.Destination, error) { return open(s) }, look)
}

func run(t *testing.T, e *Embeds, open func() (connect.Destination, error), look func(table string) []Found) {
	ctx, stop := context.WithTimeout(context.Background(), 5*time.Minute)
	defer stop()
	d, err := open()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = d.Close() }()
	must := func(what string, err error) {
		t.Helper()
		if err != nil {
			t.Fatalf("%s: %v", what, err)
		}
	}
	files, rights := Files(), Rights()
	expect := func(what string, embedded int, want ...string) {
		t.Helper()
		var got []string
		for _, f := range look("files") {
			name, _, _ := strings.Cut(f.Text, " ")
			slices.Sort(f.Readers)
			got = append(got, name+"/"+f.Owner+"/"+strings.Join(f.Readers, "+"))
			if limited := strings.Join(f.Limited, "+"); limited != "" != (len(f.Readers) > 0) || limited != "" && limited != "anyone" {
				t.Fatalf("%s: a second condition from nowhere: %q", what, limited)
			}
		}
		slices.Sort(got)
		slices.Sort(want)
		if !slices.Equal(got, want) {
			t.Fatalf("%s:\n got  %v\n want %v", what, got, want)
		}
		if n := e.Texts(); n != embedded {
			t.Fatalf("%s: %d texts were embedded, not %d", what, n, embedded)
		}
	}
	a, b, c := Paragraph("aaaa"), Paragraph("bbbb"), Paragraph("cccc")

	must("check", d.Check(ctx))
	must("prepare", d.Prepare(ctx, files))
	must("prepare again", d.Prepare(ctx, files))
	batch := []connect.Row{File(1, a+b+c, "Ann@example.com ", 10), File(2, a, "bob@example.com", 10)}
	must("first rows", d.Apply(ctx, files, batch))
	expect("rights are not known yet", 3, "aaaa/Ann@example.com /", "bbbb/Ann@example.com /", "cccc/Ann@example.com /", "aaaa/bob@example.com/")
	must("the same rows", d.Apply(ctx, files, batch))
	expect("a repeat changes nothing", 0, "aaaa/Ann@example.com /", "bbbb/Ann@example.com /", "cccc/Ann@example.com /", "aaaa/bob@example.com/")

	must("prepare rights", d.Prepare(ctx, rights))
	must("rights", d.Apply(ctx, rights, []connect.Row{Right(1, "x", "user", "Ann@Example.com", 11), Right(1, "y", "group", "sales", 11), Right(3, "z", "anyone", "", 11)}))
	expect("rights reach the pieces", 0, "aaaa/Ann@example.com /group:sales+user:ann@example.com", "bbbb/Ann@example.com /group:sales+user:ann@example.com",
		"cccc/Ann@example.com /group:sales+user:ann@example.com", "aaaa/bob@example.com/")
	must("take a right away", d.Apply(ctx, rights, []connect.Row{{Key: []any{int64(1), "y"}, Delete: true, TS: At(12), Pos: Pos(12)}}))
	must("an older right", d.Apply(ctx, rights, []connect.Row{Right(1, "y", "group", "sales", 11)}))
	must("shorter text, new file with rights", d.Apply(ctx, files, []connect.Row{File(1, a+c, "carl", 12), File(3, b, "dora", 12)}))
	expect("fewer pieces after an edit", 2, "aaaa/carl/user:ann@example.com", "cccc/carl/user:ann@example.com", "aaaa/bob@example.com/", "bbbb/dora/anyone")
	must("an older change", d.Apply(ctx, files, []connect.Row{File(1, b, "old", 11)}))
	expect("older changes are left out", 0, "aaaa/carl/user:ann@example.com", "cccc/carl/user:ann@example.com", "aaaa/bob@example.com/", "bbbb/dora/anyone")

	must("delete", d.Apply(ctx, files, []connect.Row{{Key: []any{int64(3)}, Delete: true, TS: At(13), Pos: Pos(13)}}))
	must("older than the deletion", d.Apply(ctx, files, []connect.Row{File(3, b, "dora", 12)}))
	expect("deleted", 0, "aaaa/carl/user:ann@example.com", "cccc/carl/user:ann@example.com", "aaaa/bob@example.com/")

	// A new column, and a restart.
	_ = d.Close()
	d, err = open()
	must("open again", err)
	files.Columns = append(slices.Clone(files.Columns), connect.Column{Name: "extra", Type: connect.Long})
	must("a new column", d.Prepare(ctx, files))
	row := File(2, a, "bob@example.com", 14)
	row.Values = append(row.Values, int64(1)<<60)
	must("a value in it", d.Apply(ctx, files, []connect.Row{row}))
	must("rights after a restart", d.Prepare(ctx, rights))
	must("rights after a restart", d.Apply(ctx, rights, []connect.Row{Right(2, "x", "user", "ann@example.com", 14)}))
	expect("text is kept", 0, "aaaa/carl/user:ann@example.com", "cccc/carl/user:ann@example.com", "aaaa/bob@example.com/user:ann@example.com")

	eraser := d.(connect.Eraser)
	n, err := eraser.Erase(ctx, files, "owner", []string{" BOB@example.com"})
	if err != nil || n != 1 {
		t.Fatalf("erasing: %d rows, %v", n, err)
	}
	expect("erased", 0, "aaaa/carl/user:ann@example.com", "cccc/carl/user:ann@example.com")
	n, err = eraser.Erase(ctx, rights, "principal", []string{"ann@example.com"})
	if err != nil || n != 2 {
		t.Fatalf("erasing rights: %d rows, %v", n, err)
	}
	expect("erased from the rights", 0, "aaaa/carl/", "cccc/carl/")

	must("rights again", d.Apply(ctx, rights, []connect.Row{Right(1, "q", "domain", "example.com", 20)}))
	must("empty the rights", d.Truncate(ctx, rights))
	expect("without rights", 0, "aaaa/carl/", "cccc/carl/")
	must("empty the files", d.Truncate(ctx, files))
	expect("emptied", 0)
	row = File(1, a, "carl", 21)
	row.Values = append(row.Values, nil)
	must("write after emptying", d.Apply(ctx, files, []connect.Row{row}))
	expect("again", 1, "aaaa/carl/")

	// A reload: files 2 and 4 are gone at the source, and so is the right of Bob.
	wide := func(r connect.Row) connect.Row {
		r.Values = append(r.Values, nil)
		return r
	}
	must("before the reload", d.Apply(ctx, files, []connect.Row{wide(File(2, a+b, "bob", 21)), wide(File(4, b, "fay", 21)), wide(File(5, c, "gil", 25))}))
	must("before the reload", d.Apply(ctx, rights, []connect.Row{Right(1, "a", "user", "ann", 21), Right(1, "b", "user", "bob", 21), Right(5, "b", "user", "bob", 21)}))
	expect("before the reload", 3, "aaaa/carl/user:ann+user:bob", "aaaa/bob/", "bbbb/bob/", "bbbb/fay/", "cccc/gil/user:bob")
	names := func(t *connect.Target) *connect.Target {
		return &connect.Target{Schema: t.Schema, Name: t.Name, Keys: t.Keys}
	}
	for _, table := range []*connect.Target{files, rights} {
		table.Mark, err = d.(connect.Reloader).StartReload(ctx, names(table), "r1")
		must("start of a reload", err)
	}
	// File 5 comes older than the store has it, but it is there.
	must("reload", d.Apply(ctx, files, []connect.Row{wide(File(1, a, "carl", 22)), wide(File(5, c, "gil", 22)), wide(File(6, a, "new", 22))}))
	must("reload", d.Apply(ctx, rights, []connect.Row{Right(1, "a", "user", "ann", 22)}))
	_ = d.Close()
	d, err = open()
	must("open again", err)
	must("prepare", d.Prepare(ctx, files))
	end := func(table *connect.Target, want int64) {
		t.Helper()
		if n, err := d.(connect.Reloader).EndReload(ctx, names(table), table.Mark, true); err != nil || n != want {
			t.Fatalf("the end of the reload of %s: %d removed, %v", table.Name, n, err)
		}
	}
	end(files, 2)
	expect("documents that did not come again", 1, "aaaa/carl/user:ann+user:bob", "cccc/gil/user:bob", "aaaa/new/")
	end(rights, 2)
	end(files, 0)
	end(rights, 0)
	expect("rights that did not come again", 0, "aaaa/carl/user:ann", "cccc/gil/", "aaaa/new/")
	files.Mark, rights.Mark = "", ""
	must("live again", d.Apply(ctx, files, []connect.Row{wide(File(2, a, "bob", 23))}))
	expect("live again", 1, "aaaa/carl/user:ann", "cccc/gil/", "aaaa/new/", "aaaa/bob/")
}
