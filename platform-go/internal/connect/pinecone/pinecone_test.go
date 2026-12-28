package pinecone

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"

	"dcraft/platform/internal/connect"
	_ "dcraft/platform/internal/connect/localtest"
	"dcraft/platform/internal/connect/vectors"
	"dcraft/platform/internal/connect/vectors/searchtest"
	"dcraft/platform/internal/connect/vectors/storetest"
)

// fake behaves the way Pinecone's documentation describes it. A write becomes visible only after
// three queries, so code that does not wait reads old data. It is not Pinecone: this test says
// nothing about what the real service does differently from its documentation.
type fake struct {
	mu       sync.Mutex
	index    object
	shown    map[string]map[string]vector
	waiting  []func()
	lsn      int
	queries  int
	problems []string
}

func (f *fake) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var in struct {
		Vectors   []vector        `json:"vectors"`
		IDs       []string        `json:"ids"`
		DeleteAll bool            `json:"deleteAll"`
		Namespace string          `json:"namespace"`
		Filter    object          `json:"filter"`
		Vector    []float32       `json:"vector"`
		Words     *vectors.Sparse `json:"sparseVector"`
		TopK      int             `json:"topK"`
		Metadata  bool            `json:"includeMetadata"`
	}
	raw := object{}
	d := json.NewDecoder(r.Body)
	if r.URL.Path == "/indexes" {
		_ = d.Decode(&raw)
	} else {
		_ = d.Decode(&in)
	}
	if r.Header.Get("Api-Key") != "k" || r.Header.Get("X-Pinecone-Api-Version") == "" {
		f.problems = append(f.problems, "a request without key or version")
	}
	say := func(v any) { _ = json.NewEncoder(w).Encode(v) }
	later := func(do func()) {
		f.lsn++
		f.waiting = append(f.waiting, do)
		w.Header().Set("x-pinecone-request-lsn", fmt.Sprint(f.lsn))
		say(object{})
	}
	query := r.URL.Query()
	space := f.shown[query.Get("namespace")]
	switch r.URL.Path {
	case "/indexes":
		raw["host"], raw["status"] = "http://"+r.Host, object{"ready": true, "state": "Ready"}
		f.index = raw
		w.WriteHeader(http.StatusCreated)
		say(raw)
	case "/indexes/docs":
		if f.index == nil {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		say(f.index)
	case "/vectors/upsert":
		for _, v := range in.Vectors {
			if v.Words != nil && (len(v.Words.Indices) == 0 || len(v.Words.Indices) > 2048 || len(v.Words.Indices) != len(v.Words.Values)) {
				f.problems = append(f.problems, "words that Pinecone refuses")
			}
			for k, m := range v.Metadata {
				if list, isList := m.([]any); m == nil || isList && len(list) == 0 {
					f.problems = append(f.problems, "empty metadata in "+k)
				} else if _, nested := m.(map[string]any); nested {
					f.problems = append(f.problems, "nested metadata in "+k)
				}
			}
		}
		later(func() {
			if f.shown[in.Namespace] == nil {
				f.shown[in.Namespace] = map[string]vector{}
			}
			for _, v := range in.Vectors {
				f.shown[in.Namespace][v.ID] = v
			}
		})
	case "/vectors/delete":
		if f.shown[in.Namespace] == nil && len(f.waiting) == 0 {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		later(func() {
			if in.DeleteAll {
				delete(f.shown, in.Namespace)
			}
			for _, id := range in.IDs {
				delete(f.shown[in.Namespace], id)
			}
		})
	case "/describe_index_stats":
		spaces := object{}
		for ns, have := range f.shown {
			spaces[ns] = object{"vectorCount": len(have)}
		}
		say(object{"namespaces": spaces})
	case "/query":
		if f.queries++; f.queries%3 == 0 {
			f.show()
		}
		w.Header().Set("x-pinecone-max-indexed-lsn", fmt.Sprint(f.lsn-len(f.waiting)))
		say(object{"matches": f.nearest(in.Namespace, in.Vector, in.Words, in.Filter, in.TopK, in.Metadata)})
	case "/vectors/fetch":
		out := map[string]vector{}
		for _, id := range query["ids"] {
			if v, ok := space[id]; ok {
				out[id] = v
			}
		}
		say(object{"vectors": out})
	case "/vectors/fetch_by_metadata":
		out := map[string]vector{}
		for id, v := range f.shown[in.Namespace] {
			if f.fits(v.Metadata, in.Filter) {
				out[id] = v
			}
		}
		say(object{"vectors": out})
	case "/vectors/list":
		ids := []any{}
		for id := range space {
			ids = append(ids, object{"id": id})
		}
		say(object{"vectors": ids})
	default:
		f.problems = append(f.problems, "an unknown path "+r.URL.Path)
		w.WriteHeader(http.StatusNotFound)
	}
}

// fits understands the part of the filter language that the store uses. $in on a field with a
// list means that one of its entries is among the values.
func (f *fake) fits(meta, filter object) bool {
	for name, want := range filter {
		if name == "$and" {
			for _, part := range want.([]any) {
				if !f.fits(meta, part.(object)) {
					return false
				}
			}
			continue
		}
		have, isList := meta[name].([]any)
		if !isList {
			have = []any{meta[name]}
		}
		for op, value := range want.(object) {
			values := []any{value}
			if op == "$in" {
				if values = value.([]any); len(values) == 0 {
					f.problems = append(f.problems, "an empty $in")
				}
			} else if op != "$eq" {
				f.problems = append(f.problems, "an unknown operator "+op)
			}
			if !slices.ContainsFunc(have, func(h any) bool { return slices.Contains(values, h) }) {
				return false
			}
		}
	}
	return true
}

func (f *fake) nearest(ns string, to []float32, words *vectors.Sparse, filter object, most int, meta bool) []object {
	if len(to) != storetest.Dims || most < 1 || most > 10_000 {
		f.problems = append(f.problems, "a query that Pinecone refuses")
	}
	out := []object{}
	for id, v := range f.shown[ns] {
		if f.fits(v.Metadata, filter) {
			m := object{"id": id, "score": storetest.Cosine(to, v.Values)}
			if words != nil { // both products are added up, and only an index with "dotproduct" does it
				if m["score"] = dot(to, v.Values) + times(words, v.Words); f.metric() != "dotproduct" {
					f.problems = append(f.problems, "words in an index with another distance")
				}
			}
			if meta {
				m["metadata"] = v.Metadata
			}
			out = append(out, m)
		}
	}
	slices.SortFunc(out, func(a, b object) int { return cmp.Compare(b["score"].(float64), a["score"].(float64)) })
	return out[:min(len(out), most)]
}

func (f *fake) metric() any {
	return f.index["schema"].(object)["fields"].(object)["_values"].(object)["metric"]
}

func dot(a, b []float32) (out float64) {
	for i := range a {
		out += float64(a[i]) * float64(b[i])
	}
	return out
}

func times(a, b *vectors.Sparse) (out float64) {
	if b == nil {
		return 0
	}
	for i, n := range a.Indices {
		if at := slices.Index(b.Indices, n); at >= 0 {
			out += float64(a.Values[i]) * float64(b.Values[at])
		}
	}
	return out
}

func (f *fake) show() {
	for _, do := range f.waiting {
		do()
	}
	f.waiting = nil
}

func TestStore(t *testing.T) {
	f, e := &fake{shown: map[string]map[string]vector{}}, storetest.NewEmbeds(t)
	server := httptest.NewServer(f)
	defer server.Close()
	own := connect.Settings{"api_key": "k", "index": "docs", "cloud": "aws", "region": "us-east-1"}
	raw := func(_ context.Context, s connect.Settings, c vectors.Config) (vectors.Store, error) {
		return newStore(s, c, server.URL, true, nil)
	}
	open := func(s connect.Settings) (connect.Destination, error) {
		return vectors.New(context.Background(), s, raw)
	}
	storetest.Run(t, e, own, open, func(table string) (out []storetest.Found) {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.show()
		for _, v := range f.shown[namespace(storetest.Schema+"."+table)] {
			if len(v.Values) != storetest.Dims {
				t.Fatal("the embedding is gone")
			}
			one := storetest.Found{Text: v.Metadata[vectors.FieldText].(string), Owner: v.Metadata["owner"].(string)}
			one.Readers, one.Limited = storetest.List(v.Metadata[vectors.FieldReaders], nobody), storetest.List(v.Metadata[vectors.FieldLimited], nobody)
			out = append(out, one)
		}
		return out
	})
	outside(t, f, raw, own)
	searchtest.Run(t, e, own, raw, func() {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.show()
	})
	if len(f.problems) > 0 {
		t.Fatal(strings.Join(f.problems, "\n"))
	}
}

func TestWords(t *testing.T) {
	f, e := &fake{shown: map[string]map[string]vector{}}, storetest.NewEmbeds(t)
	server := httptest.NewServer(f)
	defer server.Close()
	own := connect.Settings{"api_key": "k", "index": "docs", "cloud": "aws", "region": "us-east-1", "metric": "dot"}
	open := func(_ context.Context, s connect.Settings, c vectors.Config) (vectors.Store, error) {
		return newStore(s, c, server.URL, true, nil)
	}
	searchtest.Forms(t, e, own, open, func() {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.show()
	})
	if len(f.problems) > 0 {
		t.Fatal(strings.Join(f.problems, "\n"))
	}
	own["metric"], own["word_forms"] = "cosine", "german"
	d, err := vectors.New(context.Background(), storetest.Settings(e, own), open)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	if err := d.Check(context.Background()); err == nil || !strings.Contains(err.Error(), "distance dot") {
		t.Fatalf("words with another distance: %v", err)
	}
}

// The base closes every destination that is not nil, also after an error.
func TestNoIndexIsATrueNil(t *testing.T) {
	e := storetest.NewEmbeds(t)
	d, err := vectors.New(context.Background(), storetest.Settings(e, connect.Settings{"api_key": "k"}), openStore)
	if err == nil || d != nil {
		t.Fatal("it was opened without an index")
	}
}

// outside reads a namespace as the leak scan does.
func outside(t *testing.T, f *fake, open vectors.Opener, own connect.Settings) {
	s, err := open(context.Background(), own, vectors.Config{})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	for ns, have := range f.shown {
		got, err := s.(*store).sample(context.Background(), vectors.Outside{Collection: ns}, 3)
		if want := min(3, len(have)); err != nil || got.Random || len(got.Entries) != want || got.Total != int64(len(have)) {
			t.Fatalf("read %+v of %d, %v", got, len(have), err)
		}
	}
}
