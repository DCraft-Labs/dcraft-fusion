// Package box reads files and rights of a whole Box enterprise with the enterprise event stream.
// https://developer.box.com/guides/events/enterprise-events/for-enterprise
package box

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"dcraft/platform/internal/connect"
	"dcraft/platform/internal/connect/appkit"
	"dcraft/platform/internal/connect/docread"
	"dcraft/platform/internal/connect/docstore"
)

const schema = "box"

var perSecond = 10.0 // calls, more in tests

func init() { connect.RegisterSource("box", open) }

type source struct {
	docstore.Reader
	client, secret, enterprise string
	users, roots               []string // whose files, and only what is in these folders; empty means all
	previewers                 bool     // who may only preview counts as a reader
	textLimit                  int
	fileLimit                  int64

	api, login string // addresses, replaced in tests
	box, store *appkit.Client

	log     hub
	crew    crew
	seen    index
	folders shelves

	mu     sync.Mutex
	me     string          // the app's own account, which must not be named in As-User
	owners map[string]bool // whose files are read
}

func open(_ context.Context, s connect.Settings) (connect.Source, error) {
	b, err := newSource(s)
	if err != nil {
		return nil, err // never a nil *source, which would not look like nil
	}
	return docread.With(b, s)
}

func newSource(s connect.Settings) (*source, error) {
	if err := s.Need("client_id", "client_secret", "enterprise_id"); err != nil {
		return nil, err
	}
	b := &source{client: s.Str("client_id"), secret: s.Str("client_secret"), enterprise: s.Str("enterprise_id"),
		users: appkit.Words(strings.ToLower(s.Str("users"))), roots: appkit.Words(s.Str("folder_ids")), previewers: s.Bool("previewers", false),
		textLimit: appkit.Between(s.Int("max_text_kb", 1000), 1, 3000) << 10, fileLimit: int64(appkit.Between(s.Int("max_file_mb", 25), 1, 100)) << 20,
		api: "https://api.box.com/2.0", login: "https://api.box.com/oauth2/token"}
	for _, id := range append([]string{b.enterprise}, b.roots...) {
		if strings.Trim(id, "0123456789") != "" {
			return nil, connect.Fatal(errors.New("the enterprise ID and the IDs of folders are numbers"))
		}
	}
	if len(b.roots) > 0 && len(b.users) == 0 {
		return nil, connect.Fatal(errors.New("to read only some folders, also name the people who own them"))
	}
	// Box allows 1,000 calls a minute for each user.
	// https://developer.box.com/guides/api-calls/permissions-and-errors/rate-limits
	b.box, b.store = appkit.NewClient("Box", perSecond), appkit.NewClient("Box", perSecond)
	// Client credentials grant for the service account; a token lives 60 minutes.
	// https://developer.box.com/guides/authentication/client-credentials/client-credentials-setup
	(&appkit.Token{Fetch: func(ctx context.Context) (string, time.Duration, error) {
		got, err := appkit.Grant(ctx, b.box, b.login, url.Values{"grant_type": {"client_credentials"}, "client_id": {b.client}, "client_secret": {b.secret},
			"box_subject_type": {"enterprise"}, "box_subject_id": {b.enterprise}}, "", "")
		return got.AccessToken, got.Life(), err
	}}).Use(b.box)
	// Every plan has a number of calls for each month, such as 50,000, and one look a minute already
	// takes 43,000 of them. https://www.box.com/pricing/platform
	poll := time.Duration(appkit.Between(s.Int("poll_seconds", 60), 10, 86400)) * time.Second
	b.Reader = docstore.Reader{Store: b, Schema: schema, Poll: poll, People: docstore.PeopleEvery(s),
		Sweep: time.Duration(appkit.Between(s.Int("compare_hours", 168), 1, 720)) * time.Hour}
	return b, nil
}

func (s *source) Read(ctx context.Context, f *connect.Feed) error { return s.Reader.Read(ctx, f) }

func (s *source) Close() error {
	s.box.Close()
	s.store.Close()
	return nil
}

func (s *source) Discover(context.Context) ([]connect.Table, error) {
	return docstore.Tables(schema), nil
}

func (s *source) Check(ctx context.Context) error {
	step := func(what string, err error) error {
		if err == nil {
			return nil
		}
		return appkit.Explain(fmt.Errorf("%s: %w", what, err))
	}
	drives, err := s.Drives(ctx)
	if err != nil {
		return step("the people of the enterprise cannot be read (permission Manage users)", err)
	}
	if len(drives) == 0 || len(s.users) > 0 && len(drives) < len(s.users) {
		return connect.Fatal(errors.New("some of the chosen people are not active in this enterprise"))
	}
	if _, err := s.Start(ctx, drives[0]); err != nil {
		return step("the events of the enterprise cannot be read (permission Manage enterprise properties)", err)
	}
	var groups struct{ Entries []group }
	if err := s.get(ctx, "", "/groups?limit=1", &groups); err != nil {
		return step("groups cannot be read (permission Manage groups)", err)
	}
	// One person who is not the app itself shows whether the app may act for people.
	for _, d := range drives {
		if ownerOf(d.ID) == s.self() {
			continue
		}
		var root struct{ ID string }
		if err := s.get(ctx, ownerOf(d.ID), "/folders/0?fields=id", &root); err != nil {
			return step("the app may not act for people (App + Enterprise Access, and calls with the as-user header)", err)
		}
		break
	}
	return nil
}

// get asks Box, for a person when user is not empty. The person must not be the app itself.
// https://developer.box.com/guides/authentication/jwt/as-user
func (s *source) get(ctx context.Context, user, path string, out any) error {
	_, body, err := s.box.Do(ctx, appkit.Req{Method: http.MethodGet, URL: s.api + path, Header: s.as(user)})
	if err != nil {
		return err
	}
	return s.box.Decode(body, out)
}

func (s *source) as(user string) http.Header {
	if user == "" || user == s.self() {
		return http.Header{}
	}
	return http.Header{"As-User": {user}}
}

func (s *source) self() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.me
}

type account struct{ ID, Name, Login, Status string }

// active says whether a person can sign in. The two other states only forbid changes.
// https://developer.box.com/reference/resources/user
func (a account) active() bool {
	return a.Status == "active" || a.Status == "cannot_delete_edit" || a.Status == "cannot_delete_edit_upload"
}

func (s *source) accounts(ctx context.Context) ([]account, error) {
	var out []account
	for mark := ""; ; {
		var page struct {
			Entries []account
			Next    string `json:"next_marker"`
		}
		q := url.Values{"user_type": {"managed"}, "usemarker": {"true"}, "limit": {"1000"}, "fields": {"name,login,status"}}
		if mark != "" {
			q.Set("marker", mark)
		}
		if err := s.get(ctx, "", "/users?"+q.Encode(), &page); err != nil {
			return nil, err
		}
		out = append(out, page.Entries...)
		if mark = page.Next; mark == "" {
			return out, nil
		}
	}
}

func ownerOf(drive string) string { return strings.TrimPrefix(drive, "user:") }

// Drives has one drive for each person: every item in Box has exactly one owner. When an owner is
// deactivated, Box closes their files to everybody, so these files are left out here too.
// https://support.box.com/hc/en-us/articles/53327356000531
func (s *source) Drives(ctx context.Context) ([]docstore.Drive, error) {
	var me account
	if err := s.get(ctx, "", "/users/me?fields=name,login,status", &me); err != nil {
		return nil, err
	}
	if me.ID == "" {
		return nil, errors.New("Box did not say which account the app has")
	}
	list, err := s.accounts(ctx)
	if err != nil {
		return nil, err
	}
	if !slices.ContainsFunc(list, func(a account) bool { return a.ID == me.ID }) {
		list = append(list, me)
	}
	var out []docstore.Drive
	owners := map[string]bool{}
	for _, a := range list {
		if a.active() && !owners[a.ID] && (len(s.users) == 0 || slices.Contains(s.users, strings.ToLower(a.Login))) {
			owners[a.ID] = true
			out = append(out, docstore.Drive{ID: "user:" + a.ID, Name: "Files of " + a.Login})
		}
	}
	s.mu.Lock()
	s.me, s.owners = me.ID, owners
	s.mu.Unlock()
	return out, nil
}

func (s *source) reads(user string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.owners[user]
}

// what a refusal means.
const (
	broken = iota // the login itself fails
	closed        // the owner is deactivated or gone, so nobody opens their files
	denied        // only this item: not even the owner may open it, or it is not theirs
)

// refused finds out why Box refused a call for a person. A single refusal must never look like
// deleted files, and a lost permission of the app must stop the source.
func (s *source) refused(ctx context.Context, user string, err error) (int, error) {
	if c := appkit.Status(err); c == http.StatusNotFound {
		return denied, nil
	} else if c != http.StatusUnauthorized && c != http.StatusForbidden || user == "" {
		return broken, err
	}
	on, bad := s.alive(ctx, user)
	if bad != nil {
		return broken, bad
	}
	if !on {
		return closed, nil
	}
	var root struct{ ID string }
	if s.get(ctx, user, "/folders/0?fields=id", &root) != nil {
		return broken, err
	}
	return denied, nil
}

func (s *source) alive(ctx context.Context, user string) (bool, error) {
	var a account
	err := s.get(ctx, "", "/users/"+url.PathEscape(user)+"?fields=status", &a)
	if appkit.Status(err) == http.StatusNotFound {
		return false, nil
	}
	return a.active(), err
}
