package opensearch

import (
	"context"
	"errors"
	"net/http"

	"dcraft/platform/internal/connect"
	"dcraft/platform/internal/connect/vectors"
)

func (s *store) Ready(ctx context.Context) error { return s.Check(ctx) }

// Words is always possible: OpenSearch has a word index for every text field.
func (s *store) Words(context.Context, *vectors.Place) (bool, error) { return true, nil }

func (s *store) Remove(ctx context.Context, p *vectors.Place) error {
	names := []string{records(p)}
	if !p.RecordsOnly {
		names = append(names, pieces(p))
	}
	for _, n := range names {
		if err := s.admin(ctx, http.MethodDelete, "/"+n, nil, nil, nil); err != nil && vectors.Status(err) != http.StatusNotFound {
			return err
		}
	}
	return nil
}

func fieldOf(c connect.Column) string { return fieldName(c.Name) }

func (s *store) Find(ctx context.Context, p *vectors.Place, q vectors.Query) ([]vectors.Hit, error) {
	must := []any{}
	for _, w := range q.Who {
		must = append(must, object{"terms": object{vectors.FieldReaders: w.Readers}}, object{"terms": object{vectors.FieldLimited: w.Limited}})
	}
	for _, e := range q.Where {
		must = append(must, object{"term": object{fieldName(e.Column.Name): object{"value": e.Value}}})
	}
	filter := object{"bool": object{"filter": must}}
	ask := s.kind.Near(q, filter)
	if q.Words != "" {
		match := object{"match": object{vectors.FieldText: object{"query": q.Words}}}
		if len(s.cfg.Forms) > 0 { // the word as it is written counts more than another form of it
			fields := []string{vectors.FieldText}
			for _, l := range s.cfg.Forms {
				fields = append(fields, vectors.FieldText+"."+l)
			}
			match = object{"multi_match": object{"query": q.Words, "type": "most_fields", "fields": fields}}
		}
		ask = object{"bool": object{"must": []any{match}, "filter": must}}
	}
	in := object{"size": q.Limit, "query": ask, "_source": object{"excludes": []string{vectors.FieldVector}}}
	var out struct {
		TimedOut bool   `json:"timed_out"`
		Shards   shards `json:"_shards"`
		Hits     struct {
			Hits []struct {
				Score  float64 `json:"_score"`
				Source object  `json:"_source"`
			} `json:"hits"`
		} `json:"hits"`
	}
	if _, err := s.api.Do(ctx, http.MethodPost, "/"+pieces(p)+"/_search", nil, in, &out); err != nil {
		return nil, err // not explained: the server could quote the question
	}
	if err := out.Shards.whole(); err != nil {
		return nil, err
	}
	if out.TimedOut {
		return nil, errTimedOut
	}
	hits := make([]vectors.Hit, len(out.Hits.Hits))
	for i, x := range out.Hits.Hits {
		hits[i] = vectors.FromFields(x.Source, fieldOf, p, x.Score)
	}
	return hits, nil
}

func (s *store) Column(ctx context.Context, p *vectors.Place, c connect.Column, each func(any) error) error {
	if err := s.refresh(ctx, pieces(p)); err != nil {
		return err
	}
	in := object{"size": page, "sort": []any{object{vectors.FieldDoc: "asc"}}, "_source": []string{vectors.FieldDoc, fieldName(c.Name)},
		"query": object{"term": object{vectors.FieldNo: object{"value": 0}}}}
	for {
		var out struct {
			TimedOut bool   `json:"timed_out"`
			Shards   shards `json:"_shards"`
			Hits     struct {
				Hits []struct {
					Source object `json:"_source"`
				} `json:"hits"`
			} `json:"hits"`
		}
		if _, err := s.api.Do(ctx, http.MethodPost, "/"+pieces(p)+"/_search", nil, in, &out); err != nil {
			return err
		}
		if err := out.Shards.whole(); err != nil {
			return err
		}
		if out.TimedOut {
			return errTimedOut
		}
		for _, h := range out.Hits.Hits {
			in["search_after"] = []any{h.Source[vectors.FieldDoc]}
			if v := h.Source[fieldName(c.Name)]; v != nil {
				if err := each(v); err != nil {
					return err
				}
			}
		}
		if len(out.Hits.Hits) < page {
			return nil
		}
	}
}

var errTimedOut = errors.New("the store stopped the search before it was finished")
