// Package rest reads any JSON API that a person describes with settings.
package rest

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"dcraft/platform/internal/connect"
	"dcraft/platform/internal/connect/appkit"
)

const schema = "rest"

func init() { connect.RegisterSource("rest", open) }

// Table describes one list of the API.
type Table struct {
	Name    string            `json:"name"`
	Path    string            `json:"path"`
	Query   map[string]string `json:"query"`
	Items   string            `json:"items"` // where the list is in the answer, such as "data.orders". Empty: the answer is the list
	Key     words             `json:"key"`
	Columns map[string]string `json:"columns"` // types of columns that must not be guessed
	Paging  Paging            `json:"paging"`
	Cursor  *Cursor           `json:"cursor"`
	// Complete says that the list without a cursor holds everything that exists. Rows that are no
	// longer in it are then deleted.
	Complete bool `json:"complete"`
}

type Paging struct {
	Type      string `json:"type"` // none, page, offset, cursor, link, next_url
	Param     string `json:"param"`
	SizeParam string `json:"size_param"`
	Size      int    `json:"size"`
	First     *int   `json:"first"`
	Next      string `json:"next"` // where the answer names the next cursor or address
}

type Cursor struct {
	Field   string `json:"field"`
	Param   string `json:"param"`
	Format  string `json:"format"` // iso, unix, unix_ms, number
	Overlap *int   `json:"overlap_seconds"`
}

// words is a text or a list of texts.
type words []string

func (w *words) UnmarshalJSON(raw []byte) error {
	var one string
	if json.Unmarshal(raw, &one) == nil {
		*w = words{one}
		return nil
	}
	return json.Unmarshal(raw, (*[]string)(w))
}

type source struct {
	base     *url.URL
	keyParam string // the key goes into this part of the query
	key      string
	tables   []Table
	atOnce   int // requests that run at the same time, where pages are numbers
	poll     time.Duration
	compare  time.Duration
	c        *appkit.Client
}

var (
	tableName  = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]{0,62}$`)
	headerName = regexp.MustCompile(`^[A-Za-z0-9-]{1,64}$`)
	kinds      = []string{connect.Boolean, connect.Long, connect.Double, connect.Date, connect.Timestamp, connect.Timestamptz, connect.String}
	reserved   = []string{"authorization", "host", "content-length", "transfer-encoding", "connection"}
)

func open(_ context.Context, s connect.Settings) (connect.Source, error) {
	g, err := newSource(s)
	if err != nil {
		return nil, err // never a nil *source, which would not look like nil
	}
	return g, nil
}

func newSource(s connect.Settings) (*source, error) {
	if err := s.Need("url", "tables"); err != nil {
		return nil, err
	}
	u, err := appkit.CheckURL(s.Str("url"))
	if err != nil {
		return nil, connect.Fatal(err)
	}
	if u.RawQuery != "" || u.Fragment != "" || u.User != nil {
		return nil, connect.Fatal(errors.New("the address must not hold a query, a login or a fragment"))
	}
	g := &source{base: u, c: appkit.NewClient("the API", float64(appkit.Between(s.Int("requests_per_second", 5), 1, 1000))),
		atOnce:  appkit.Between(s.Int("requests_at_once", 1), 1, 16),
		poll:    time.Duration(appkit.Between(s.Int("poll_seconds", 300), 5, 86400)) * time.Second,
		compare: time.Duration(appkit.Between(s.Int("compare_hours", 24), 1, 720)) * time.Hour}
	if g.tables, err = parse(s.Str("tables")); err != nil {
		return nil, connect.Fatal(err)
	}
	return g, g.login(s)
}

func (g *source) login(s connect.Settings) error {
	header := func(name, value string) {
		g.c.Sign = func(_ context.Context, r *http.Request) error { r.Header.Set(name, value); return nil }
	}
	switch s.Str("auth") {
	case "", "none":
	case "header":
		if err := s.Need("key"); err != nil {
			return err
		}
		name := s.Str("key_name")
		if name == "" {
			name = "Authorization"
		}
		if !headerName.MatchString(name) || slices.Contains(reserved[1:], strings.ToLower(name)) {
			return connect.Fatal(errors.New("the name of the header for the key is not allowed"))
		}
		value := s.Str("key")
		if p := s.Str("key_prefix"); p != "" {
			value = p + " " + value
		}
		if strings.ContainsAny(value, "\r\n") {
			return connect.Fatal(errors.New("the key holds a line break"))
		}
		header(name, value)
	case "query":
		if err := s.Need("key", "key_name"); err != nil {
			return err
		}
		g.keyParam, g.key = s.Str("key_name"), s.Str("key")
	case "basic":
		if err := s.Need("username"); err != nil {
			return err
		}
		header("Authorization", "Basic "+base64.StdEncoding.EncodeToString([]byte(s.Str("username")+":"+s.Str("password"))))
	case "oauth":
		if err := s.Need("token_url", "client_id", "client_secret"); err != nil {
			return err
		}
		at, err := appkit.CheckURL(s.Str("token_url"))
		if err != nil {
			return connect.Fatal(fmt.Errorf("the address for tokens: %w", err))
		}
		form := url.Values{"grant_type": {"client_credentials"}}
		if scope := s.Str("scope"); scope != "" {
			form.Set("scope", scope)
		}
		id, secret := s.Str("client_id"), s.Str("client_secret")
		if s.Bool("secret_in_form", false) {
			form.Set("client_id", id)
			form.Set("client_secret", secret)
			id, secret = "", ""
		}
		(&appkit.Token{Fetch: func(ctx context.Context) (string, time.Duration, error) {
			got, err := appkit.Grant(ctx, g.c, at.String(), form, id, secret)
			return got.AccessToken, got.Life(), err
		}}).Use(g.c)
	default:
		return connect.Fatal(errors.New("this way of signing in is not known"))
	}
	return nil
}

func parse(text string) ([]Table, error) {
	var out []Table
	d := json.NewDecoder(bytes.NewReader([]byte(text)))
	d.DisallowUnknownFields()
	if err := d.Decode(&out); err != nil {
		var at *json.SyntaxError
		if errors.As(err, &at) {
			return nil, fmt.Errorf("the description of the tables is not valid JSON at character %d", at.Offset)
		}
		return nil, fmt.Errorf("the description of the tables: %s", strings.TrimPrefix(err.Error(), "json: "))
	}
	if len(out) == 0 || len(out) > 100 {
		return nil, errors.New("describe between 1 and 100 tables")
	}
	names := map[string]bool{}
	for i := range out {
		t := &out[i]
		if !tableName.MatchString(t.Name) || names[t.Name] {
			return nil, fmt.Errorf("table %d needs a name of its own, of letters, digits and _", i+1)
		}
		names[t.Name] = true
		if err := t.check(); err != nil {
			return nil, fmt.Errorf("%s: %w", t.Name, err)
		}
	}
	return out, nil
}

func (t *Table) check() error {
	if len(t.Key) == 0 || slices.Contains(t.Key, "") {
		return errors.New("it needs a key: the field, or fields, that name a row")
	}
	if u, err := url.Parse(t.Path); err != nil || u.IsAbs() || u.Host != "" || u.RawQuery != "" || strings.Contains(t.Path, "..") {
		return errors.New("the path must be a path below the address, without a query")
	}
	for name, kind := range t.Columns {
		if name == "" || !slices.Contains(kinds, kind) {
			return fmt.Errorf("the type of a column must be one of %s", strings.Join(kinds, ", "))
		}
	}
	p := &t.Paging
	if p.Type == "" {
		p.Type = "none"
	}
	if p.Size < 0 || p.Size > 100000 || p.Size == 0 && p.SizeParam != "" {
		return errors.New("the page size is wrong or missing")
	}
	switch p.Type {
	case "none", "link":
	case "page", "offset":
		if p.Param == "" {
			return errors.New("the paging needs the name of its parameter")
		}
		if p.First == nil {
			first := 0
			if p.Type == "page" {
				first = 1
			}
			p.First = &first
		}
	case "cursor":
		if p.Param == "" || p.Next == "" {
			return errors.New("paging by cursor needs \"param\" and \"next\"")
		}
	case "next_url":
		if p.Next == "" {
			return errors.New("paging by address needs \"next\"")
		}
	default:
		return errors.New("the paging must be none, page, offset, cursor, link or next_url")
	}
	if c := t.Cursor; c != nil {
		if c.Field == "" || c.Param == "" {
			return errors.New("the cursor needs \"field\" and \"param\"")
		}
		if c.Format == "" {
			c.Format = "iso"
		}
		if !slices.Contains([]string{"iso", "unix", "unix_ms", "number"}, c.Format) {
			return errors.New("the format of the cursor must be iso, unix, unix_ms or number")
		}
		if c.Overlap == nil {
			five := 300
			c.Overlap = &five
		}
		if *c.Overlap < 0 {
			return errors.New("the overlap must not be negative")
		}
	}
	return nil
}

// read turns the value of a cursor field into a number that can be compared.
func (c *Cursor) read(v any) (int64, bool) {
	text := fmt.Sprint(v)
	if c.Format == "iso" {
		for _, form := range []string{time.RFC3339Nano, "2006-01-02T15:04:05.999999999", "2006-01-02 15:04:05.999999999", "2006-01-02T15:04:05.999-0700", time.DateOnly} {
			if t, err := time.Parse(form, text); err == nil {
				return t.UnixMicro(), true
			}
		}
		return 0, false
	}
	if n, err := strconv.ParseInt(text, 10, 64); err == nil {
		return n, true
	}
	f, err := strconv.ParseFloat(text, 64)
	return int64(f), err == nil
}

// write is the value to ask with: a little before the newest row that was seen, because rows
// can become visible late.
func (c *Cursor) write(at int64) string {
	back := int64(*c.Overlap)
	switch c.Format {
	case "iso":
		return time.UnixMicro(at).Add(-time.Duration(back) * time.Second).UTC().Format("2006-01-02T15:04:05Z")
	case "unix":
		return strconv.FormatInt(at-back, 10)
	case "unix_ms":
		return strconv.FormatInt(at-back*1000, 10)
	}
	return strconv.FormatInt(at, 10) // a counting number has no time to go back by
}
