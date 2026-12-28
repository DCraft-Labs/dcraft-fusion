package main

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
)

const maxPage = 32 << 20

// QueryFlux 0.4.0 hides the reason of a refusal from Trino clients: an access rule becomes an
// empty 403, and a cost rule or the table guard looks like a failure of the engine.
const engineError = "Backend engine error"

var (
	errAccess = errors.New("the query was refused: an access or residency rule does not allow one of these tables " +
		"or columns, or the rules could not be checked. Ask for less, or ask the person responsible for the data")
	errStopped = errors.New("the query was stopped by a cost rule or the table guard, or it failed in the engine. " +
		"Write every table as iceberg.schema.table, name the columns you need and filter the rows")
)

// queryFlux speaks the Trino protocol to the SQL gateway and to nothing else.
type queryFlux struct {
	base *url.URL
	http *http.Client
}

func newQueryFlux(address string) (*queryFlux, error) {
	u, err := url.Parse(address)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, errors.New("QUERYFLUX_URL must be the address of QueryFlux, such as http://queryflux:8080")
	}
	return &queryFlux{
		base: &url.URL{Scheme: u.Scheme, Host: u.Host},
		http: &http.Client{
			Timeout: time.Minute,
			// A redirect could carry the caller's token to another host.
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}, nil
}

type page struct {
	NextURI string   `json:"nextUri"`
	Columns []column `json:"columns"`
	Data    [][]any  `json:"data"`
	Error   *struct {
		Message string `json:"message"`
	} `json:"error"`
}

// query runs sql as the owner of the token and reads at most rows rows.
func (q *queryFlux) query(ctx context.Context, authorization, sql string, rows int) (*table, error) {
	p, err := q.call(ctx, http.MethodPost, q.base.JoinPath("/v1/statement"), authorization, sql)
	if err != nil {
		return nil, err
	}
	out := &table{Columns: []column{}, Rows: [][]any{}}
	for {
		if p.Error != nil {
			if p.Error.Message == engineError {
				return nil, errStopped
			}
			return nil, errors.New(p.Error.Message)
		}
		if len(p.Columns) > 0 {
			out.Columns = p.Columns
		}
		room := rows - len(out.Rows)
		out.Rows = append(out.Rows, p.Data[:min(room, len(p.Data))]...)
		if len(p.Data) > room {
			out.Truncated = true
		}
		if p.NextURI == "" {
			return out, nil
		}
		next, err := q.next(p.NextURI)
		if err != nil {
			return nil, err
		}
		if out.Truncated {
			q.cancel(next, authorization)
			return out, nil
		}
		if len(p.Data) == 0 {
			if err := pause(ctx); err != nil {
				q.cancel(next, authorization)
				return nil, errors.New("the query took too long")
			}
		}
		if p, err = q.call(ctx, http.MethodGet, next, authorization, ""); err != nil {
			q.cancel(next, authorization)
			return nil, err
		}
	}
}

// next keeps only the path, so the token never goes to a host other than QueryFlux.
func (q *queryFlux) next(uri string) (*url.URL, error) {
	u, err := url.Parse(uri)
	if err != nil || !strings.HasPrefix(u.Path, "/v1/statement/") {
		return nil, errors.New("QueryFlux sent an address we cannot follow")
	}
	u.Scheme, u.Host, u.User = q.base.Scheme, q.base.Host, nil
	return u, nil
}

func (q *queryFlux) call(ctx context.Context, method string, to *url.URL, authorization, body string) (*page, error) {
	req, err := http.NewRequestWithContext(ctx, method, to.String(), strings.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", authorization)
	req.Header.Set("X-Trino-Source", "lake-mcp")
	res, err := q.http.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, errors.New("the query took too long")
		}
		return nil, errors.New("QueryFlux did not answer")
	}
	defer res.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(res.Body, maxPage+1))
	switch {
	case err != nil:
		return nil, errors.New("QueryFlux stopped answering")
	case len(raw) > maxPage:
		return nil, errors.New("the result is too large, ask for fewer columns or rows")
	case res.StatusCode == http.StatusUnauthorized:
		return nil, errors.New("QueryFlux refused the sign-in token")
	case res.StatusCode == http.StatusForbidden:
		return nil, errAccess
	case res.StatusCode != http.StatusOK:
		return nil, fmt.Errorf("QueryFlux answered with status %d", res.StatusCode)
	}
	p := &page{}
	d := json.NewDecoder(bytes.NewReader(raw))
	d.UseNumber() // keep long numbers exact
	if err := d.Decode(p); err != nil {
		return nil, errors.New("QueryFlux sent an answer we cannot read")
	}
	return p, nil
}

// cancel frees the query. The caller's context may already be over.
func (q *queryFlux) cancel(next *url.URL, authorization string) {
	ctx, stop := context.WithTimeout(context.Background(), 5*time.Second)
	defer stop()
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, next.String(), nil)
	if err != nil {
		return
	}
	req.Header.Set("Authorization", authorization)
	if res, err := q.http.Do(req); err == nil {
		res.Body.Close()
	}
}

func pause(ctx context.Context) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(100 * time.Millisecond):
		return nil
	}
}
