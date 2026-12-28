// Package fake stands in for an OpenSearch or Elasticsearch server. Only tests import it.
package fake

import (
	"bufio"
	"cmp"
	"encoding/json"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"

	"dcraft/platform/internal/connect/vectors"
	"dcraft/platform/internal/connect/vectors/stem"
	"dcraft/platform/internal/connect/vectors/storetest"
)

type object = map[string]any

// Server behaves the way the documentation of OpenSearch describes it, as far as the store uses it:
// a search sees a change only after a refresh, reading by id sees it at once. It is not
// OpenSearch: a test with it says nothing about what the real server does differently.
type Server struct {
	Elastic  bool // answer as Elasticsearch
	mu       sync.Mutex
	indexes  map[string]*index
	problems []string
}

type index struct {
	mapping     object
	docs, shown map[string]object
}

func (f *Server) bad(what string) { f.problems = append(f.problems, what) }

func (f *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	say := func(status int, v any) { w.WriteHeader(status); _ = json.NewEncoder(w).Encode(v) }
	raw, _ := io.ReadAll(r.Body)
	var in object
	named, what, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/"), "/")
	if what != "_bulk" && len(raw) > 0 && json.Unmarshal(raw, &in) != nil {
		f.bad("a body that is not JSON for " + r.URL.Path)
	}
	if named == "" && f.Elastic {
		say(200, object{"tagline": "You Know, for Search", "version": object{"number": "9.6.0", "build_flavor": "default"}})
		return
	}
	if named == "" {
		say(200, object{"version": object{"distribution": "opensearch", "number": "2.19.1"}})
		return
	}
	x := f.indexes[named]
	if r.Method == http.MethodPut && what == "" {
		if x != nil {
			say(400, object{"error": object{"type": "resource_already_exists_exception"}})
			return
		}
		f.indexes[named] = &index{mapping: in["mappings"].(object)["properties"].(object), docs: map[string]object{}, shown: map[string]object{}}
		say(200, object{"acknowledged": true})
		return
	}
	if x == nil {
		say(404, object{"error": object{"type": "index_not_found_exception"}})
		return
	}
	switch r.Method + " " + what {
	case "DELETE ":
		delete(f.indexes, named)
		say(200, object{})
	case "GET _mapping":
		say(200, object{named: object{"mappings": object{"properties": x.mapping}}})
	case "PUT _mapping":
		for k, v := range in["properties"].(object) {
			x.mapping[k] = v
		}
		say(200, object{})
	case "POST _bulk":
		items := f.bulk(x, raw)
		if r.URL.Query().Get("refresh") == "true" {
			x.refresh()
		}
		say(200, object{"errors": slices.ContainsFunc(items, func(i object) bool {
			for _, v := range i {
				return v.(object)["status"].(int) >= 300
			}
			return false
		}), "items": items})
	case "POST _refresh":
		x.refresh()
		say(200, object{})
	case "POST _flush", "POST _forcemerge":
		say(200, object{})
	case "GET _stats/docs":
		say(200, object{"_all": object{"total": object{"docs": object{"deleted": 0}}}})
	case "POST _mget":
		docs := []object{}
		for _, id := range in["ids"].([]any) {
			d, ok := x.docs[id.(string)]
			docs = append(docs, object{"_id": id, "found": ok, "_source": d})
		}
		say(200, object{"docs": docs})
	case "POST _count":
		say(200, object{"count": len(f.search(x, object{"size": 1e9, "query": in["query"]})), "_shards": object{"failed": 0}})
	case "POST _search":
		say(200, object{"timed_out": false, "_shards": object{"failed": 0}, "hits": object{"total": object{"value": len(x.shown)}, "hits": f.search(x, in)}})
	default:
		f.bad("an unknown request " + r.Method + " " + r.URL.Path)
		say(400, object{})
	}
}

func (x *index) refresh() {
	x.shown = map[string]object{}
	for k, v := range x.docs {
		x.shown[k] = v
	}
}

func (f *Server) bulk(x *index, raw []byte) (items []object) {
	lines := bufio.NewScanner(strings.NewReader(string(raw)))
	lines.Buffer(nil, 20<<20)
	next := func() (o object) {
		if !lines.Scan() || json.Unmarshal(lines.Bytes(), &o) != nil {
			f.bad("a bulk request with a missing line")
		}
		return o
	}
	for lines.Scan() {
		var head object
		_ = json.Unmarshal(lines.Bytes(), &head)
		for action, v := range head {
			id, status := v.(object)["_id"].(string), 200
			old, there := x.docs[id]
			switch action {
			case "index":
				doc := next()
				for field, value := range doc {
					if x.mapping[field] == nil {
						f.bad("the field " + field + " is not in the mapping")
					}
					if v, isVector := value.([]any); field == vectors.FieldVector && (!isVector || len(v) != storetest.Dims) {
						f.bad("an embedding of the wrong length")
					}
				}
				x.docs[id] = doc
			case "delete":
				if !there {
					status = 404
				}
				delete(x.docs, id)
			case "update":
				script := next()["script"].(object)
				if !there {
					status = 404
					break
				}
				doc := object{}
				for k, v := range old {
					doc[k] = v
				}
				for k, v := range script["params"].(object)["set"].(object) {
					doc[k] = v
				}
				x.docs[id] = doc
			default:
				f.bad("an unknown action " + action)
			}
			items = append(items, object{action: object{"_id": id, "status": status}})
		}
	}
	return items
}

// score is 0 for a document that does not fit.
func (f *Server) score(d, q object) float64 {
	for kind, v := range q {
		body, _ := v.(object)
		switch kind {
		case "match_all":
			return 1
		case "function_score": // by chance; the order of a map is chance enough
			return f.score(d, body["query"].(object))
		case "terms", "term":
			for field, want := range body {
				values, _ := want.([]any)
				if kind == "term" {
					values = []any{want.(object)["value"]}
				}
				if len(values) == 0 {
					f.bad("a condition without values")
				}
				have, isList := d[field].([]any)
				if !isList {
					have = []any{d[field]}
				}
				if slices.ContainsFunc(have, func(h any) bool { return slices.Contains(values, h) }) {
					return 1
				}
			}
			return 0
		case "multi_match":
			fields, _ := body["fields"].([]any)
			if body["type"] != "most_fields" || len(fields) < 2 {
				f.bad("a search in several fields that is not as documented")
			}
			n, asked := 0.0, map[string]bool{}
			for _, w := range vectors.WordsOf(body["query"].(string)) {
				asked[stem.German(w)], asked[stem.English(w)] = true, true
			}
			for _, w := range vectors.WordsOf(d[fields[0].(string)].(string)) {
				if asked[stem.German(w)] || asked[stem.English(w)] {
					n++
				}
			}
			return n
		case "match":
			n := 0.0
			for field, want := range body {
				for _, w := range vectors.WordsOf(want.(object)["query"].(string)) {
					n += float64(strings.Count(strings.ToLower(d[field].(string)), w))
				}
			}
			return n
		case "bool":
			sum := 0.0
			for part, list := range body {
				for _, c := range list.([]any) {
					s := f.score(d, c.(object))
					if s == 0 {
						return 0
					}
					if part == "must" {
						sum += s
					} else if part != "filter" {
						f.bad("an unknown part " + part)
					}
				}
			}
			return max(sum, 1)
		case "knn":
			if field, ok := body["field"].(string); ok != f.Elastic {
				f.bad("a search for the nearest in the way of the other product")
			} else if ok {
				if k, _ := body["num_candidates"].(float64); k < body["k"].(float64) || k > 10_000 {
					f.bad("a number of candidates that Elasticsearch refuses")
				}
				if f.score(d, body["filter"].(object)) == 0 {
					return 0
				}
				return 1 + storetest.Cosine(numbers(body["query_vector"]), numbers(d[field]))
			}
			for field, k := range body {
				if f.score(d, k.(object)["filter"].(object)) == 0 {
					return 0
				}
				return 1 + storetest.Cosine(numbers(k.(object)["vector"]), numbers(d[field]))
			}
		}
		f.bad("an unknown query " + kind)
	}
	return 0
}

func numbers(v any) (out []float32) {
	for _, n := range v.([]any) {
		out = append(out, float32(n.(float64)))
	}
	return out
}

func (f *Server) search(x *index, in object) []object {
	out := []object{}
	after, _ := in["search_after"].([]any)
	order := func(o object) string { // the only sorting that the store asks for: by one field
		sort, _ := in["sort"].([]any)
		if len(sort) == 0 {
			return ""
		}
		for field := range sort[0].(object) {
			if v, ok := o["_source"].(object)[field].(string); ok {
				return v
			}
		}
		return o["_id"].(string)
	}
	for id, d := range x.shown {
		if s := f.score(d, in["query"].(object)); s > 0 && (len(after) == 0 || order(object{"_id": id, "_source": d}) > after[0].(string)) {
			out = append(out, object{"_id": id, "_score": s, "_source": d})
		}
	}
	slices.SortFunc(out, func(a, b object) int {
		if in["sort"] != nil {
			return cmp.Compare(order(a), order(b))
		}
		return cmp.Compare(b["_score"].(float64), a["_score"].(float64))
	})
	size, _ := strconv.Atoi(strconv.FormatFloat(in["size"].(float64), 'f', 0, 64))
	return out[:min(len(out), size)]
}

func New() *Server { return &Server{indexes: map[string]*index{}} }

// Refresh shows all changes to searches, as the real server does by itself every second.
func (f *Server) Refresh() {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, x := range f.indexes {
		x.refresh()
	}
}

// Docs returns what is stored in an index.
func (f *Server) Docs(name string) (out []map[string]any) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if x := f.indexes[name]; x != nil {
		for _, d := range x.docs {
			out = append(out, d)
		}
	}
	return out
}

// Add puts a document into an index that somebody else made.
func (f *Server) Add(name, id string, doc map[string]any) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.indexes[name] == nil {
		f.indexes[name] = &index{mapping: object{}, docs: map[string]object{}, shown: map[string]object{}}
	}
	f.indexes[name].docs[id] = doc
	f.indexes[name].refresh()
}

// Problems lists requests that the documentation does not allow.
func (f *Server) Problems() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return strings.Join(slices.Compact(f.problems), "\n")
}
