// Package setup reads and changes the settings of an installation over the public API: for the
// command-line tool, the Terraform provider and the check in a pull request. It uses a person's
// sign-in and so has a person's rights.
package setup

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

const maxAnswer = 64 << 20

// Session is a sign-in. It is as good as the password until it ends: never print it.
type Session struct {
	URL     string `json:"url"`
	Access  string `json:"access_token"`
	Refresh string `json:"refresh_token"`
}

type Client struct {
	mu   sync.Mutex
	s    Session
	http *http.Client
	// Changed is called with a renewed session, so that it can be kept.
	Changed func(Session)
}

// Refused is an answer of the control plane that is not a success.
type Refused struct {
	Status int
	Text   string
}

func (r *Refused) Error() string { return r.Text }

// IsStatus says whether err is an answer with this status.
func IsStatus(err error, status int) bool {
	var r *Refused
	return errors.As(err, &r) && r.Status == status
}

// Address checks and shortens the address of an installation. Without TLS the password would be
// readable on the way, so only this computer is allowed without it, or insecure says yes.
func Address(text string, insecure bool) (string, error) {
	u, err := url.Parse(strings.TrimRight(strings.TrimSpace(text), "/"))
	if err != nil || u.Host == "" || u.Scheme != "https" && u.Scheme != "http" {
		return "", errors.New("the address must look like https://dcraft.example.com")
	}
	if u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return "", errors.New("the address must not hold a login, a question mark or a #")
	}
	ip := net.ParseIP(u.Hostname())
	if u.Scheme == "http" && !insecure && u.Hostname() != "localhost" && (ip == nil || !ip.IsLoopback()) {
		return "", errors.New("the address is not encrypted (http), so others could read the password on the way. Use https")
	}
	u.Path = strings.TrimSuffix(u.Path, "/api/v1")
	return u.String(), nil
}

func New(s Session) *Client {
	return &Client{s: s, http: &http.Client{Timeout: 2 * time.Minute, CheckRedirect: func(*http.Request, []*http.Request) error {
		return errors.New("the address sends requests on to another one. Use the final address")
	}}}
}

// Login signs in with a user name and a password.
func Login(ctx context.Context, address, user, password string) (*Client, error) {
	c := New(Session{URL: address})
	var got struct {
		Access  string `json:"access_token"`
		Refresh string `json:"refresh_token"`
	}
	if _, err := c.send(ctx, http.MethodPost, "/auth/login", map[string]string{"username": user, "password": password}, &got, ""); err != nil {
		return nil, err
	}
	if got.Access == "" {
		return nil, errors.New("the installation gave no session. Does this user need a second step to sign in?")
	}
	c.s.Access, c.s.Refresh = got.Access, got.Refresh
	return c, nil
}

func (c *Client) Session() Session {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.s
}

// Logout ends the session at the server.
func (c *Client) Logout(ctx context.Context) error {
	s := c.Session()
	_, err := c.send(ctx, http.MethodPost, "/auth/logout", map[string]string{"refresh_token": s.Refresh}, nil, s.Access)
	return err
}

func (c *Client) renew(ctx context.Context, old string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.s.Access != old {
		return true // another request did it meanwhile
	}
	if c.s.Refresh == "" {
		return false
	}
	var got struct {
		Access  string `json:"access_token"`
		Refresh string `json:"refresh_token"`
	}
	if _, err := c.send(ctx, http.MethodPost, "/auth/refresh", map[string]string{"refresh_token": c.s.Refresh}, &got, ""); err != nil || got.Access == "" {
		return false
	}
	c.s.Access = got.Access
	if got.Refresh != "" {
		c.s.Refresh = got.Refresh
	}
	if c.Changed != nil {
		c.Changed(c.s)
	}
	return true
}

// Do sends one request below /api/v1. in and out may be nil. A session that ended is renewed once.
func (c *Client) Do(ctx context.Context, method, path string, in, out any) error {
	token := c.Session().Access
	status, err := c.send(ctx, method, path, in, out, token)
	if status == http.StatusUnauthorized && c.renew(ctx, token) {
		_, err = c.send(ctx, method, path, in, out, c.Session().Access)
	}
	if IsStatus(err, http.StatusUnauthorized) {
		return &Refused{http.StatusUnauthorized, "the session has ended, sign in again"}
	}
	return err
}

func (c *Client) send(ctx context.Context, method, path string, in, out any, token string) (int, error) {
	var body io.Reader
	if in != nil {
		raw, err := json.Marshal(in)
		if err != nil {
			return 0, err
		}
		body = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.s.URL+"/api/v1"+path, body)
	if err != nil {
		return 0, err
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	res, err := c.http.Do(req)
	if err != nil {
		return 0, fmt.Errorf("the installation cannot be reached: %w", err)
	}
	defer res.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(res.Body, maxAnswer+1))
	if err != nil {
		return res.StatusCode, err
	}
	if len(raw) > maxAnswer {
		return res.StatusCode, errors.New("the answer is too large")
	}
	if res.StatusCode >= 300 {
		return res.StatusCode, &Refused{res.StatusCode, reason(res.StatusCode, raw)}
	}
	if out == nil || len(raw) == 0 {
		return res.StatusCode, nil
	}
	if err := json.Unmarshal(raw, out); err != nil {
		return res.StatusCode, errors.New("the answer is not one of a DCraft control plane. Is the address right?")
	}
	return res.StatusCode, nil
}

// reason is what the control plane says to people. Its details can repeat what was sent, a password
// too, so of a validation error only the place and the message are taken.
func reason(status int, raw []byte) string {
	var got struct {
		Detail  json.RawMessage `json:"detail"`
		Error   json.RawMessage `json:"error"`
		Message string          `json:"message"`
	}
	_ = json.Unmarshal(raw, &got)
	for _, one := range []json.RawMessage{got.Detail, got.Error} {
		var text string
		if json.Unmarshal(one, &text) == nil && text != "" && status < 500 {
			return text
		}
		var in struct {
			Message string          `json:"message"`
			Details json.RawMessage `json:"details"`
		}
		if json.Unmarshal(one, &in) == nil && in.Message != "" && status < 500 {
			if places := fields(in.Details); places != "" {
				return places
			}
			return in.Message
		}
		if places := fields(one); places != "" {
			return places
		}
	}
	switch {
	case status == http.StatusUnauthorized:
		return "the user name, the password or the session is not right"
	case status == http.StatusForbidden:
		return "this user has no right to do it"
	case got.Message != "" && status < 500:
		return got.Message
	}
	return fmt.Sprintf("the installation answered with status %d", status)
}

func fields(raw json.RawMessage) string {
	var list []struct {
		Loc   []any  `json:"loc"`
		Field string `json:"field"`
		Msg   string `json:"msg"`
		Text  string `json:"message"`
	}
	if json.Unmarshal(raw, &list) != nil {
		return ""
	}
	var out []string
	for _, f := range list {
		place := f.Field
		for _, l := range f.Loc {
			if l != "body" {
				place = strings.TrimPrefix(place+"."+fmt.Sprint(l), ".")
			}
		}
		if text := f.Msg + f.Text; text != "" {
			out = append(out, strings.TrimPrefix(place+": "+text, ": "))
		}
	}
	return strings.Join(out, "; ")
}
