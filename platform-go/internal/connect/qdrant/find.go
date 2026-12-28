package qdrant

import (
	"context"
	"net/http"

	"dcraft/platform/internal/connect"
	"dcraft/platform/internal/connect/vectors"
)

// wordVector is a second, sparse vector for each piece: one number per word. A collection gets it
// when it is made, so collections of an older version find by meaning only.
const wordVector = "words"

type shape struct {
	Vectors struct {
		Size     int    `json:"size"`
		Distance string `json:"distance"`
	} `json:"vectors"`
	Sparse map[string]any `json:"sparse_vectors"`
}

// look reads how the collection was made.
func (s *store) look(ctx context.Context, p *vectors.Place) (shape, error) {
	var info struct {
		Result struct {
			Config struct {
				Params shape `json:"params"`
			} `json:"config"`
		} `json:"result"`
	}
	err := s.admin(ctx, http.MethodGet, path(pieces(p), ""), nil, &info)
	return info.Result.Config.Params, err
}

func (s *store) Ready(ctx context.Context) error { return s.Check(ctx) }

func (s *store) Words(ctx context.Context, p *vectors.Place) (bool, error) {
	s.mu.Lock()
	there, known := s.words[p.Name()]
	s.mu.Unlock()
	if known {
		return there, nil
	}
	info, err := s.look(ctx, p)
	if err != nil {
		return false, err
	}
	_, there = info.Sparse[wordVector]
	s.mu.Lock()
	s.words[p.Name()] = there
	s.mu.Unlock()
	return there, nil
}

func (s *store) Remove(ctx context.Context, p *vectors.Place) error {
	names := []string{records(p)}
	if !p.RecordsOnly {
		names = append(names, pieces(p))
	}
	for _, n := range names {
		if err := s.admin(ctx, http.MethodDelete, path(n, ""), nil, nil); err != nil && vectors.Status(err) != http.StatusNotFound {
			return err
		}
	}
	return nil
}

func field(c connect.Column) string { return c.Name }

func (s *store) Find(ctx context.Context, p *vectors.Place, q vectors.Query) ([]vectors.Hit, error) {
	must := []any{}
	for _, w := range q.Who {
		must = append(must, object{"key": vectors.FieldReaders, "match": object{"any": w.Readers}},
			object{"key": vectors.FieldLimited, "match": object{"any": w.Limited}})
	}
	for _, e := range q.Where {
		if n, ok := e.Value.(float64); ok && indexKind(e.Column.Type) == "float" { // Qdrant matches only whole numbers
			must = append(must, object{"key": key(e.Column.Name), "range": object{"gte": n, "lte": n}})
			continue
		}
		must = append(must, object{"key": key(e.Column.Name), "match": object{"value": e.Value}})
	}
	in := object{"limit": q.Limit, "with_payload": true, "filter": object{"must": must}, "query": q.Vector}
	if q.Words != "" {
		v := vectors.Asks(q.Words, s.cfg.Forms)
		if len(v.Indices) == 0 {
			return nil, nil
		}
		in["query"], in["using"] = v, wordVector
	}
	var out struct {
		Result struct {
			Points []struct {
				Score   float64 `json:"score"`
				Payload object  `json:"payload"`
			} `json:"points"`
		} `json:"result"`
	}
	if _, err := s.api.Do(ctx, http.MethodPost, path(pieces(p), "/points/query"), newest, in, &out); err != nil {
		return nil, err // not explained: the service could quote the question
	}
	hits := make([]vectors.Hit, len(out.Result.Points))
	for i, x := range out.Result.Points {
		hits[i] = vectors.FromFields(x.Payload, field, p, x.Score)
	}
	return hits, nil
}

func (s *store) Column(ctx context.Context, p *vectors.Place, c connect.Column, each func(any) error) error {
	in := object{"limit": page, "with_payload": object{"include": []string{key(c.Name)}},
		"filter": object{"must": []any{object{"key": vectors.FieldNo, "match": object{"value": 0}}}}}
	for {
		var out struct {
			Result struct {
				Points []point `json:"points"`
				Next   *string `json:"next_page_offset"`
			} `json:"result"`
		}
		if _, err := s.api.Do(ctx, http.MethodPost, path(pieces(p), "/points/scroll"), newest, in, &out); err != nil {
			return err
		}
		for _, x := range out.Result.Points {
			if v := x.Payload[c.Name]; v != nil {
				if err := each(v); err != nil {
					return err
				}
			}
		}
		if out.Result.Next == nil {
			return nil
		}
		in["offset"] = *out.Result.Next
	}
}
