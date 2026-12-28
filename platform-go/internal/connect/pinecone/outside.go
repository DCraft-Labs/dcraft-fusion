package pinecone

import (
	"context"
	"net/http"

	"dcraft/platform/internal/connect"
	"dcraft/platform/internal/connect/vectors"
)

func init() {
	vectors.RegisterSampler("pinecone", func(ctx context.Context, login connect.Settings, o vectors.Outside, most int) (*vectors.Sample, error) {
		opened, err := openStore(ctx, login, vectors.Config{Reading: true})
		if err != nil {
			return nil, err
		}
		defer opened.Close()
		return opened.(*store).sample(ctx, o, most)
	})
}

// sample takes the first entries: Pinecone cannot pick by chance.
func (s *store) sample(ctx context.Context, o vectors.Outside, most int) (*vectors.Sample, error) {
	if err := s.Ready(ctx); err != nil {
		return nil, err
	}
	var stats struct {
		Namespaces map[string]struct {
			Count int64 `json:"vectorCount"`
		} `json:"namespaces"`
	}
	if _, err := s.data.Do(ctx, http.MethodPost, "/describe_index_stats", nil, object{}, &stats); err != nil {
		return nil, vectors.Explain(err)
	}
	out := &vectors.Sample{Total: stats.Namespaces[o.Collection].Count}
	for from := ""; len(out.Entries) < most; {
		ids, next, err := s.ids(ctx, o.Collection, from)
		if err != nil || len(ids) == 0 {
			return out, err
		}
		list, err := s.fetch(ctx, o.Collection, ids[:min(len(ids), most-len(out.Entries))])
		if err != nil {
			return nil, err
		}
		for id, v := range list {
			out.Entries = append(out.Entries, vectors.Entry{ID: id, Fields: v.Metadata})
		}
		if from = next; from == "" {
			break
		}
	}
	return out, nil
}
