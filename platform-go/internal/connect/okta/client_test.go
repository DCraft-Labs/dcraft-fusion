package okta

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"dcraft/platform/internal/connect/appkit/apptest"
)

// https://developer.okta.com/docs/reference/rl-best-practices/
func TestRateLimit(t *testing.T) {
	apptest.Local(t)
	now := time.Now().Truncate(time.Second)
	const limit = 10
	left, reset, refused, others := limit, now.Add(time.Minute), 0, 0
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !now.Before(reset) {
			left, reset = limit-others, now.Add(time.Minute)
		}
		w.Header()["Date"] = nil // our clock is the only one here
		if left == 0 {
			refused++
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		left--
		w.Header().Set("X-Rate-Limit-Limit", fmt.Sprint(limit))
		w.Header().Set("X-Rate-Limit-Remaining", fmt.Sprint(left))
		w.Header().Set("X-Rate-Limit-Reset", fmt.Sprint(reset.Unix()))
		apptest.JSON(w, []M{})
	}))
	defer s.Close()
	a := newAPI(s.URL)
	a.c.Now = func() time.Time { return now }
	slept := time.Duration(0)
	a.sleep = func(_ context.Context, d time.Duration) error { now, slept = now.Add(d), slept+d; return nil }
	ask := func(n int, sh share) {
		t.Helper()
		for range n {
			if _, err := a.get(context.Background(), "/api/v1/users/u/groups", sh, new([]M)); err != nil {
				t.Fatal(err)
			}
		}
	}
	ask(4, urgent)
	if slept != 0 || left != 6 {
		t.Errorf("waited %v, left %d", slept, left)
	}
	ask(1, urgent) // more than our share: wait for the next minute
	if slept < 59*time.Second || slept > 63*time.Second || left != 9 {
		t.Errorf("waited %v, left %d", slept, left)
	}
	slept = 0
	ask(1, patient)
	ask(1, patient) // it leaves the rest of our share to the changes
	if slept < 55*time.Second {
		t.Errorf("the complete reading waited only %v", slept)
	}
	// Others use it up: after a refusal nothing is asked before the limit starts anew.
	left, slept, a.windows = 0, 0, map[string]*window{}
	ask(1, urgent)
	if refused != 1 || slept < time.Minute {
		t.Errorf("%d refusals, waited %v", refused, slept)
	}
}
