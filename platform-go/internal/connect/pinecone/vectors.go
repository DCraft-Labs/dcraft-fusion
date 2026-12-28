package pinecone

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strconv"

	"dcraft/platform/internal/connect/vectors"
)

// Limits of Pinecone.
const (
	mostBytes    = 1_900_000 // of one request; the limit is 2 MB
	mostMetadata = 40_000    // of one vector; the limit is 40 KB
	mostExact    = 1 << 53   // Pinecone keeps numbers as 64-bit floats
	fetchAtOnce  = 100       // ids travel in the address, which cannot be long
	nobody       = "nobody"  // empty lists are not in the documentation, so an empty one is written like this
	deleteAtOnce = 1000
	mostWords    = 2048 // numbers of words in one vector
)

type vector struct {
	ID       string          `json:"id"`
	Values   []float32       `json:"values"`
	Metadata object          `json:"metadata"`
	Words    *vectors.Sparse `json:"sparseValues,omitempty"`
}

type found struct {
	Vectors    map[string]vector `json:"vectors"`
	Pagination struct {
		Next string `json:"next"`
	} `json:"pagination"`
}

func (s *store) upsert(ctx context.Context, ns string, list []any) error {
	for _, part := range vectors.BySize(list, deleteAtOnce, mostBytes) {
		if err := s.write(ctx, ns, "/vectors/upsert", object{"vectors": part, "namespace": ns}); err != nil {
			return err
		}
	}
	return nil
}

func fitting(v vector) (any, error) {
	raw, err := json.Marshal(v.Metadata)
	if err != nil {
		return nil, err
	}
	if len(raw) > mostMetadata {
		return nil, fmt.Errorf("%w: text, columns and rights of one piece are larger than the 40 KB that Pinecone allows", vectors.ErrContent)
	}
	return v, nil
}

func (s *store) remove(ctx context.Context, ns string, ids []string) error {
	for _, part := range vectors.Batches(ids, deleteAtOnce) {
		if err := s.write(ctx, ns, "/vectors/delete", object{"ids": part, "namespace": ns}); err != nil {
			return err
		}
	}
	return nil
}

// fetch reads by id, after everything written before is visible.
func (s *store) fetch(ctx context.Context, ns string, ids []string) (map[string]vector, error) {
	if err := s.settle(ctx, ns); err != nil {
		return nil, err
	}
	all := make(map[string]vector, len(ids))
	for _, part := range vectors.Batches(ids, fetchAtOnce) {
		var out found
		_, err := s.data.Do(ctx, http.MethodGet, "/vectors/fetch", url.Values{"ids": part, "namespace": {ns}}, nil, &out)
		if vectors.Status(err) == http.StatusNotFound { // no such namespace yet
			return all, nil
		}
		if err != nil {
			return nil, err
		}
		for id, v := range out.Vectors {
			v.ID = id
			all[id] = v
		}
	}
	return all, nil
}

func recordsFrom(list map[string]vector) []vectors.Record {
	out := make([]vectors.Record, 0, len(list))
	for id, v := range list {
		r := vectors.Record{ID: id}
		r.Body, _ = v.Metadata[vectors.FieldBody].(string)
		find, _ := v.Metadata[vectors.FieldFind].([]any)
		for _, f := range find {
			if t, ok := f.(string); ok {
				r.Find = append(r.Find, t)
			}
		}
		out = append(out, r)
	}
	return out
}

func (s *store) Records(ctx context.Context, p *vectors.Place, ids []string) ([]vectors.Record, error) {
	list, err := s.fetch(ctx, records(p), ids)
	return recordsFrom(list), err
}

func (s *store) PutRecords(ctx context.Context, p *vectors.Place, recs []vectors.Record) error {
	list := make([]any, len(recs))
	for i, r := range recs {
		meta := object{vectors.FieldBody: r.Body}
		if len(r.Find) > 0 {
			meta[vectors.FieldFind] = r.Find
		}
		var err error
		if list[i], err = fitting(vector{ID: r.ID, Values: s.unit(), Metadata: meta}); err != nil {
			return err
		}
	}
	return s.upsert(ctx, records(p), list)
}

func (s *store) DropRecords(ctx context.Context, p *vectors.Place, ids []string) error {
	return s.remove(ctx, records(p), ids)
}

func (s *store) Search(ctx context.Context, p *vectors.Place, find []string, from string) ([]vectors.Record, string, error) {
	ns := records(p)
	if err := s.settle(ctx, ns); err != nil {
		return nil, "", err
	}
	if find == nil {
		return s.list(ctx, ns, from)
	}
	out, err := s.lookup(ctx, ns, vectors.FieldFind, find, fetchAtOnce, from)
	return recordsFrom(out.Vectors), out.Pagination.Next, err
}

// lookup finds vectors by a field that holds text.
func (s *store) lookup(ctx context.Context, ns, field string, values []string, limit int, from string) (out found, err error) {
	in := object{"namespace": ns, "limit": limit, "filter": object{field: object{"$in": values}}}
	if from != "" {
		in["paginationToken"] = from
	}
	_, err = s.data.Do(ctx, http.MethodPost, "/vectors/fetch_by_metadata", nil, in, &out)
	if vectors.Status(err) == http.StatusNotFound {
		return found{}, nil
	}
	return out, err
}

func (s *store) list(ctx context.Context, ns, from string) ([]vectors.Record, string, error) {
	ids, next, err := s.ids(ctx, ns, from)
	if err != nil || len(ids) == 0 {
		return nil, "", err
	}
	list, err := s.fetch(ctx, ns, ids)
	return recordsFrom(list), next, err
}

func (s *store) ids(ctx context.Context, ns, from string) (ids []string, next string, err error) {
	query := url.Values{"namespace": {ns}, "limit": {strconv.Itoa(fetchAtOnce)}}
	if from != "" {
		query.Set("paginationToken", from)
	}
	var out struct {
		Vectors []struct {
			ID string `json:"id"`
		} `json:"vectors"`
		Pagination struct {
			Next string `json:"next"`
		} `json:"pagination"`
	}
	_, err = s.data.Do(ctx, http.MethodGet, "/vectors/list", query, nil, &out)
	if vectors.Status(err) == http.StatusNotFound || err == nil && len(out.Vectors) == 0 {
		return nil, "", nil
	}
	for _, v := range out.Vectors {
		ids = append(ids, v.ID)
	}
	return ids, out.Pagination.Next, err
}

func pieceID(doc string, no int) string { return doc + "#" + strconv.Itoa(no) }

// value turns a value into one of the types that Pinecone knows. ok is false for "leave it out".
func value(kind string, v any) (out any, ok bool) {
	switch v := vectors.JSON(kind, v).(type) {
	case nil:
		return nil, false
	case bool, float64, string:
		return v, true
	case int64:
		if v > mostExact || v < -mostExact {
			return strconv.FormatInt(v, 10), true
		}
		return v, true
	case []any:
		names := make([]string, 0, len(v))
		for _, e := range v {
			if t, isText := e.(string); isText {
				names = append(names, t)
			}
		}
		if len(names) == len(v) {
			return names, len(names) > 0
		}
		raw, _ := json.Marshal(v)
		return string(raw), true
	default:
		raw, err := json.Marshal(v)
		return string(raw), err == nil
	}
}

func set(o object, p *vectors.Place, meta []any, who vectors.Access) object {
	for field, list := range map[string][]string{vectors.FieldReaders: who.Readers, vectors.FieldLimited: who.Limited} {
		if len(list) == 0 {
			list = []string{nobody}
		}
		o[field] = list
	}
	if meta != nil {
		for i, c := range p.Columns {
			if v, ok := value(c.Type, meta[i]); ok {
				o[c.Name] = v
			}
		}
	}
	return o
}

func (s *store) Put(ctx context.Context, p *vectors.Place, list []vectors.Piece) error {
	out := make([]any, len(list))
	for i, x := range list {
		o := set(object{vectors.FieldDoc: x.Doc, vectors.FieldNo: x.No, vectors.FieldText: x.Text}, p, x.Meta, x.Access)
		var err error
		v := vector{ID: pieceID(x.Doc, x.No), Values: x.Vector, Metadata: o}
		if s.words() {
			if w := vectors.Weigh(x.Text, s.cfg.Forms, mostWords); len(w.Indices) > 0 { // an empty list is refused
				v.Words = &w
			}
		}
		if out[i], err = fitting(v); err != nil {
			return err
		}
	}
	return s.upsert(ctx, pieces(p), out)
}

// Patch reads the vectors and writes them back with new metadata. Pinecone's own update cannot
// take a field away, and changes one vector per request.
func (s *store) Patch(ctx context.Context, p *vectors.Place, patches []vectors.Patch) error {
	type part struct {
		patch vectors.Patch
		no    int
	}
	var all []part
	for _, x := range patches {
		for no := range x.Pieces {
			all = append(all, part{x, no})
		}
	}
	ns := pieces(p)
	for _, some := range vectors.Batches(all, fetchAtOnce) {
		ids := make([]string, len(some))
		for i, x := range some {
			ids[i] = pieceID(x.patch.Doc, x.no)
		}
		have, err := s.fetch(ctx, ns, ids)
		if err != nil {
			return err
		}
		var out []any
		for i, x := range some {
			v, there := have[ids[i]]
			if !there {
				continue
			}
			old := v.Metadata
			if x.patch.Meta != nil { // only what belongs to the piece itself stays
				old = object{}
				for _, f := range []string{vectors.FieldDoc, vectors.FieldNo, vectors.FieldText} {
					old[f] = v.Metadata[f]
				}
			}
			v.Metadata = set(old, p, x.patch.Meta, x.patch.Access)
			one, err := fitting(v)
			if err != nil {
				return err
			}
			out = append(out, one)
		}
		if err := s.upsert(ctx, ns, out); err != nil {
			return err
		}
	}
	return nil
}

func (s *store) Drop(ctx context.Context, p *vectors.Place, drops []vectors.Drop) error {
	var ids []string
	for _, x := range drops {
		for no := x.From; no < x.To; no++ {
			ids = append(ids, pieceID(x.Doc, no))
		}
	}
	return s.remove(ctx, pieces(p), ids)
}

// Left says how many are found on the first page, which is enough to know that some are left.
func (s *store) Left(ctx context.Context, p *vectors.Place, docs []string) (int64, error) {
	ns, n := pieces(p), int64(0)
	if err := s.settle(ctx, ns); err != nil {
		return 0, err
	}
	for _, part := range vectors.Batches(docs, 1000) {
		out, err := s.lookup(ctx, ns, vectors.FieldDoc, part, 10, "")
		if err != nil {
			return 0, err
		}
		n += int64(len(out.Vectors))
	}
	return n, nil
}

func (s *store) Empty(ctx context.Context, p *vectors.Place) error {
	names := []string{records(p)}
	if !p.RecordsOnly {
		names = []string{pieces(p), records(p)}
	}
	for _, ns := range names {
		if err := s.write(ctx, ns, "/vectors/delete", object{"deleteAll": true, "namespace": ns}); err != nil {
			return err
		}
	}
	return nil
}

// Purge can do nothing: Pinecone decides when removed data leaves its storage. The description
// of the destination says so.
func (s *store) Purge(context.Context, *vectors.Place) error { return nil }
