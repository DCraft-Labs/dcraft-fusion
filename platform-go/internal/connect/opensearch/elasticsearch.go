package opensearch

import (
	"errors"

	"dcraft/platform/internal/connect/vectors"
)

func init() { elasticsearch.Register("elasticsearch") }

// similarity is how Elasticsearch calls a distance. Its "dot_product" is only for vectors of
// length 1, and refuses all others.
var similarity = map[string]string{"cosine": "cosine", "dot": "max_inner_product", "l2": "l2_norm"}

const mostCandidates = 10_000 // a limit of Elasticsearch

var elasticsearch = &Kind{Title: "Elasticsearch", Dims: 4096, Metric: similarity,
	Version: func(a About, major, minor int) error {
		if a.Version.Distribution != "" || a.Tagline != "You Know, for Search" {
			return errors.New("this server does not say that it is Elasticsearch. For OpenSearch there is a destination of its own")
		}
		if a.Version.Flavor == "serverless" {
			return errors.New("Elasticsearch Serverless is not supported: it does not offer what is needed to take erased people out of its files")
		}
		if major < 8 || major == 8 && minor < 12 {
			return errors.New("this Elasticsearch is too old; version 8.12 or newer is needed")
		}
		return nil
	},
	Settings: func(int, int) map[string]any { return object{} },
	Vector: func(p *vectors.Place) map[string]any {
		// Named, because the usual kind depends on the version and the licence.
		return object{"type": "dense_vector", "dims": p.Dims, "index": true, "similarity": similarity[p.Metric], "index_options": object{"type": "int8_hnsw"}}
	},
	Holds: func(f Field) (int, string, bool) { return f.Dims, f.Similarity, f.Type == "dense_vector" },
	// The filter inside "knn" decides what counts as one of the nearest. Outside it would only
	// thin out the nearest of all documents.
	Near: func(q vectors.Query, filter any) map[string]any {
		return object{"knn": object{"field": vectors.FieldVector, "query_vector": q.Vector, "k": min(q.Limit, mostCandidates),
			"num_candidates": min(max(5*q.Limit, 100), mostCandidates), "filter": filter}}
	},
}
