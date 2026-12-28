package main

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"strings"
)

// lastColumn adds "last-column-id" to a commit that adds a schema. The standard has dropped this field and
// iceberg-go leaves it out, but Nessie refuses the commit without it: no new column would ever arrive.
type lastColumn struct{ http.RoundTripper }

func (l lastColumn) RoundTrip(r *http.Request) (*http.Response, error) {
	// A signed request must arrive as it is.
	if r.Method != http.MethodPost || r.Body == nil || !strings.Contains(r.URL.Path, "/tables/") || strings.HasPrefix(r.Header.Get("Authorization"), "AWS4") {
		return l.RoundTripper.RoundTrip(r)
	}
	body, err := io.ReadAll(r.Body)
	_ = r.Body.Close()
	if err != nil {
		return nil, err
	}
	body = withLastColumn(body)
	r = r.Clone(r.Context())
	r.ContentLength = int64(len(body))
	r.GetBody = func() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(body)), nil }
	r.Body, _ = r.GetBody()
	return l.RoundTripper.RoundTrip(r)
}

// withLastColumn returns the commit unchanged when there is nothing to add.
func withLastColumn(body []byte) []byte {
	if !bytes.Contains(body, []byte(`"add-schema"`)) {
		return body
	}
	var commit map[string]json.RawMessage
	var updates []map[string]json.RawMessage
	var requirements []struct {
		Last int `json:"last-assigned-field-id"`
	}
	if json.Unmarshal(body, &commit) != nil || json.Unmarshal(commit["updates"], &updates) != nil {
		return body
	}
	_ = json.Unmarshal(commit["requirements"], &requirements)
	last := 0
	for _, r := range requirements {
		last = max(last, r.Last)
	}
	for _, u := range updates {
		if string(u["action"]) != `"add-schema"` || u["last-column-id"] != nil {
			continue
		}
		var schema any
		if json.Unmarshal(u["schema"], &schema) != nil {
			return body
		}
		u["last-column-id"], _ = json.Marshal(max(last, highestID(schema)))
	}
	var err error
	if commit["updates"], err = json.Marshal(updates); err != nil {
		return body
	}
	changed, err := json.Marshal(commit)
	if err != nil {
		return body
	}
	return changed
}

// highestID finds the highest column id in a schema, with those inside structs, lists and maps.
func highestID(node any) int {
	highest := 0
	switch n := node.(type) {
	case []any:
		for _, v := range n {
			highest = max(highest, highestID(v))
		}
	case map[string]any:
		for k, v := range n {
			switch id, isNumber := v.(float64); {
			case isNumber && (k == "id" || k == "element-id" || k == "key-id" || k == "value-id"):
				highest = max(highest, int(id))
			case k == "fields" || k == "type" || k == "element" || k == "key" || k == "value":
				highest = max(highest, highestID(v))
			}
		}
	}
	return highest
}
