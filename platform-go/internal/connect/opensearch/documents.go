package opensearch

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"time"

	"golang.org/x/sync/errgroup"

	"dcraft/platform/internal/connect/vectors"
)

const (
	fieldID   = "_cdc_id" // the id once more, because OpenSearch does not sort by its own
	page      = 500
	mostBytes = 10 << 20 // of one bulk request
	bulkTries = 6
)

// bulk is a list of actions, each with the lines that belong to it.
type bulk struct{ actions [][]byte }

func (b *bulk) add(lines ...any) {
	var out []byte
	for _, l := range lines {
		raw, _ := json.Marshal(l)
		out = append(append(out, raw...), '\n')
	}
	b.actions = append(b.actions, out)
}

// send writes the actions. Removed data and new rights must be visible at once, so those ask for a refresh.
func (s *store) send(ctx context.Context, index string, b *bulk, refresh bool) error {
	for start := 0; start < len(b.actions); {
		end, size := start, 0
		for end < len(b.actions) && (end == start || size+len(b.actions[end]) <= mostBytes) {
			size += len(b.actions[end])
			end++
		}
		if err := s.sendPart(ctx, index, bytes.Join(b.actions[start:end], nil), refresh); err != nil {
			return err
		}
		start = end
	}
	return nil
}

func (s *store) sendPart(ctx context.Context, index string, body []byte, refresh bool) error {
	query := url.Values{"refresh": {fmt.Sprint(refresh)}}
	for n := 1; ; n++ {
		var out struct {
			Errors bool `json:"errors"`
			Items  []map[string]struct {
				Status int `json:"status"`
				Error  struct {
					Type string `json:"type"`
				} `json:"error"`
			} `json:"items"`
		}
		if _, err := s.api.Do(ctx, http.MethodPost, "/"+index+"/_bulk", query, vectors.NDJSON(body), &out); err != nil {
			return err
		}
		busy := false
		if out.Errors {
			for _, item := range out.Items {
				for action, r := range item {
					switch {
					case r.Status < 300, r.Status == http.StatusNotFound && r.Error.Type != "index_not_found_exception" && action != "index":
						// A piece that is not there needs no change and no deletion.
					case r.Status == http.StatusTooManyRequests || r.Status == http.StatusServiceUnavailable:
						busy = true
					case r.Error.Type == "mapper_parsing_exception", r.Error.Type == "document_parsing_exception": // the newer name is of Elasticsearch
						return fmt.Errorf("%w: %s answered %d (%s)", vectors.ErrContent, s.kind.Title, r.Status, r.Error.Type)
					default:
						return fmt.Errorf("%s answered %d (%s) to a change", s.kind.Title, r.Status, r.Error.Type)
					}
				}
			}
		}
		if !busy {
			return nil
		}
		if n == bulkTries {
			return fmt.Errorf("%s is too busy", s.kind.Title)
		}
		select { // all of it again: writing twice gives the same documents
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Second << (n - 1)):
		}
	}
}

type act map[string]map[string]string

func action(kind, id string) act { return act{kind: {"_id": id}} }

func (s *store) PutRecords(ctx context.Context, p *vectors.Place, recs []vectors.Record) error {
	b := &bulk{}
	for _, r := range recs {
		b.add(action("index", r.ID), object{fieldID: r.ID, vectors.FieldFind: slices.Concat([]string{}, r.Find), vectors.FieldBody: r.Body})
	}
	return s.send(ctx, records(p), b, false)
}

func (s *store) DropRecords(ctx context.Context, p *vectors.Place, ids []string) error {
	b := &bulk{}
	for _, id := range ids {
		b.add(action("delete", id))
	}
	return s.send(ctx, records(p), b, false)
}

type source struct {
	Find []string `json:"_cdc_find"`
	Body string   `json:"_cdc_body"`
}

// Records reads by id, which also finds what was written a moment ago.
func (s *store) Records(ctx context.Context, p *vectors.Place, ids []string) ([]vectors.Record, error) {
	var out struct {
		Docs []struct {
			ID     string `json:"_id"`
			Found  bool   `json:"found"`
			Source source `json:"_source"`
			Error  *struct {
				Type string `json:"type"`
			} `json:"error"`
		} `json:"docs"`
	}
	_, err := s.api.Do(ctx, http.MethodPost, "/"+records(p)+"/_mget", nil, object{"ids": ids}, &out)
	if vectors.Status(err) == http.StatusNotFound {
		return nil, fmt.Errorf("%w: %w", vectors.ErrMissing, err)
	}
	if err != nil {
		return nil, err
	}
	var recs []vectors.Record
	for _, d := range out.Docs {
		if d.Error != nil && d.Error.Type == "index_not_found_exception" {
			return nil, vectors.ErrMissing
		}
		if d.Error != nil { // not "not there": nobody knows
			return nil, fmt.Errorf("%s could not read a record (%s)", s.kind.Title, d.Error.Type)
		}
		if d.Found {
			recs = append(recs, vectors.Record{ID: d.ID, Find: d.Source.Find, Body: d.Source.Body})
		}
	}
	return recs, nil
}

func (s *store) refresh(ctx context.Context, index string) error {
	_, err := s.api.Do(ctx, http.MethodPost, "/"+index+"/_refresh", nil, nil, nil)
	return err
}

type shards struct {
	Failed int `json:"failed"`
}

func (s shards) whole() error {
	if s.Failed > 0 {
		return fmt.Errorf("the store could not search %d parts of an index", s.Failed)
	}
	return nil
}

func (s *store) Search(ctx context.Context, p *vectors.Place, find []string, from string) ([]vectors.Record, string, error) {
	if from == "" {
		if err := s.refresh(ctx, records(p)); err != nil {
			return nil, "", err
		}
	}
	in := object{"size": page, "sort": []any{object{fieldID: "asc"}}, "query": object{"match_all": object{}}}
	if find != nil {
		in["query"] = object{"terms": object{vectors.FieldFind: find}}
	}
	if from != "" {
		in["search_after"] = []string{from}
	}
	var out struct {
		Shards shards `json:"_shards"`
		Hits   struct {
			Hits []struct {
				ID     string `json:"_id"`
				Source source `json:"_source"`
			} `json:"hits"`
		} `json:"hits"`
	}
	if _, err := s.api.Do(ctx, http.MethodPost, "/"+records(p)+"/_search", nil, in, &out); err != nil {
		return nil, "", err
	}
	if err := out.Shards.whole(); err != nil {
		return nil, "", err
	}
	recs := make([]vectors.Record, len(out.Hits.Hits))
	for i, h := range out.Hits.Hits {
		recs[i] = vectors.Record{ID: h.ID, Find: h.Source.Find, Body: h.Source.Body}
	}
	if len(recs) < page {
		return recs, "", nil
	}
	return recs, recs[len(recs)-1].ID, nil
}

// besides is what is kept next to the text.
func besides(p *vectors.Place, meta []any, who vectors.Access) object {
	out := object{vectors.FieldReaders: who.Readers, vectors.FieldLimited: who.Limited}
	if meta != nil {
		for i, c := range p.Columns {
			out[fieldName(c.Name)] = vectors.JSON(c.Type, meta[i])
		}
	}
	return out
}

func (s *store) Put(ctx context.Context, p *vectors.Place, list []vectors.Piece) error {
	b := &bulk{}
	for _, x := range list {
		o := besides(p, x.Meta, x.Access)
		o[vectors.FieldDoc], o[vectors.FieldNo], o[vectors.FieldText], o[vectors.FieldVector] = x.Doc, x.No, x.Text, x.Vector
		b.add(action("index", vectors.PieceID(x.Doc, x.No)), o)
	}
	return s.send(ctx, pieces(p), b, false)
}

// replace sets whole fields. A plain partial update would merge nested values, old into new.
const replace = "for (def e : params.set.entrySet()) { ctx._source[e.getKey()] = e.getValue() }"

func (s *store) Patch(ctx context.Context, p *vectors.Place, patches []vectors.Patch) error {
	b := &bulk{}
	for _, x := range patches {
		script := object{"script": object{"lang": "painless", "source": replace, "params": object{"set": besides(p, x.Meta, x.Access)}}}
		for no := range x.Pieces {
			b.add(action("update", vectors.PieceID(x.Doc, no)), script)
		}
	}
	return s.send(ctx, pieces(p), b, true)
}

func (s *store) Drop(ctx context.Context, p *vectors.Place, drops []vectors.Drop) error {
	b := &bulk{}
	for _, x := range drops {
		for no := x.From; no < x.To; no++ {
			b.add(action("delete", vectors.PieceID(x.Doc, no)))
		}
	}
	return s.send(ctx, pieces(p), b, true)
}

func (s *store) Left(ctx context.Context, p *vectors.Place, docs []string) (int64, error) {
	if err := s.refresh(ctx, pieces(p)); err != nil {
		return 0, err
	}
	var out struct {
		Count  int64  `json:"count"`
		Shards shards `json:"_shards"`
	}
	_, err := s.api.Do(ctx, http.MethodPost, "/"+pieces(p)+"/_count", nil, object{"query": object{"terms": object{vectors.FieldDoc: docs}}}, &out)
	if err == nil {
		err = out.Shards.whole()
	}
	return out.Count, err
}

// Empty makes the indexes anew, which also removes their files.
func (s *store) Empty(ctx context.Context, p *vectors.Place) error {
	names := []string{records(p)}
	if !p.RecordsOnly {
		names = []string{pieces(p), records(p)}
	}
	for _, n := range names {
		if err := s.admin(ctx, http.MethodDelete, "/"+n, nil, nil, nil); err != nil && vectors.Status(err) != http.StatusNotFound {
			return err
		}
	}
	return s.Create(ctx, p)
}

// Purge asks OpenSearch to write its files again without deleted documents, and looks for a
// minute whether that is done. It may keep them longer, up to 12 hours for a copy that is away.
func (s *store) Purge(ctx context.Context, p *vectors.Place) error {
	names := []string{records(p)}
	if !p.RecordsOnly {
		names = append(names, pieces(p))
	}
	work, ctx := errgroup.WithContext(ctx) // the server needs about half a minute, for all of them at once
	for _, n := range names {
		work.Go(func() error { return s.expunge(ctx, n) })
	}
	return work.Wait()
}

// expunge has the files of an index written again without deleted documents. The server keeps
// those until its copies have confirmed the deletion, so it is asked several times.
func (s *store) expunge(ctx context.Context, n string) error {
	left := int64(1)
	for try := 0; try < 7 && left > 0; try++ {
		if try > 0 {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(10 * time.Second):
			}
		}
		if _, err := s.api.Do(ctx, http.MethodPost, "/"+n+"/_flush", nil, nil, nil); err != nil {
			return err
		}
		if _, err := s.api.Do(ctx, http.MethodPost, "/"+n+"/_forcemerge", url.Values{"only_expunge_deletes": {"true"}, "wait_for_completion": {"false"}}, nil, nil); err != nil {
			return err
		}
		var out struct {
			All struct {
				Total struct {
					Docs struct {
						Deleted int64 `json:"deleted"`
					} `json:"docs"`
				} `json:"total"`
			} `json:"_all"`
		}
		if _, err := s.api.Do(ctx, http.MethodGet, "/"+n+"/_stats/docs", nil, nil, &out); err != nil {
			return err
		}
		left = out.All.Total.Docs.Deleted
	}
	if left > 0 {
		slog.Warn("deleted documents are still in the files of the store; it removes them later", "store", s.kind.Title, "index", n, "count", left)
	}
	return nil
}
