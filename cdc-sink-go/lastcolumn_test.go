package main

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
)

type sentTo func(*http.Request)

func (f sentTo) RoundTrip(r *http.Request) (*http.Response, error) {
	f(r)
	return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody}, nil
}

// Nessie answers "400 Bad Request" to a new schema without this number.
func TestACommitWithANewSchemaNamesTheLastColumn(t *testing.T) {
	const nested = `{"type":"struct","schema-id":1,"fields":[{"id":1,"name":"a","type":"long"},{"id":2,"name":"l","type":{"type":"list","element-id":7,"element":{"type":"struct","fields":[{"id":9,"name":"x","type":"string"}]}}}]}`
	commit := func(last string) string {
		return `{"requirements":[{"type":"assert-table-uuid","uuid":"u"},{"type":"assert-last-assigned-field-id","last-assigned-field-id":` + last + `}],"updates":[{"action":"add-schema","schema":` + nested + `},{"action":"set-current-schema","schema-id":-1}]}`
	}
	send := func(path, body, sign string) string {
		var got string
		r, _ := http.NewRequest(http.MethodPost, "http://catalog"+path, strings.NewReader(body))
		r.Header.Set("Authorization", sign)
		_, err := lastColumn{sentTo(func(r *http.Request) {
			b, _ := io.ReadAll(r.Body)
			if got = string(b); r.ContentLength != int64(len(b)) {
				t.Errorf("the length says %d, sent were %d", r.ContentLength, len(b))
			}
		})}.RoundTrip(r)
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	for last, want := range map[string]string{"3": "9", "12": "12"} { // 12: the highest one was dropped
		var got struct {
			Requirements []json.RawMessage
			Updates      []map[string]json.RawMessage
		}
		if err := json.Unmarshal([]byte(send("/v1/main/namespaces/dw/tables/t", commit(last), "")), &got); err != nil {
			t.Fatal(err)
		}
		if string(got.Updates[0]["last-column-id"]) != want || string(got.Updates[0]["schema"]) != nested || got.Updates[1]["last-column-id"] != nil || len(got.Requirements) != 2 {
			t.Errorf("after column %s: %s", last, got)
		}
	}
	for _, same := range [][3]string{{"/v1/tables/t", `{"updates":[{"action":"add-snapshot"}]}`, ""}, {"/v1/tables/t", commit("3"), "AWS4-HMAC-SHA256 x"}, {"/v1/oauth/tokens", commit("3"), ""}, {"/v1/tables/t", `"add-schema"`, ""}} {
		if got := send(same[0], same[1], same[2]); got != same[1] {
			t.Errorf("%s was changed to %s", same[1], got)
		}
	}
}
