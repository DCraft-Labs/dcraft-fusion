// Package confluence reads pages, blog posts, their comments and attachments, and who may see
// them, from Confluence Cloud.
//
// https://developer.atlassian.com/cloud/confluence/rest/v2/intro/ and, where v2 has nothing yet,
// https://developer.atlassian.com/cloud/confluence/rest/v1/intro/
//
// Confluence has no change feed for a login like ours, and a changed restriction leaves no trace
// on the page. So this source keeps the whole tree of the chosen spaces in memory, without
// content, reads it again and again beside the copying (watch.go), and tells docstore what is
// different. docstore sends rights, content and deletes.
package confluence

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

	"golang.org/x/sync/errgroup"

	"dcraft/platform/internal/connect"
	"dcraft/platform/internal/connect/appkit"
	"dcraft/platform/internal/connect/docread"
	"dcraft/platform/internal/connect/docstore"
)

const schema = "confluence"

func init() { connect.RegisterSource("confluence", open) }

type source struct {
	base, site string // the address for requests, and of the site
	login      string // where the OAuth token comes from
	gateway    string // for the audit log
	cloud      string // ID of the site, if a person entered it
	keys       map[string]bool
	personal   bool
	comments   bool
	poll       time.Duration
	compare    time.Duration
	people     time.Duration
	perSecond  int
	textLimit  int
	fileLimit  int64
	shut       map[string]bool // mail addresses of people who may not use the site, see shutOut
	told       bool            // that this cannot be found out
	c          *appkit.Client
	log        *appkit.Client // for the audit log, so that its refusals do not hold up the rest
}

var (
	cloudID  = regexp.MustCompile(`^[0-9a-fA-F-]{36}$`)
	spaceKey = regexp.MustCompile(`^~?[A-Za-z0-9_.:-]+$`)
)

func open(_ context.Context, s connect.Settings) (connect.Source, error) {
	g, err := newSource(s)
	if err != nil {
		return nil, err // never a nil *source, which would not look like nil
	}
	return docread.With(g, s)
}

func newSource(s connect.Settings) (*source, error) {
	if err := s.Need("url"); err != nil {
		return nil, err
	}
	u, err := appkit.CheckURL(s.Str("url"))
	if err != nil {
		return nil, connect.Fatal(err)
	}
	oauth := s.Str("auth") == "oauth"
	g := &source{base: u.Scheme + "://" + u.Host, site: strings.ToLower(u.Host), login: "https://auth.atlassian.com/oauth/token",
		cloud: strings.ToLower(s.Str("cloud_id")), keys: map[string]bool{}, personal: s.Bool("include_personal", false), comments: s.Bool("include_comments", true),
		poll:    time.Duration(appkit.Between(s.Int("poll_seconds", 30), 10, 86400)) * time.Second,
		compare: time.Duration(appkit.Between(s.Int("compare_hours", 24), 1, 720)) * time.Hour,
		people:  docstore.PeopleEvery(s),
		// OAuth has 65,000 points an hour: one for each question, and more for what it returns.
		// When they are used up, Confluence answers nothing until the next hour. API tokens have none.
		// https://developer.atlassian.com/cloud/confluence/rate-limiting/
		perSecond: appkit.Between(s.Int("requests_per_second", 6), 1, 30),
		textLimit: appkit.Between(s.Int("max_text_kb", 1000), 1, 3000) << 10, fileLimit: int64(appkit.Between(s.Int("max_file_mb", 25), 1, 100)) << 20}
	g.c, g.log = appkit.NewClient("Confluence", float64(g.perSecond)), appkit.NewClient("The audit log of Confluence", 1)
	for _, k := range appkit.Words(s.Str("spaces")) {
		if !spaceKey.MatchString(k) {
			return nil, connect.Fatal(fmt.Errorf("%.40q is not the key of a space", k))
		}
		g.keys[strings.ToLower(k)] = true
	}
	g.gateway = g.base + "/gateway/api"
	if g.cloud != "" {
		if !cloudID.MatchString(g.cloud) {
			return nil, connect.Fatal(errors.New("the cloud ID has the wrong form"))
		}
		// https://support.atlassian.com/user-management/docs/manage-api-tokens-for-service-accounts/
		g.base, g.gateway = "https://api.atlassian.com/ex/confluence/"+g.cloud, "https://api.atlassian.com"
	}
	if !oauth {
		if err := s.Need("email", "api_token"); err != nil {
			return nil, err
		}
		basic := "Basic " + base64.StdEncoding.EncodeToString([]byte(s.Str("email")+":"+s.Str("api_token")))
		g.c.Sign = func(_ context.Context, r *http.Request) error { r.Header.Set("Authorization", basic); return nil }
		g.log.Sign = g.c.Sign
		return g, nil
	}
	if err := s.Need("client_id", "client_secret", "cloud_id"); err != nil {
		return nil, err
	}
	// https://support.atlassian.com/user-management/docs/create-oauth-2-0-credential-for-service-accounts/
	token := &appkit.Token{Fetch: func(ctx context.Context) (string, time.Duration, error) {
		got, err := appkit.Grant(ctx, g.c, g.login, url.Values{"grant_type": {"client_credentials"}, "client_id": {s.Str("client_id")},
			"client_secret": {s.Str("client_secret")}}, "", "")
		return got.AccessToken, got.Life(), err
	}}
	token.Use(g.c)
	token.Use(g.log)
	g.log.Refused = nil // a log that is closed to us must not cost the others their token
	return g, nil
}

func (g *source) Close() error { g.c.Close(); g.log.Close(); return nil }

func (g *source) Discover(context.Context) ([]connect.Table, error) {
	return docstore.Tables(schema), nil
}

func (g *source) Read(ctx context.Context, f *connect.Feed) error { return g.read(ctx, f) }

// read runs docstore, and beside it the readers that find out what is different.
func (g *source) read(ctx context.Context, f appkit.Feed) error {
	s := newStore(g)
	kept := &feed{Feed: f, s: s}
	if err := kept.begin(); err != nil {
		return err
	}
	r := docstore.Reader{Store: s, Schema: schema, Poll: g.poll, Sweep: g.compare, People: g.people}
	all, ctx := errgroup.WithContext(ctx)
	all.Go(appkit.Calm(func() error { return s.watch(ctx) }))
	all.Go(appkit.Calm(func() error { return s.guard(ctx) }))
	all.Go(appkit.Calm(func() error { return s.listen(ctx) }))
	all.Go(appkit.Calm(func() error { return r.Read(ctx, kept) }))
	return appkit.Explain(all.Wait())
}

func (g *source) Check(ctx context.Context) error {
	if err := g.signedIn(ctx); err != nil {
		return appkit.Explain(err)
	}
	spaces, err := g.spaces(ctx)
	if err != nil {
		return appkit.Explain(fmt.Errorf("the list of spaces: %w", err))
	}
	roles, err := g.roles(ctx)
	if err != nil {
		return appkit.Explain(fmt.Errorf("the roles of spaces: %w", err))
	}
	for _, sp := range spaces { // one is enough to see whether the login may ask
		door, err := g.door(ctx, sp.ID, roles)
		if err != nil {
			return appkit.Explain(fmt.Errorf("who may see a space: %w", err))
		}
		if door.why != "" {
			return connect.Fatal(errors.New("the login may not read who may see a space"))
		}
		for _, kind := range []string{"pages", "blogposts", "attachments", "footer-comments", "inline-comments"} {
			if strings.HasSuffix(kind, "comments") && !g.comments {
				continue
			}
			var some struct{ Results []content }
			if err := g.c.Get(ctx, g.v2(kind)+"?limit=1", &some); err != nil {
				return appkit.Explain(fmt.Errorf("the list of %s: %w", kind, err))
			}
			if kind == "pages" && len(some.Results) > 0 {
				id := some.Results[0].ID
				if _, err := g.compareLimits(ctx, []string{id}); err != nil {
					return appkit.Explain(fmt.Errorf("the search that finds changed restrictions: %w", err))
				}
				if l, err := g.askLimits(ctx, "page", id); err != nil {
					return appkit.Explain(fmt.Errorf("who may see a page: %w", err))
				} else if l.why != "" {
					return connect.Fatal(errors.New("the login may not read who may see a page"))
				}
			}
		}
		break
	}
	if _, err := g.groups(ctx, "user"); err != nil {
		return appkit.Explain(fmt.Errorf("the groups that may use Confluence: %w", err))
	}
	return nil
}

func (g *source) v2(path string) string { return g.base + "/wiki/api/v2/" + path }
func (g *source) v1(path string) string { return g.base + "/wiki/rest/api/" + path }

// name makes an entry for readers, limited_to and matches.
func (g *source) name(kind, id string) string { return "confluence/" + g.site + "/" + kind + "/" + id }

// signedIn makes sure that Confluence knows the login. It answers a stranger with whatever is
// public and without an error, and everything else would then look deleted.
func (g *source) signedIn(ctx context.Context) error {
	var me struct{ Type, AccountID string }
	if err := g.c.Get(ctx, g.v1("user/current"), &me); err != nil {
		return err
	}
	if me.AccountID == "" || me.Type == "anonymous" {
		return connect.Fatal(errors.New("Confluence did not accept the login"))
	}
	return nil
}

// space is an entry of https://developer.atlassian.com/cloud/confluence/rest/v2/api-group-space/#api-spaces-get
type space struct{ ID, Key, Name, Type, Status string }

// spaces lists the chosen spaces. Archived ones and those in the trash are left out.
func (g *source) spaces(ctx context.Context) (map[string]space, error) {
	out := map[string]space{}
	err := list(ctx, g.c, g.v2("spaces"), url.Values{"status": {"current"}, "limit": {"250"}}, func(page []space) (bool, error) {
		for _, s := range page {
			chosen := g.keys[strings.ToLower(s.Key)] || len(g.keys) == 0 && (s.Type != "personal" || g.personal)
			if s.ID != "" && s.Status == "current" && chosen {
				out[s.ID] = s
			}
		}
		return true, nil
	})
	if err == nil && len(out) == 0 {
		err = connect.Fatal(errors.New("the login sees none of the chosen spaces"))
	}
	return out, err
}

// list reads a list of v2 until its end, or until take has enough. The address of the next page
// is only used for its cursor: behind Atlassian's gateway its path would be wrong.
func list[T any](ctx context.Context, c *appkit.Client, address string, q url.Values, take func([]T) (more bool, err error)) error {
	for {
		var out struct {
			Results []T
			Links   struct{ Next string } `json:"_links"`
		}
		if err := c.Get(ctx, address+"?"+q.Encode(), &out); err != nil {
			return err
		}
		if out.Results == nil { // an answer without a list is not an empty list
			return errors.New("an answer of Confluence holds no list")
		}
		more, err := take(out.Results)
		if err != nil || !more || out.Links.Next == "" {
			return err
		}
		next, err := url.Parse(out.Links.Next)
		if err != nil || next.Query().Get("cursor") == "" || next.Query().Get("cursor") == q.Get("cursor") {
			return errors.New("Confluence did not say where its answer goes on")
		}
		q.Set("cursor", next.Query().Get("cursor"))
	}
}

// counted reads a list of v1 that is counted by start.
func counted[T any](ctx context.Context, c *appkit.Client, address string, q url.Values, take func([]T)) error {
	const most = 200
	q.Set("limit", strconv.Itoa(most))
	for at := 0; ; {
		q.Set("start", strconv.Itoa(at))
		var out struct {
			Results []T
			Links   struct{ Next string } `json:"_links"`
		}
		if err := c.Get(ctx, address+"?"+q.Encode(), &out); err != nil {
			return err
		}
		if out.Results == nil {
			return errors.New("an answer of Confluence holds no list")
		}
		take(out.Results)
		at += len(out.Results)
		if len(out.Results) == 0 || out.Links.Next == "" && len(out.Results) < most {
			return nil
		}
	}
}
