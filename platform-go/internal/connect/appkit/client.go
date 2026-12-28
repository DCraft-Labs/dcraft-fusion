package appkit

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"sync"
	"time"

	"golang.org/x/time/rate"

	"dcraft/platform/internal/connect"
)

const (
	tries     = 6
	answerCap = 64 << 20 // of one JSON answer
	longest   = 2 * time.Hour
)

// Client calls one system. It waits when the system asks for it, tries again after passing
// faults, and never puts an answer, a query string or a token into an error.
type Client struct {
	System string // its name, for errors
	// Sign adds the login. Refused is called after a 401, so that the next Sign gets a new token.
	Sign    func(ctx context.Context, r *http.Request) error
	Refused func()
	// Busy recognises answers that mean "too fast" although their status does not say so.
	Busy func(status int, body []byte) bool

	http  *http.Client
	pace  *rate.Limiter
	mu    sync.Mutex
	until time.Time // no request before this
	Now   func() time.Time
	skew  time.Duration // the server's clock minus ours
}

// NewClient makes a client. perSecond is how many requests it may start each second.
func NewClient(system string, perSecond float64) *Client {
	return &Client{System: system, Now: time.Now, pace: rate.NewLimiter(rate.Limit(perSecond), max(1, int(perSecond))),
		http: &http.Client{Transport: transport(), CheckRedirect: func(next *http.Request, via []*http.Request) error {
			// Logins are sent in headers, so another host must never receive the same request.
			if len(via) >= 5 || next.URL.Host != via[0].URL.Host || next.URL.Scheme != via[0].URL.Scheme {
				return http.ErrUseLastResponse
			}
			return nil
		}}}
}

func (c *Client) Close() { c.http.CloseIdleConnections() }

// Req is one request. The answer is read up to Limit bytes; more is an error.
type Req struct {
	Method, URL string
	Header      http.Header
	Body        []byte
	Limit       int64
	Plain       bool // without the login, for addresses that carry their own
	Redirects   bool // hand a redirect to another host to the caller
	Tries       int
}

// StatusError is an answer that is not a success.
type StatusError struct {
	System, Method, Path, Code string
	Status                     int
	Limit                      bool // it was only too many requests
}

func (e *StatusError) Error() string {
	text := fmt.Sprintf("%s answered %d", e.System, e.Status)
	if e.Code != "" {
		text += " (" + e.Code + ")"
	}
	return text + " to " + e.Method + " " + e.Path
}

// ErrTooLarge means that an answer is larger than the limit.
var ErrTooLarge = errors.New("the answer is larger than allowed")

// Status returns the HTTP status of an error, or 0.
func Status(err error) int {
	var s *StatusError
	if errors.As(err, &s) {
		return s.Status
	}
	return 0
}

// Code returns the reason that the system gave, or "".
func Code(err error) string {
	var s *StatusError
	if errors.As(err, &s) {
		return s.Code
	}
	return ""
}

// Lasting says whether trying again later cannot help: the system understood and refused.
func Lasting(err error) bool {
	var e *StatusError
	if errors.As(err, &e) && e.Limit {
		return false
	}
	s := Status(err)
	return errors.Is(err, ErrInternal) || s >= 400 && s < 500 && s != http.StatusRequestTimeout && s != http.StatusTooManyRequests
}

// Reasons that concern the whole login, never a single item.
var setup = map[string]bool{"accessNotConfigured": true, "SERVICE_DISABLED": true, "insufficientPermissions": true, "authError": true,
	"ACCESS_TOKEN_SCOPE_INSUFFICIENT": true, "domainPolicy": true, "API_DISABLED_FOR_ORG": true, "invalid_scope": true}

// Setup says whether the whole login lacks something, so that no item can be read with it.
func Setup(err error) bool { return setup[Code(err)] }

// Explain marks refusals as needing a person.
func Explain(err error) error {
	if err != nil && Lasting(err) {
		return connect.Fatal(err)
	}
	return err
}

// Do returns the whole answer.
func (c *Client) Do(ctx context.Context, r Req) (*http.Response, []byte, error) {
	limit := r.Limit
	if limit == 0 {
		limit = answerCap
	}
	for n := 0; ; n++ {
		res, body, err := func() (*http.Response, []byte, error) {
			ctx, stop := context.WithCancel(ctx)
			defer stop()
			res, err := c.Open(ctx, r)
			if err != nil {
				return nil, nil, err
			}
			defer res.Body.Close()
			defer time.AfterFunc(10*time.Minute, stop).Stop() // a body that never ends
			body, err := io.ReadAll(io.LimitReader(res.Body, limit+1))
			if err != nil {
				return res, nil, fmt.Errorf("an answer of %s broke off", c.System)
			}
			if int64(len(body)) > limit {
				return res, nil, ErrTooLarge
			}
			return res, body, nil
		}()
		if err == nil || res == nil || errors.Is(err, ErrTooLarge) || n == 2 || ctx.Err() != nil {
			return res, body, err
		}
	}
}

// JSON sends in, if any, and decodes the answer into out, if any.
func (c *Client) JSON(ctx context.Context, method, address string, in, out any) (*http.Response, error) {
	r := Req{Method: method, URL: address, Header: http.Header{"Accept": {"application/json"}}}
	if in != nil {
		raw, err := json.Marshal(in)
		if err != nil {
			return nil, err
		}
		r.Body = raw
		r.Header.Set("Content-Type", "application/json")
	}
	res, body, err := c.Do(ctx, r)
	if err != nil {
		return res, err
	}
	if out == nil {
		return res, nil
	}
	return res, c.Decode(body, out)
}

// Get is JSON for a plain question.
func (c *Client) Get(ctx context.Context, address string, out any) error {
	_, err := c.JSON(ctx, http.MethodGet, address, nil, out)
	return err
}

// Decode reads JSON and keeps the digits of numbers. Its error does not repeat the content.
func (c *Client) Decode(body []byte, out any) error {
	d := json.NewDecoder(bytes.NewReader(body))
	d.UseNumber()
	if d.Decode(out) != nil {
		return fmt.Errorf("an answer of %s is not the JSON that was expected", c.System)
	}
	return nil
}

// Open returns a successful answer whose body the caller reads and closes.
func (c *Client) Open(ctx context.Context, r Req) (*http.Response, error) {
	most, renewed := r.Tries, false
	if most == 0 {
		most = tries
	}
	for n := 1; ; n++ {
		res, err := c.once(ctx, r)
		if err != nil {
			// Lasting: the sign-in was refused, which asking again does not change.
			if ctx.Err() != nil || Lasting(err) || n >= most {
				return nil, err
			}
			if err := sleep(ctx, backoff(n)); err != nil {
				return nil, err
			}
			continue
		}
		if res.StatusCode < 300 || r.Redirects && res.StatusCode < 400 {
			return res, nil
		}
		body, _ := io.ReadAll(io.LimitReader(res.Body, 64<<10))
		res.Body.Close()
		failed := &StatusError{System: c.System, Method: res.Request.Method, Path: res.Request.URL.Path, Status: res.StatusCode, Code: codeOf(body)}
		if res.StatusCode == http.StatusUnauthorized && c.Refused != nil && !r.Plain && !renewed {
			renewed = true
			c.Refused()
			continue
		}
		busy := res.StatusCode == http.StatusTooManyRequests || c.Busy != nil && c.Busy(res.StatusCode, body)
		failed.Limit = busy
		if !busy && res.StatusCode < 500 && res.StatusCode != http.StatusRequestTimeout || n >= most {
			return nil, failed
		}
		wait, told := retryAfter(res.Header, c.Now())
		if !told {
			wait = backoff(n)
		}
		if busy || told {
			c.hold(wait) // the limit is for the whole login, not for this request
		}
		if err := sleep(ctx, wait); err != nil {
			return nil, failed
		}
	}
}

func (c *Client) once(ctx context.Context, r Req) (*http.Response, error) {
	c.mu.Lock()
	wait := c.until.Sub(c.Now())
	c.mu.Unlock()
	if err := sleep(ctx, wait); err != nil {
		return nil, err
	}
	if err := c.pace.Wait(ctx); err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, r.Method, r.URL, bytes.NewReader(r.Body))
	if err != nil {
		return nil, fmt.Errorf("%s: this is not a valid address", c.System)
	}
	for k, v := range r.Header {
		req.Header[k] = v
	}
	req.Header.Set("User-Agent", "fusion-connect/1.0")
	if c.Sign != nil && !r.Plain {
		if err := c.Sign(ctx, req); err != nil {
			return nil, err
		}
	}
	res, err := c.http.Do(req)
	if err != nil {
		return nil, c.lost(err, req.URL)
	}
	if at, err := http.ParseTime(res.Header.Get("Date")); err == nil {
		c.mu.Lock()
		c.skew = at.Sub(c.Now())
		c.mu.Unlock()
	}
	return res, nil
}

// Time is the server's clock, as its last answer told it.
func (c *Client) Time() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.Now().Add(c.skew)
}

func (c *Client) hold(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if at := c.Now().Add(d); at.After(c.until) {
		c.until = at
	}
}

// lost replaces an error of net/http, which would repeat the whole address with its query.
func (c *Client) lost(err error, u *url.URL) error {
	var outer *url.Error
	if errors.As(err, &outer) {
		err = outer.Err
	}
	switch {
	case errors.Is(err, ErrInternal):
		return fmt.Errorf("%s (%s): %w", c.System, u.Hostname(), ErrInternal)
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return fmt.Errorf("%s (%s) did not answer in time: %w", c.System, u.Hostname(), err)
	}
	return fmt.Errorf("%s (%s) cannot be reached: %w", c.System, u.Hostname(), err)
}

func sleep(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// Sleep waits between polls.
func Sleep(ctx context.Context, d time.Duration) error { return sleep(ctx, d) }

func backoff(n int) time.Duration {
	return min(time.Second<<(n-1), time.Minute) + time.Duration(rand.IntN(1000))*time.Millisecond
}

// retryAfter reads both forms of RFC 9110: seconds, or a date.
func retryAfter(h http.Header, now time.Time) (time.Duration, bool) {
	v := h.Get("Retry-After")
	if s, err := strconv.ParseFloat(v, 64); err == nil && s >= 0 {
		return time.Duration(min(s, longest.Seconds()) * float64(time.Second)), true
	}
	if at, err := http.ParseTime(v); err == nil {
		return min(max(0, at.Sub(now)), longest), true
	}
	return 0, false
}

var word = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_.-]{1,60}$`)

// codeOf finds the short reason in an error answer. Free text is left out: it may repeat values.
func codeOf(body []byte) string {
	var v any
	if json.Unmarshal(body, &v) != nil {
		return ""
	}
	if list, ok := v.([]any); ok && len(list) > 0 { // Salesforce
		v = list[0]
	}
	m, _ := v.(map[string]any)
	if inner, ok := m["error"].(map[string]any); ok { // Google, Graph
		if list, ok := inner["errors"].([]any); ok && len(list) > 0 {
			if first, ok := list[0].(map[string]any); ok && first["reason"] != nil {
				inner = first
			}
		}
		m = inner
	}
	for _, k := range []string{"reason", "errorCode", "code", "error", "status"} {
		if s, ok := m[k].(string); ok && word.MatchString(s) {
			return s
		}
	}
	return ""
}
