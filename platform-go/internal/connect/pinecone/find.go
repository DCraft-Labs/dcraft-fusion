package pinecone

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"dcraft/platform/internal/connect"
	"dcraft/platform/internal/connect/vectors"
)

// Ready finds the address of the index. It does not make one.
func (s *store) Ready(ctx context.Context) error {
	if s.data != nil {
		return nil
	}
	d, found, err := s.describe(ctx)
	if err != nil {
		return err
	}
	if !found || d.Host == "" {
		return fmt.Errorf("the index %s is not there", s.index)
	}
	address := d.Host
	if !strings.Contains(address, "://") {
		address = "https://" + address
	}
	s.data, err = s.open("Pinecone", address)
	return err
}

// words tells whether pieces are kept with their words. Pinecone allows that beside an embedding
// only when the distance is the dot product. It is switched on with the word forms.
func (s *store) words() bool { return len(s.cfg.Forms) > 0 && s.cfg.Metric == "dot" }

func (s *store) Words(context.Context, *vectors.Place) (bool, error) { return s.words(), nil }

// aside is how much the embedding counts in a search for words. Pinecone wants one in every
// question to an index like ours, and adds up both products.
const aside = 1e-4

func (s *store) Remove(ctx context.Context, p *vectors.Place) error { return s.Empty(ctx, p) }

func field(c connect.Column) string { return c.Name }

func (s *store) Find(ctx context.Context, p *vectors.Place, q vectors.Query) ([]vectors.Hit, error) {
	must := []any{}
	for _, w := range q.Who {
		for f, list := range map[string][]string{vectors.FieldReaders: w.Readers, vectors.FieldLimited: w.Limited} {
			// An empty list is stored as this word, so a caller with that name must not match it.
			list = slices.DeleteFunc(slices.Clone(list), func(n string) bool { return n == nobody })
			if len(list) == 0 {
				return nil, nil
			}
			must = append(must, object{f: object{"$in": list}})
		}
	}
	for _, e := range q.Where {
		must = append(must, object{e.Column.Name: object{"$eq": e.Value}})
	}
	in := object{"namespace": pieces(p), "vector": q.Vector, "topK": q.Limit, "includeMetadata": true, "filter": object{"$and": must}}
	var asked map[uint32]bool
	if q.Words != "" {
		w := vectors.Asks(q.Words, s.cfg.Forms)
		if len(w.Indices) == 0 {
			return nil, nil
		}
		if asked = map[uint32]bool{}; len(w.Indices) > mostWords {
			w.Indices, w.Values = w.Indices[:mostWords], w.Values[:mostWords]
		}
		for _, n := range w.Indices {
			asked[n] = true
		}
		quiet := make([]float32, len(q.Vector))
		for i, v := range q.Vector {
			quiet[i] = v * aside
		}
		in["vector"], in["sparseVector"] = quiet, w
	}
	var out struct {
		Matches []struct {
			Score    float64 `json:"score"`
			Metadata object  `json:"metadata"`
		} `json:"matches"`
	}
	_, err := s.data.Do(ctx, http.MethodPost, "/query", nil, in, &out)
	if vectors.Status(err) == http.StatusNotFound { // no such namespace
		return nil, nil
	}
	if err != nil {
		return nil, err // not explained: the service could quote the question
	}
	hits := make([]vectors.Hit, 0, len(out.Matches))
	for _, m := range out.Matches {
		h := vectors.FromFields(m.Metadata, field, p, m.Score)
		// The nearest are filled up with pieces that have none of the words.
		if asked != nil && !slices.ContainsFunc(vectors.Weigh(h.Text, s.cfg.Forms, 0).Indices, func(n uint32) bool { return asked[n] }) {
			continue
		}
		hits = append(hits, h)
	}
	return hits, nil
}

func (s *store) Column(ctx context.Context, p *vectors.Place, c connect.Column, each func(any) error) error {
	ns := pieces(p)
	if err := s.settle(ctx, ns); err != nil {
		return err
	}
	for from := ""; ; {
		ids, next, err := s.ids(ctx, ns, from)
		if err != nil {
			return err
		}
		ids = slices.DeleteFunc(ids, func(id string) bool { return !strings.HasSuffix(id, "#0") })
		if len(ids) > 0 {
			list, err := s.fetch(ctx, ns, ids)
			if err != nil {
				return err
			}
			for _, v := range list {
				if x := v.Metadata[c.Name]; x != nil {
					if err := each(x); err != nil {
						return err
					}
				}
			}
		}
		if from = next; from == "" {
			return nil
		}
	}
}
