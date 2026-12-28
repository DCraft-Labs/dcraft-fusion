package outside

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"dcraft/platform/internal/contract"
	"dcraft/platform/internal/cp"
	"dcraft/platform/internal/erase"
)

const testKey = "a key for tests that is long enough"

// somebody is a person as a job gets them.
func somebody(t *testing.T, value string) erase.Person {
	t.Helper()
	t.Setenv("PERSON_HASH_KEY", testKey)
	plane := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"people": []any{map[string]any{"erasure_request_id": "r", "person": value,
			"person_hash": erase.Hash([]byte(testKey), value)}}, "key_check": erase.Hash([]byte(testKey), "key check"), "person_key": "person"})
	}))
	defer plane.Close()
	who, err := erase.FetchPerson(context.Background(), cp.New(plane.URL, "x"), &contract.Job{ID: "j", Attempt: 1})
	if err != nil {
		t.Fatal(err)
	}
	return who
}

type nothing struct{}

func (nothing) Close() error { return nil }

var _ io.Closer = nothing{}

func rowsOf(r *report) map[string]int64 {
	out := map[string]int64{}
	for _, p := range r.Parts {
		out[p.id()] = p.Rows
	}
	return out
}

func find(r *report, name, how string) *part {
	for i := range r.Parts {
		if strings.EqualFold(r.Parts[i].Name[strings.LastIndex(r.Parts[i].Name, ".")+1:], name) && strings.Contains(strings.ToLower(r.Parts[i].How), how) {
			return &r.Parts[i]
		}
	}
	return &part{Rows: -1}
}
