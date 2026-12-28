package cp

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"dcraft/platform/internal/contract"
)

// A handler that fails returns a typed nil. Sent as "result": null the control plane refuses it, and the failure is lost.
func TestAFailedJobIsReportedWithoutAResult(t *testing.T) {
	var sent []string
	s := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		sent = append(sent, string(body))
	}))
	defer s.Close()
	c, job := New(s.URL, "t"), &contract.Job{ID: "j", Attempt: 1}
	var none *struct{ Rows int }
	if err := c.Finish(context.Background(), "w", job, none, errors.New("no"), false); err != nil {
		t.Fatal(err)
	}
	if err := c.Finish(context.Background(), "w", job, &struct{ Rows int }{2}, nil, false); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(sent[0], "result") || !strings.Contains(sent[1], `"result":{"Rows":2}`) {
		t.Fatalf("%v", sent)
	}
}
