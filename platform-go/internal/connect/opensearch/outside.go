package opensearch

import (
	"context"
	"net/http"
	"net/url"

	"dcraft/platform/internal/connect"
	"dcraft/platform/internal/connect/vectors"
)

func (k *Kind) sample(ctx context.Context, login connect.Settings, o vectors.Outside, most int) (*vectors.Sample, error) {
	api, err := k.connect(login)
	if err != nil {
		return nil, err
	}
	defer api.Close()
	in := object{"size": min(most, 10_000), "track_total_hits": true, "_source": object{"includes": o.Names()},
		"query": object{"function_score": object{"query": object{"match_all": object{}}, "random_score": object{}}}}
	var found struct {
		TimedOut bool   `json:"timed_out"`
		Shards   shards `json:"_shards"`
		Hits     struct {
			Total struct {
				Value int64 `json:"value"`
			} `json:"total"`
			Hits []struct {
				ID     string `json:"_id"`
				Source object `json:"_source"`
			} `json:"hits"`
		} `json:"hits"`
	}
	if _, err := api.Do(ctx, http.MethodPost, "/"+url.PathEscape(o.Collection)+"/_search", nil, in, &found); err != nil {
		return nil, vectors.Explain(err)
	}
	if err := found.Shards.whole(); err != nil {
		return nil, err
	}
	if found.TimedOut {
		return nil, errTimedOut
	}
	out := &vectors.Sample{Total: found.Hits.Total.Value, Random: true}
	for _, h := range found.Hits.Hits {
		out.Entries = append(out.Entries, vectors.Entry{ID: h.ID, Fields: h.Source})
	}
	return out, nil
}
