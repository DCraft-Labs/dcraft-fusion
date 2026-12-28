// Package dropbox reads files and rights of a Dropbox team: its team folders, its shared folders
// and, when asked, the private folders of its members.
//
// Routes, fields, errors and permissions are those of the official description of the API,
// https://github.com/dropbox/dropbox-api-spec (files.stone, sharing.stone, team.stone, team_log.stone).
package dropbox

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"dcraft/platform/internal/connect"
	"dcraft/platform/internal/connect/appkit"
	"dcraft/platform/internal/connect/docread"
	"dcraft/platform/internal/connect/docstore"
)

const schema = "dropbox"

// Dropbox does not publish its limits. It answers 429 and says how long to wait.
var perSecond = 10.0

func init() { connect.RegisterSource("dropbox", open) }

type source struct {
	docstore.Reader
	key, secret, refresh string
	shared, private      bool
	users, folders       []string // whose private folders, and which shared folders; empty means all
	textLimit            int
	fileLimit            int64
	rights               time.Duration // between two readings of the members of a folder

	api, content, login string // addresses, replaced in tests
	box                 *appkit.Client

	log   hub
	vault vault

	mu     sync.Mutex
	admin  string // the team member ID of the administrator who allowed the app
	spaces map[string]*space
	roots  map[string]bool // main folders of the team
	closed map[string]bool // team folders that are archived
}

func open(_ context.Context, s connect.Settings) (connect.Source, error) {
	d, err := newSource(s)
	if err != nil {
		return nil, err // never a nil *source, which would not look like nil
	}
	return docread.With(d, s)
}

func newSource(s connect.Settings) (*source, error) {
	if err := s.Need("app_key", "app_secret", "refresh_token"); err != nil {
		return nil, err
	}
	d := &source{key: s.Str("app_key"), secret: s.Str("app_secret"), refresh: s.Str("refresh_token"),
		users: appkit.Words(strings.ToLower(s.Str("users"))), spaces: map[string]*space{},
		textLimit: appkit.Between(s.Int("max_text_kb", 1000), 1, 3000) << 10, fileLimit: int64(appkit.Between(s.Int("max_file_mb", 25), 1, 100)) << 20,
		rights: time.Duration(appkit.Between(s.Int("rights_minutes", 5), 1, 1440)) * time.Minute,
		api:    "https://api.dropboxapi.com/2/", content: "https://content.dropboxapi.com/2/", login: "https://api.dropboxapi.com/oauth2/token"}
	for _, line := range strings.Split(s.Str("folders"), "\n") { // names may hold commas and spaces
		if line = strings.ToLower(strings.TrimSpace(line)); line != "" {
			d.folders = append(d.folders, line)
		}
	}
	switch s.Str("look_in") {
	case "", "shared folders":
		d.shared = true
	case "private folders":
		d.private = true
	case "both":
		d.shared, d.private = true, true
	default:
		return nil, connect.Fatal(errors.New("choose where to look: shared folders, private folders or both"))
	}
	d.box = appkit.NewClient("Dropbox", perSecond)
	d.box.Busy = func(status int, body []byte) bool { // the text of a document is not ready yet, see export in files.stone
		return status == http.StatusConflict && bytes.Contains(body, []byte(`"retry_error"`))
	}
	// Access tokens live some hours; the refresh token stays until the app is removed.
	// https://github.com/dropbox/dropbox-sdk-python/blob/main/dropbox/dropbox_client.py
	(&appkit.Token{Fetch: func(ctx context.Context) (string, time.Duration, error) {
		got, err := appkit.Grant(ctx, d.box, d.login, url.Values{"grant_type": {"refresh_token"}, "refresh_token": {d.refresh},
			"client_id": {d.key}, "client_secret": {d.secret}}, "", "")
		return got.AccessToken, got.Life(), err
	}}).Use(d.box)
	d.Reader = docstore.Reader{Store: d, Schema: schema, Poll: time.Duration(appkit.Between(s.Int("poll_seconds", 30), 10, 86400)) * time.Second,
		People: docstore.PeopleEvery(s), Sweep: time.Duration(appkit.Between(s.Int("compare_hours", 24), 1, 720)) * time.Hour}
	return d, nil
}

func (s *source) Read(ctx context.Context, f *connect.Feed) error { return s.Reader.Read(ctx, f) }

func (s *source) Close() error { s.box.Close(); return nil }

func (s *source) Discover(context.Context) ([]connect.Table, error) {
	return docstore.Tables(schema), nil
}

// header says for whom a call is. Folders of the team are read as the administrator, a private
// folder as its owner. Paths then begin in the folder itself.
func (s *source) header(sp *space, files bool) http.Header {
	h := http.Header{}
	if sp == nil {
		return h
	}
	s.mu.Lock()
	admin := s.admin
	s.mu.Unlock()
	if sp.owner != "" {
		h.Set("Dropbox-API-Select-User", sp.owner)
	} else {
		h.Set("Dropbox-API-Select-Admin", admin)
	}
	if files {
		root, _ := json.Marshal(map[string]string{".tag": "namespace_id", "namespace_id": sp.id})
		h.Set("Dropbox-API-Path-Root", string(root))
	}
	return h
}

// ask calls a route. Without a space it is a question about the team.
func (s *source) ask(ctx context.Context, sp *space, route string, in, out any) error {
	raw, err := json.Marshal(in) // routes without questions get null, as the official libraries send it
	if err != nil {
		return err
	}
	h := s.header(sp, strings.HasPrefix(route, "files/"))
	h.Set("Content-Type", "application/json")
	_, body, err := s.box.Do(ctx, appkit.Req{Method: http.MethodPost, URL: s.api + route, Header: h, Body: raw})
	if err != nil {
		return err
	}
	return s.box.Decode(body, out)
}

type tag struct {
	Tag string `json:".tag"`
}

// shut says whether an error means that this one folder cannot be opened: it was deleted, or its
// owner was suspended. A fault of the whole login comes back as an error.
func (s *source) shut(ctx context.Context, sp *space, err error) (bool, error) {
	switch appkit.Status(err) {
	case http.StatusConflict, http.StatusUnprocessableEntity: // 422 speaks about the folder in Path-Root, common.stone
		return true, nil
	case http.StatusUnauthorized:
		if sp.owner == "" {
			return false, err
		}
		list, bad := s.members(ctx)
		if bad != nil {
			return false, bad
		}
		for _, m := range list {
			if m.ID == sp.owner && m.active() {
				return false, err
			}
		}
		return true, nil
	}
	return false, err
}

func (s *source) Check(ctx context.Context) error {
	step := func(what string, err error) error {
		if err == nil {
			return nil
		}
		return appkit.Explain(fmt.Errorf("%s: %w", what, err))
	}
	if err := s.whoami(ctx); err != nil {
		return err
	}
	list, err := s.members(ctx)
	if err != nil {
		return step("the members of the team cannot be read (permission members.read)", err)
	}
	for _, mail := range s.users {
		found := false
		for _, m := range list {
			found = found || m.active() && strings.ToLower(m.Email) == mail
		}
		if !found {
			return connect.Fatal(errors.New("some of the chosen people are not active in this team"))
		}
	}
	if _, err := s.groups(ctx); err != nil {
		return step("groups cannot be read (permission groups.read)", err)
	}
	drives, err := s.Drives(ctx)
	if err != nil {
		return step("the folders of the team cannot be read (permissions team_data.member and team_data.content.read)", err)
	}
	if len(drives) == 0 {
		return connect.Fatal(errors.New("no folder of the team was found that fits the choice"))
	}
	// Without the log, a right that was taken away would be seen only minutes later.
	if err := s.log.read(ctx, s); err != nil {
		return step("the activity log of the team cannot be read (permission events.read, and a plan that has it)", err)
	}
	for _, d := range drives {
		sp := s.space(d.ID)
		if _, err := s.latest(ctx, sp); err != nil {
			if shut, err := s.shut(ctx, sp, err); !shut {
				return step("files cannot be listed (permission files.metadata.read)", err)
			}
			continue
		}
		if sp.owner == "" {
			if _, err := s.meta(ctx, sp.id); err != nil && appkit.Status(err) != http.StatusConflict {
				return step("the members of shared folders cannot be read (permission sharing.read)", err)
			}
		}
		return nil
	}
	return connect.Fatal(errors.New("none of the chosen folders can be opened"))
}
