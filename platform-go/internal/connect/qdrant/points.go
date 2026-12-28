package qdrant

import (
	"context"
	"fmt"
	"net/http"
	"net/url"

	"dcraft/platform/internal/connect/vectors"
)

// Writes are confirmed after they are applied and go through one node, and records are read
// from most copies, so that a cluster also returns what was written last.
var (
	written = url.Values{"wait": {"true"}, "ordering": {"strong"}}
	newest  = url.Values{"consistency": {"majority"}}
)

type done struct {
	Status string `json:"status"`
}

func (s *store) write(ctx context.Context, method, at string, in object) error {
	var out struct {
		Result done `json:"result"`
	}
	if _, err := s.api.Do(ctx, method, at, written, in, &out); err != nil {
		return refused(err)
	}
	return finished(out.Result)
}

func finished(d done) error {
	if d.Status != "completed" {
		return fmt.Errorf("Qdrant took the change but did not finish it in time (%s)", d.Status)
	}
	return nil
}

// refused marks what is wrong with a row. Qdrant takes any JSON, so only its size can be.
func refused(err error) error {
	if vectors.Status(err) == http.StatusRequestEntityTooLarge {
		return fmt.Errorf("%w: %w", vectors.ErrContent, err)
	}
	return err
}

type point struct {
	ID      string `json:"id"`
	Vector  any    `json:"vector"`
	Payload object `json:"payload"`
}

func (s *store) upsert(ctx context.Context, full string, points []any) error {
	for _, part := range vectors.BySize(points, 1000, mostBytes) {
		if err := s.write(ctx, http.MethodPut, path(full, "/points"), object{"points": part}); err != nil {
			return err
		}
	}
	return nil
}

func recordsFrom(points []point) []vectors.Record {
	out := make([]vectors.Record, len(points))
	for i, p := range points {
		out[i].ID = p.ID
		out[i].Body, _ = p.Payload[vectors.FieldBody].(string)
		find, _ := p.Payload[vectors.FieldFind].([]any)
		for _, f := range find {
			if t, ok := f.(string); ok {
				out[i].Find = append(out[i].Find, t)
			}
		}
	}
	return out
}

func (s *store) Records(ctx context.Context, p *vectors.Place, ids []string) ([]vectors.Record, error) {
	var out struct {
		Result []point `json:"result"`
	}
	_, err := s.api.Do(ctx, http.MethodPost, path(records(p), "/points"), newest, object{"ids": ids, "with_payload": true}, &out)
	if vectors.Status(err) == http.StatusNotFound {
		return nil, fmt.Errorf("%w: %w", vectors.ErrMissing, err)
	}
	return recordsFrom(out.Result), err
}

func (s *store) Search(ctx context.Context, p *vectors.Place, find []string, from string) ([]vectors.Record, string, error) {
	in := object{"limit": page, "with_payload": true}
	if find != nil {
		in["filter"] = anyOf(vectors.FieldFind, find)
	}
	if from != "" {
		in["offset"] = from
	}
	var out struct {
		Result struct {
			Points []point `json:"points"`
			Next   *string `json:"next_page_offset"`
		} `json:"result"`
	}
	if _, err := s.api.Do(ctx, http.MethodPost, path(records(p), "/points/scroll"), newest, in, &out); err != nil {
		return nil, "", err
	}
	next := ""
	if out.Result.Next != nil {
		next = *out.Result.Next
	}
	return recordsFrom(out.Result.Points), next, nil
}

func anyOf(field string, values []string) object {
	return object{"must": []any{object{"key": field, "match": object{"any": values}}}}
}

func (s *store) PutRecords(ctx context.Context, p *vectors.Place, recs []vectors.Record) error {
	points := make([]any, len(recs))
	for i, r := range recs {
		points[i] = point{ID: r.ID, Vector: object{}, Payload: object{vectors.FieldFind: r.Find, vectors.FieldBody: r.Body}}
	}
	return s.upsert(ctx, records(p), points)
}

func (s *store) DropRecords(ctx context.Context, p *vectors.Place, ids []string) error {
	return s.write(ctx, http.MethodPost, path(records(p), "/points/delete"), object{"points": ids})
}

// besides is what is kept next to the text. A column without a value is sent as null, which
// removes an older value.
func besides(p *vectors.Place, meta []any, who vectors.Access) object {
	out := object{vectors.FieldReaders: who.Readers, vectors.FieldLimited: who.Limited}
	if meta != nil {
		for i, c := range p.Columns {
			out[c.Name] = vectors.JSON(c.Type, meta[i])
		}
	}
	return out
}

func (s *store) Put(ctx context.Context, p *vectors.Place, list []vectors.Piece) error {
	words, err := s.Words(ctx, p)
	if err != nil {
		return err
	}
	points := make([]any, len(list))
	for i, x := range list {
		var v any = x.Vector
		if words {
			v = object{"": x.Vector, wordVector: vectors.Weigh(x.Text, s.cfg.Forms, 0)}
		}
		o := besides(p, x.Meta, x.Access)
		o[vectors.FieldDoc], o[vectors.FieldNo], o[vectors.FieldText] = x.Doc, x.No, x.Text
		points[i] = point{ID: vectors.PieceID(x.Doc, x.No), Vector: v, Payload: o}
	}
	return s.upsert(ctx, pieces(p), points)
}

func (s *store) batch(ctx context.Context, p *vectors.Place, operations []any) error {
	for _, part := range vectors.BySize(operations, 200, mostBytes) {
		var out struct {
			Result []done `json:"result"`
		}
		if _, err := s.api.Do(ctx, http.MethodPost, path(pieces(p), "/points/batch"), written, object{"operations": part}, &out); err != nil {
			return refused(err)
		}
		for _, d := range out.Result {
			if err := finished(d); err != nil {
				return err
			}
		}
	}
	return nil
}

// Patch works by filter: by id, Qdrant refuses the whole request when one point is not there.
func (s *store) Patch(ctx context.Context, p *vectors.Place, patches []vectors.Patch) error {
	ops := make([]any, len(patches))
	for i, x := range patches {
		ops[i] = object{"set_payload": object{"payload": besides(p, x.Meta, x.Access), "filter": anyOf(vectors.FieldDoc, []string{x.Doc})}}
	}
	return s.batch(ctx, p, ops)
}

func (s *store) Drop(ctx context.Context, p *vectors.Place, drops []vectors.Drop) error {
	ops := make([]any, len(drops))
	for i, x := range drops {
		filter := object{"must": []any{object{"key": vectors.FieldDoc, "match": object{"value": x.Doc}},
			object{"key": vectors.FieldNo, "range": object{"gte": x.From, "lt": x.To}}}}
		ops[i] = object{"delete": object{"filter": filter}}
	}
	return s.batch(ctx, p, ops)
}

func (s *store) Left(ctx context.Context, p *vectors.Place, docs []string) (int64, error) {
	var out struct {
		Result struct {
			Count int64 `json:"count"`
		} `json:"result"`
	}
	_, err := s.api.Do(ctx, http.MethodPost, path(pieces(p), "/points/count"), newest, object{"exact": true, "filter": anyOf(vectors.FieldDoc, docs)}, &out)
	return out.Result.Count, err
}

func (s *store) Empty(ctx context.Context, p *vectors.Place) error {
	names := []string{records(p)}
	if !p.RecordsOnly {
		names = []string{pieces(p), records(p)}
	}
	for _, n := range names {
		if err := s.write(ctx, http.MethodPost, path(n, "/points/delete"), object{"filter": object{}}); err != nil {
			return err
		}
	}
	return nil
}

// Purge can do nothing: Qdrant itself decides when it rewrites its files without deleted points.
// The description of the destination says so.
func (s *store) Purge(context.Context, *vectors.Place) error { return nil }
