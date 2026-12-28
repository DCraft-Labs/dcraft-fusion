package qdrant

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"strings"

	"dcraft/platform/internal/connect"
	"dcraft/platform/internal/connect/vectors"
)

func init() { vectors.RegisterSampler("qdrant", sample) }

func sample(ctx context.Context, login connect.Settings, o vectors.Outside, most int) (*vectors.Sample, error) {
	api, err := Connect(login)
	if err != nil {
		return nil, err
	}
	defer api.Close()
	at := "/collections/" + url.PathEscape(o.Collection)
	var count struct {
		Result struct {
			Count int64 `json:"count"`
		} `json:"result"`
	}
	if _, err := api.Do(ctx, http.MethodPost, at+"/points/count", nil, object{"exact": false}, &count); err != nil {
		return nil, vectors.Explain(err)
	}
	out := &vectors.Sample{Total: count.Result.Count, Random: true}
	have := map[string]bool{}
	for len(out.Entries) < most { // Qdrant draws again for every request
		var page struct {
			Result struct {
				Points []struct {
					ID      json.RawMessage `json:"id"` // a number or a UUID
					Payload object          `json:"payload"`
				} `json:"points"`
			} `json:"result"`
		}
		in := object{"query": object{"sample": "random"}, "limit": min(500, most), "with_payload": true}
		if _, err := api.Do(ctx, http.MethodPost, at+"/points/query", nil, in, &page); err != nil {
			return nil, vectors.Explain(err)
		}
		before := len(out.Entries)
		for _, p := range page.Result.Points {
			if id := strings.Trim(string(p.ID), `"`); !have[id] && len(out.Entries) < most {
				have[id] = true
				out.Entries = append(out.Entries, vectors.Entry{ID: id, Fields: p.Payload})
			}
		}
		if len(out.Entries) == before {
			break
		}
	}
	return out, nil
}
