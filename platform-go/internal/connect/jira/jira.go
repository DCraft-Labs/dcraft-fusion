// Package jira reads issues, comments and who may see them from Jira Cloud.
// https://developer.atlassian.com/cloud/jira/platform/rest/v3/
package jira

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"dcraft/platform/internal/connect"
	"dcraft/platform/internal/connect/appkit"
)

const (
	schema        = "jira"
	issuesTable   = "issues"
	commentsTable = "comments"
)

func init() { connect.RegisterSource("jira", open) }

type source struct {
	base, site string // the address for requests, and of the site
	login      string // where the OAuth token comes from, replaced in tests
	keys       []string
	poll       time.Duration
	compare    time.Duration // at the latest
	least      time.Duration // between two comparisons of a small site
	people     time.Duration
	c          *appkit.Client
	// Content never uses up the requests that these need.
	whos, rules, census lane // people, rules, and the comparison of everything
	points              bool // the login is limited by points per hour, see lane
}

var (
	perSecond = 10.0             // requests for content, more in tests
	saveEvery = 10 * time.Second // shorter in tests
)

var cloudID = regexp.MustCompile(`^[0-9a-fA-F-]{36}$`)

func open(_ context.Context, s connect.Settings) (connect.Source, error) {
	g, err := newSource(s)
	if err != nil {
		return nil, err // never a nil *source, which would not look like nil
	}
	return g, nil
}

func newSource(s connect.Settings) (*source, error) {
	if err := s.Need("url"); err != nil {
		return nil, err
	}
	u, err := appkit.CheckURL(s.Str("url"))
	if err != nil {
		return nil, connect.Fatal(err)
	}
	g := &source{base: u.Scheme + "://" + u.Host, site: strings.ToLower(u.Host), login: "https://auth.atlassian.com/oauth/token",
		poll:    time.Duration(appkit.Between(s.Int("poll_seconds", 30), 10, 86400)) * time.Second,
		compare: time.Duration(appkit.Between(s.Int("compare_hours", 6), 1, 168)) * time.Hour,
		people:  peopleEvery(s),
		least:   time.Minute,
		c:       appkit.NewClient("Jira", perSecond),
		points:  s.Str("auth") == "oauth"}
	// Jira allows 100 requests a second to each address, 25 on the free plan, and says how long
	// to wait after more: https://developer.atlassian.com/cloud/jira/platform/rate-limiting/
	g.whos.c, g.whos.share = appkit.NewClient("Jira", 4*perSecond), 0.3
	g.rules.c, g.rules.share = appkit.NewClient("Jira", 4*perSecond), 0.2
	g.census.c, g.census.share, g.census.each = appkit.NewClient("Jira", perSecond), 0.2, 2*time.Second
	for _, k := range appkit.Words(s.Str("projects")) {
		g.keys = append(g.keys, strings.ToUpper(k))
	}
	id := s.Str("cloud_id")
	if id != "" {
		if !cloudID.MatchString(id) {
			return nil, connect.Fatal(errors.New("the cloud ID has the wrong form"))
		}
		g.base = "https://api.atlassian.com/ex/jira/" + id
	}
	if s.Str("auth") != "oauth" {
		if err := s.Need("email", "api_token"); err != nil {
			return nil, err
		}
		basic := "Basic " + base64.StdEncoding.EncodeToString([]byte(s.Str("email")+":"+s.Str("api_token")))
		for _, c := range g.clients() {
			c.Sign = func(_ context.Context, r *http.Request) error { r.Header.Set("Authorization", basic); return nil }
		}
		return g, nil
	}
	if err := s.Need("client_id", "client_secret", "cloud_id"); err != nil {
		return nil, err
	}
	token := &appkit.Token{Fetch: func(ctx context.Context) (string, time.Duration, error) {
		got, err := appkit.Grant(ctx, g.c, g.login, url.Values{"grant_type": {"client_credentials"}, "client_id": {s.Str("client_id")},
			"client_secret": {s.Str("client_secret")}}, "", "")
		return got.AccessToken, got.Life(), err
	}}
	for _, c := range g.clients() {
		token.Use(c)
	}
	return g, nil
}

// peopleEvery is how often people and rules are read. The people_minutes of older versions is
// ignored: it was stored as 30 also when nobody chose it, and the screen no longer shows it.
func peopleEvery(s connect.Settings) time.Duration {
	return time.Duration(appkit.Between(s.Int("people_seconds", 60), 30, 3600)) * time.Second
}

func (g *source) clients() []*appkit.Client {
	return []*appkit.Client{g.c, g.whos.c, g.rules.c, g.census.c}
}

func (g *source) Close() error {
	for _, c := range g.clients() {
		c.Close()
	}
	return nil
}

// signedIn makes sure that Jira knows the login. Jira answers many questions of a wrong login as
// if a stranger had asked, with fewer rows and without an error.
func (g *source) signedIn(ctx context.Context) error {
	var me struct{ AccountID string }
	if err := g.get(ctx, "myself", &me); err != nil {
		return err
	}
	if me.AccountID == "" {
		return connect.Fatal(errors.New("Jira did not accept the login"))
	}
	var can struct {
		Permissions map[string]struct{ HavePermission bool }
	}
	if err := g.get(ctx, "mypermissions?permissions=ADMINISTER,USER_PICKER", &can); err != nil {
		return err
	}
	if !can.Permissions["ADMINISTER"].HavePermission {
		return connect.Fatal(errors.New("the login needs the global permission \"Administer Jira\", which is what lets it read who may see a project"))
	}
	return nil
}

func (g *source) Check(ctx context.Context) error {
	err := g.signedIn(ctx)
	if err == nil {
		_, err = g.projects(ctx)
	}
	return appkit.Explain(err)
}

func (g *source) Discover(context.Context) ([]connect.Table, error) { return tables(), nil }

func tables() []connect.Table {
	col := func(name, kind string) connect.Column { return connect.Column{Name: name, Type: kind, Nullable: true} }
	issues := connect.Table{Schema: schema, Name: issuesTable, Keys: []string{"id"}, Columns: []connect.Column{{Name: "id", Type: connect.String},
		col("key", connect.String), col("project_id", connect.String), col("project_key", connect.String), col("url", connect.String),
		col("type", connect.String), col("status", connect.String), col("status_category", connect.String), col("priority", connect.String),
		col("resolution", connect.String), col("summary", connect.String), col("description", connect.String), col("labels", connect.List),
		col("parent_id", connect.String), col("reporter_id", connect.String), col("reporter", connect.String), col("assignee_id", connect.String),
		col("assignee", connect.String), col("created", connect.Timestamptz), col("updated", connect.Timestamptz), col("resolved", connect.Timestamptz),
		col("due", connect.Date), col("security_level", connect.String), col("other_fields", connect.String)}}
	comments := connect.Table{Schema: schema, Name: commentsTable, Keys: []string{"id"}, Columns: []connect.Column{{Name: "id", Type: connect.String},
		col("issue_id", connect.String), col("issue_key", connect.String), col("project_id", connect.String), col("author_id", connect.String),
		col("author", connect.String), col("body", connect.String), col("internal", connect.Boolean), col("created", connect.Timestamptz),
		col("updated", connect.Timestamptz)}}
	return []connect.Table{appkit.AccessLayout(schema), appkit.PrincipalsLayout(schema), issues, comments}
}

type user struct {
	AccountID, AccountType, DisplayName, EmailAddress string
	Active                                            bool
}

type project struct {
	ID, Key, Name, Style string
	Lead                 user
	rules
}

// projects lists the chosen projects, or all that the login sees.
func (g *source) projects(ctx context.Context) (map[string]*project, error) {
	out, keys := map[string]*project{}, map[string]bool{}
	err := pages(ctx, g, "project/search?status=live&status=archived&expand=lead&maxResults=100", func(page []*project) error {
		for _, p := range page {
			if len(g.keys) == 0 || contains(g.keys, p.Key) {
				out[p.ID], keys[p.Key] = p, true
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	for _, k := range g.keys {
		if !keys[k] && !projectKey.MatchString(k) {
			return nil, connect.Fatal(fmt.Errorf("%.40q is not a project key", k))
		}
	}
	if len(out) == 0 {
		return nil, connect.Fatal(errors.New("the login sees none of the chosen projects"))
	}
	return out, nil
}

var projectKey = regexp.MustCompile(`^[A-Z][A-Z0-9_]+$`)

func contains(list []string, s string) bool {
	for _, one := range list {
		if one == s {
			return true
		}
	}
	return false
}

// pages reads a list that is counted by startAt.
func pages[T any](ctx context.Context, g *source, path string, take func([]T) error) error {
	sep := "?"
	if strings.Contains(path, "?") {
		sep = "&"
	}
	for at := 0; ; {
		var out struct {
			Values []T
			IsLast *bool
			Total  *int
		}
		if err := g.get(ctx, path+sep+"startAt="+strconv.Itoa(at), &out); err != nil {
			return err
		}
		cost(ctx, 2*len(out.Values))
		if err := take(out.Values); err != nil {
			return err
		}
		at += len(out.Values)
		if len(out.Values) == 0 || out.IsLast != nil && *out.IsLast || out.IsLast == nil && out.Total != nil && at >= *out.Total {
			return nil
		}
	}
}
