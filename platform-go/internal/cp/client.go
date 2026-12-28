// Package cp is the client for the control plane's internal API.
package cp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"dcraft/platform/internal/contract"
)

// ErrStale means the job now belongs to another attempt: stop working on it.
var ErrStale = errors.New("job lease lost")

type Client struct {
	base, token string
	http        *http.Client
}

func New(baseURL, token string) *Client {
	return &Client{base: strings.TrimRight(baseURL, "/") + "/api/v1/internal", token: token,
		http: &http.Client{Timeout: 30 * time.Second}}
}

// Do sends one request to the internal API. out may be nil. It returns the HTTP status.
func (c *Client) Do(ctx context.Context, method, path string, header http.Header, in, out any) (int, error) {
	var body io.Reader
	if in != nil {
		raw, err := json.Marshal(in)
		if err != nil {
			return 0, err
		}
		body = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.base+path, body)
	if err != nil {
		return 0, err
	}
	for k, v := range header {
		req.Header[k] = v
	}
	req.Header.Set("X-Worker-Token", c.token)
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	res, err := c.http.Do(req)
	if err != nil {
		return 0, err
	}
	defer res.Body.Close()
	if res.StatusCode >= 400 {
		msg, _ := io.ReadAll(io.LimitReader(res.Body, 2048))
		return res.StatusCode, fmt.Errorf("control plane %s %s: %s: %s", method, path, res.Status, msg)
	}
	if out == nil || res.StatusCode == http.StatusNoContent || res.StatusCode == http.StatusNotModified {
		_, _ = io.Copy(io.Discard, res.Body)
		return res.StatusCode, nil
	}
	return res.StatusCode, json.NewDecoder(res.Body).Decode(out)
}

func bankQuery(bankID string) string {
	if bankID == "" {
		return ""
	}
	return "?bank_id=" + url.QueryEscape(bankID)
}

// Bundle returns the policy bundle, or nil when it still matches etag.
func (c *Client) Bundle(ctx context.Context, bankID, etag string) (*contract.Bundle, error) {
	h := http.Header{}
	if etag != "" {
		h.Set("If-None-Match", `"`+etag+`"`)
	}
	var b contract.Bundle
	code, err := c.Do(ctx, http.MethodGet, "/platform/policy-bundle"+bankQuery(bankID), h, nil, &b)
	if err != nil || code == http.StatusNotModified {
		return nil, err
	}
	return &b, nil
}

// Claim returns the next job, or nil when there is none.
func (c *Client) Claim(ctx context.Context, worker string, kinds []string, lease time.Duration) (*contract.Job, error) {
	var job *contract.Job
	_, err := c.Do(ctx, http.MethodPost, "/platform/jobs/claim", nil,
		map[string]any{"worker": worker, "kinds": kinds, "lease_seconds": int(lease.Seconds())}, &job)
	return job, err
}

func (c *Client) Renew(ctx context.Context, worker string, job *contract.Job, lease time.Duration) error {
	code, err := c.Do(ctx, http.MethodPost, "/platform/jobs/"+job.ID+"/renew", nil,
		map[string]any{"worker": worker, "attempt": job.Attempt, "lease_seconds": int(lease.Seconds())}, nil)
	if code == http.StatusConflict {
		return ErrStale
	}
	return err
}

func (c *Client) Finish(ctx context.Context, worker string, job *contract.Job, result any, failure error, retry bool) error {
	body := map[string]any{"worker": worker, "attempt": job.Attempt, "ok": failure == nil, "retry": retry}
	// A handler that fails often returns a typed nil. It is not nil here, but would be sent as null, which is refused.
	raw, err := json.Marshal(result)
	if err != nil {
		return err
	}
	if string(raw) != "null" {
		body["result"] = json.RawMessage(raw)
	}
	if failure != nil {
		body["error"] = failure.Error()
	}
	code, err := c.Do(ctx, http.MethodPost, "/platform/jobs/"+job.ID+"/finish", nil, body, nil)
	if code == http.StatusConflict {
		return ErrStale
	}
	return err
}

// Evidence adds a ledger entry. body must not contain personal data.
func (c *Client) Evidence(ctx context.Context, bankID *string, actor, kind, subject string, body any) error {
	_, err := c.Do(ctx, http.MethodPost, "/platform/evidence", nil,
		map[string]any{"bank_id": bankID, "actor": actor, "kind": kind, "subject": subject, "body": body}, nil)
	return err
}

func (c *Client) Decisions(ctx context.Context, bankID *string, d []contract.Decision) error {
	_, err := c.Do(ctx, http.MethodPost, "/platform/decisions", nil,
		map[string]any{"bank_id": bankID, "decisions": d}, nil)
	return err
}
