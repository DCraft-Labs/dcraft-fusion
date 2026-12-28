package okta

import (
	"context"
	"errors"
	"math/rand/v2"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"dcraft/platform/internal/connect"
	"dcraft/platform/internal/connect/appkit"
)

// share is the part of a rate limit that a kind of work may use. Other apps of the customer
// need the limits too, and without a setting Okta gives one app at most half of each:
// https://developer.okta.com/docs/reference/rl2-token-oauth/
type share struct {
	own   float64 // of the limit, by us
	spare float64 // of the limit, that must be left over whoever used it
}

var (
	urgent  = share{own: 0.4, spare: 0.1}  // changes, and the first reading
	patient = share{own: 0.2, spare: 0.55} // the complete reading beside the changes
)

// window is one rate limit as the last answer told it.
// https://developer.okta.com/docs/reference/rl-best-practices/
type window struct {
	limit, left, used int
	reset             time.Time // Okta's time
}

type api struct {
	base  string
	c     *appkit.Client
	sleep func(context.Context, time.Duration) error

	mu      sync.Mutex
	windows map[string]*window
}

func newAPI(base string) *api {
	return &api{base: base, c: appkit.NewClient("Okta", 10), sleep: appkit.Sleep, windows: map[string]*window{}}
}

const attempts = 6

// get reads one path below the organisation and returns the path of the next page, or "".
func (a *api) get(ctx context.Context, path string, sh share, out any) (next string, err error) {
	if !strings.HasPrefix(path, "/api/v1/") {
		return "", errors.New("Okta gave a link that leads somewhere else")
	}
	bucket := bucketOf(path)
	h := http.Header{"Accept": {"application/json"}}
	if strings.HasPrefix(path, "/api/v1/users") {
		// Password and recovery details are not needed, so they are not asked for.
		// https://developer.okta.com/docs/api/openapi/okta-management/management/user/listusers
		h.Set("Content-Type", "application/json; okta-response=omitCredentials,omitCredentialsLinks")
	}
	for n := 1; ; n++ {
		if err := a.wait(ctx, bucket, sh); err != nil {
			return "", err
		}
		// One attempt each: appkit does not know Okta's headers and would come back too early.
		res, body, err := a.c.Do(ctx, appkit.Req{Method: http.MethodGet, URL: a.base + path, Header: h, Tries: 1})
		if err == nil {
			a.note(bucket, res.Header)
			if err := a.c.Decode(body, out); err != nil {
				return "", err
			}
			return follow(res.Header, path)
		}
		if ctx.Err() != nil || n >= attempts || appkit.Lasting(err) || connect.IsFatal(err) {
			return "", err
		}
		if appkit.Status(err) == http.StatusTooManyRequests {
			a.full(bucket) // the next wait lasts until the limit starts anew
			continue
		}
		if err := a.sleep(ctx, time.Second<<(n-1)+rand.N(time.Second)); err != nil {
			return "", err
		}
	}
}

// bucketOf puts all paths together that share a limit. Okta may count some of them together,
// but its headers then say the same for each.
func bucketOf(path string) string {
	path, _, _ = strings.Cut(path, "?")
	parts := strings.Split(path, "/") // "", "api", "v1", "groups", id, "users"
	if len(parts) > 4 {
		parts[4] = "*"
	}
	return strings.Join(parts, "/")
}

func (a *api) wait(ctx context.Context, bucket string, sh share) error {
	for {
		a.mu.Lock()
		w := a.windows[bucket]
		now := a.c.Time()
		if w != nil && !now.Before(w.reset) {
			delete(a.windows, bucket)
			w = nil
		}
		if w == nil || float64(w.used) < max(1, sh.own*float64(w.limit)) && float64(w.left) > sh.spare*float64(w.limit) {
			if w != nil {
				w.used++
			}
			a.mu.Unlock()
			return nil
		}
		// Never longer than two minutes, whatever a header says: windows last one minute.
		pause := min(w.reset.Sub(now), 2*time.Minute) + 500*time.Millisecond + rand.N(time.Second)
		a.mu.Unlock()
		if err := a.sleep(ctx, pause); err != nil {
			return err
		}
	}
}

func (a *api) note(bucket string, h http.Header) {
	limit, err1 := strconv.Atoi(h.Get("X-Rate-Limit-Limit"))
	left, err2 := strconv.Atoi(h.Get("X-Rate-Limit-Remaining"))
	reset, err3 := strconv.ParseInt(h.Get("X-Rate-Limit-Reset"), 10, 64)
	if err1 != nil || err2 != nil || err3 != nil || limit <= 0 {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	w, at := a.windows[bucket], time.Unix(reset, 0)
	if w == nil || at.Sub(w.reset).Abs() > 2*time.Second {
		w = &window{used: 1}
		a.windows[bucket] = w
	}
	w.limit, w.left, w.reset = limit, left, at
}

// full is called after a refusal. If it is not known when the limit starts anew, it is a minute:
// https://developer.okta.com/docs/reference/rate-limits/
func (a *api) full(bucket string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if w := a.windows[bucket]; w != nil && a.c.Time().Before(w.reset) && w.left > 0 {
		w.left = 0
		return
	}
	a.windows[bucket] = &window{limit: 1, reset: a.c.Time().Add(time.Minute)}
}

var nextLink = regexp.MustCompile(`<([^<>]*)>\s*;\s*rel="?next"?`)

// follow finds the link to the next page. Only its path is used, so that the login is never
// sent to another host. https://developer.okta.com/docs/api/#link-header
func follow(h http.Header, path string) (string, error) {
	for _, line := range h.Values("Link") {
		if m := nextLink.FindStringSubmatch(line); m != nil {
			u, err := url.Parse(m[1])
			if before, _, _ := strings.Cut(path, "?"); err != nil || u.EscapedPath() != before {
				return "", errors.New("Okta gave a link that leads somewhere else")
			}
			return u.RequestURI(), nil
		}
	}
	return "", nil
}

// each reads all pages of a list. An answer without a list is an error, never "no more".
func each[T any](ctx context.Context, a *api, path string, sh share, take func(T) error) error {
	for path != "" {
		var list []T
		next, err := a.get(ctx, path, sh, &list)
		if err != nil {
			return err
		}
		if list == nil {
			return errors.New("an answer of Okta holds no list")
		}
		for _, one := range list {
			if err := take(one); err != nil {
				return err
			}
		}
		if next == path {
			return errors.New("the list of Okta does not go on")
		}
		path = next
	}
	return nil
}
