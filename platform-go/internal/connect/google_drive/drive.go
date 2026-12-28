// Package google_drive reads files and rights from Google Drive with its change feed.
// https://developers.google.com/workspace/drive/api/guides/about-changes
package google_drive

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"dcraft/platform/internal/connect"
	"dcraft/platform/internal/connect/appkit"
	"dcraft/platform/internal/connect/docread"
	"dcraft/platform/internal/connect/docstore"
	"dcraft/platform/internal/connect/doctext"
)

const (
	schema         = "google_drive"
	scopeDrive     = "https://www.googleapis.com/auth/drive.readonly"
	scopeDirectory = "https://www.googleapis.com/auth/admin.directory.user.readonly https://www.googleapis.com/auth/admin.directory.group.readonly"
	fileFields     = "id,name,mimeType,parents,trashed,ownedByMe,driveId,size,version,webViewLink,createdTime,modifiedTime," +
		"lastModifyingUser(emailAddress),permissions(" + rightFields + ")"
	rightFields = "id,type,role,emailAddress,domain,allowFileDiscovery,deleted,view,expirationTime"
	folderMIME  = "application/vnd.google-apps.folder"
)

func init() { connect.RegisterSource("google_drive", open) }

type source struct {
	docstore.Reader
	key       serviceKey
	actAs     string
	admin     string // for the directory
	users     []string
	chosen    []string // shared drives; empty means all
	shared    bool
	own       bool
	textLimit int
	fileLimit int64

	drive, directory, token string // addresses, replaced in tests

	perRound int // groups whose members are read in one reading of the directory

	mu      sync.Mutex
	clients map[string]*appkit.Client
	crowd   map[string]*known // group to its members, used only by People
	since   time.Time
}

func open(_ context.Context, s connect.Settings) (connect.Source, error) {
	g, err := newSource(s)
	if err != nil {
		return nil, err // never a nil *source, which would not look like nil
	}
	return docread.With(g, s)
}

func newSource(s connect.Settings) (*source, error) {
	if err := s.Need("service_account"); err != nil {
		return nil, err
	}
	g := &source{actAs: strings.ToLower(s.Str("act_as")), admin: strings.ToLower(s.Str("directory_admin")),
		users: appkit.Words(strings.ToLower(s.Str("users"))), chosen: appkit.Words(s.Str("drive_ids")),
		textLimit: appkit.Between(s.Int("max_text_kb", 1000), 1, 3000) << 10, fileLimit: int64(appkit.Between(s.Int("max_file_mb", 25), 1, 100)) << 20,
		drive: "https://www.googleapis.com/drive/v3", directory: "https://admin.googleapis.com/admin/directory/v1",
		token: "https://oauth2.googleapis.com/token", clients: map[string]*appkit.Client{}, perRound: groupsPerRound}
	switch s.Str("look_in") {
	case "", "shared drives":
		g.shared = true
	case "files of the account":
		g.own = true
	case "both":
		g.shared, g.own = true, true
	default:
		return nil, connect.Fatal(errors.New("look_in has an unknown value"))
	}
	if json.Unmarshal([]byte(s.Str("service_account")), &g.key) != nil || g.key.Email == "" || g.key.PrivateKey == "" {
		return nil, connect.Fatal(errors.New("the service account key is not the JSON file that Google gives"))
	}
	if _, err := appkit.PrivateKey(g.key.PrivateKey); err != nil {
		return nil, err
	}
	g.Reader = docstore.Reader{Store: g, Schema: schema, Poll: time.Duration(appkit.Between(s.Int("poll_seconds", 30), 10, 86400)) * time.Second,
		Sweep:  time.Duration(appkit.Between(s.Int("compare_hours", 24), 1, 720)) * time.Hour,
		People: docstore.PeopleEvery(s)}
	return g, nil
}

func (g *source) Read(ctx context.Context, f *connect.Feed) error { return g.Reader.Read(ctx, f) }

func (g *source) Close() error {
	g.mu.Lock()
	defer g.mu.Unlock()
	for _, c := range g.clients {
		c.Close()
	}
	return nil
}

func (g *source) Discover(context.Context) ([]connect.Table, error) {
	return docstore.Tables(schema), nil
}

func (g *source) Check(ctx context.Context) error {
	drives, err := g.Drives(ctx)
	if err != nil {
		return appkit.Explain(err)
	}
	if len(drives) == 0 {
		return connect.Fatal(errors.New("this login sees no shared drive. Add it to the drives, or choose the files of the account"))
	}
	for _, d := range drives {
		if _, _, err := g.List(ctx, d, ""); err != nil {
			return appkit.Explain(fmt.Errorf("%s: %w", d.Name, err))
		}
	}
	if g.admin == "" {
		return nil // Read says so if the table principals is chosen
	}
	var out struct{}
	if err := g.client(g.admin, true).Get(ctx, g.directory+"/groups?customer=my_customer&maxResults=1", &out); err != nil {
		return appkit.Explain(fmt.Errorf("people and groups cannot be read as this administrator: %w", err))
	}
	return nil
}

type serviceKey struct {
	Email      string `json:"client_email"`
	PrivateKey string `json:"private_key"`
	KeyID      string `json:"private_key_id"`
}

// client signs in as the service account, or as a person it may act for.
func (g *source) client(person string, directory bool) *appkit.Client {
	g.mu.Lock()
	defer g.mu.Unlock()
	name := person + strconv.FormatBool(directory)
	if c := g.clients[name]; c != nil {
		return c
	}
	pace := 20.0
	if directory {
		pace = 30 // of the 40 that Google allows
	}
	c := appkit.NewClient("Google", pace)
	c.Busy = func(status int, body []byte) bool {
		if status != http.StatusForbidden {
			return false
		}
		for _, reason := range []string{"rateLimitExceeded", "userRateLimitExceeded", "dailyLimitExceeded", "quotaExceeded", "RATE_LIMIT_EXCEEDED"} {
			if strings.Contains(string(body), `"`+reason+`"`) {
				return true
			}
		}
		return false
	}
	scope := scopeDrive
	if directory {
		scope = scopeDirectory
	}
	(&appkit.Token{Fetch: func(ctx context.Context) (string, time.Duration, error) {
		key, err := appkit.PrivateKey(g.key.PrivateKey)
		if err != nil {
			return "", 0, err
		}
		now := time.Now()
		claims := map[string]any{"iss": g.key.Email, "scope": scope, "aud": g.token, "iat": now.Unix(), "exp": now.Add(time.Hour).Unix()}
		if person != "" {
			claims["sub"] = person
		}
		jwt, err := appkit.SignedJWT(key, "RS256", map[string]any{"kid": g.key.KeyID}, claims)
		if err != nil {
			return "", 0, err
		}
		got, err := appkit.Grant(ctx, c, g.token, url.Values{"grant_type": {"urn:ietf:params:oauth:grant-type:jwt-bearer"}, "assertion": {jwt}}, "", "")
		return got.AccessToken, got.Life(), err
	}}).Use(c)
	g.clients[name] = c
	return c
}

// Drives have IDs that say what they are: "shared:<id>", "user:<address>" or "own".
func (g *source) Drives(ctx context.Context) ([]docstore.Drive, error) {
	var out []docstore.Drive
	if g.shared {
		wanted := map[string]bool{}
		for _, id := range g.chosen {
			wanted[id] = true
		}
		for page := ""; ; {
			var in struct {
				Next   string `json:"nextPageToken"`
				Drives []struct{ ID, Name string }
			}
			q := url.Values{"pageSize": {"100"}, "fields": {"nextPageToken,drives(id,name)"}}
			if page != "" {
				q.Set("pageToken", page)
			}
			if err := g.client(g.actAs, false).Get(ctx, g.drive+"/drives?"+q.Encode(), &in); err != nil {
				return nil, err
			}
			for _, d := range in.Drives {
				if len(wanted) == 0 || wanted[d.ID] {
					out = append(out, docstore.Drive{ID: "shared:" + d.ID, Name: d.Name})
				}
			}
			if page = in.Next; page == "" {
				break
			}
		}
	}
	if g.own {
		out = append(out, docstore.Drive{ID: "own", Name: "Files of the account"})
	}
	for _, u := range g.users {
		out = append(out, docstore.Drive{ID: "user:" + u, Name: "My Drive of " + u})
	}
	return out, nil
}

// where returns the login and the parameters for a drive.
func (g *source) where(d string) (*appkit.Client, url.Values) {
	q := url.Values{"supportsAllDrives": {"true"}}
	kind, id, _ := strings.Cut(d, ":")
	switch kind {
	case "shared":
		q.Set("includeItemsFromAllDrives", "true")
		q.Set("driveId", id)
		return g.client(g.actAs, false), q
	case "user":
		return g.client(id, false), q
	}
	return g.client(g.actAs, false), q
}

func (g *source) Start(ctx context.Context, d docstore.Drive) (string, error) {
	c, q := g.where(d.ID)
	q.Del("includeItemsFromAllDrives")
	var out struct {
		Token string `json:"startPageToken"`
	}
	if err := c.Get(ctx, g.drive+"/changes/startPageToken?"+q.Encode(), &out); err != nil {
		return "", err
	}
	if out.Token == "" {
		return "", errors.New("Google gave no place in its change feed")
	}
	return out.Token, nil
}

type file struct {
	ID, Name, MIMEType       string
	Parents                  []string
	Trashed, OwnedByMe       bool
	DriveID                  string
	Size, Version            json.Number
	WebViewLink              string
	CreatedTime, ChangedTime time.Time
	LastModifyingUser        struct{ EmailAddress string }
	Permissions              []right
}

// UnmarshalJSON takes modifiedTime, which has another name here.
func (f *file) UnmarshalJSON(raw []byte) error {
	type plain file
	in := struct {
		*plain
		ModifiedTime time.Time
	}{plain: (*plain)(f)}
	err := json.Unmarshal(raw, &in)
	f.ChangedTime = in.ModifiedTime
	return err
}

func (f *file) item(drive string) docstore.Item {
	size, _ := f.Size.Int64()
	it := docstore.Item{Key: f.ID, Drive: drive, ID: f.ID, Name: f.Name, MIME: f.MIMEType, URL: f.WebViewLink, Version: f.Version.String(),
		Author: f.LastModifyingUser.EmailAddress, Folder: f.MIMEType == folderMIME, Trashed: f.Trashed, Size: size,
		Created: f.CreatedTime, Changed: f.ChangedTime, Extra: f.Permissions}
	if len(f.Parents) > 0 {
		it.Parent = f.Parents[0]
	}
	return it
}

// belongs says whether a file is part of a drive: of a person only the files they own, so that
// a file that several people see is copied once.
func (f *file) belongs(drive string) bool {
	kind, id, _ := strings.Cut(drive, ":")
	switch kind {
	case "shared":
		return f.DriveID == id
	case "user":
		return f.OwnedByMe && f.DriveID == ""
	}
	return f.DriveID == ""
}

func (g *source) files(ctx context.Context, drive, query, page string) ([]docstore.Item, string, error) {
	c, q := g.where(drive)
	if q.Get("driveId") != "" {
		q.Set("corpora", "drive")
	} else {
		q.Set("corpora", "user")
	}
	if strings.HasPrefix(drive, "user:") {
		query += " and 'me' in owners"
	}
	q.Set("q", query)
	q.Set("pageSize", "200")
	q.Set("fields", "nextPageToken,incompleteSearch,files("+fileFields+")")
	if page != "" {
		q.Set("pageToken", page)
	}
	var out struct {
		Next       string `json:"nextPageToken"`
		Incomplete bool   `json:"incompleteSearch"`
		Files      []file
	}
	err := c.Get(ctx, g.drive+"/files?"+q.Encode(), &out)
	if page != "" && appkit.Status(err) == http.StatusBadRequest {
		return nil, "", docstore.ErrPage // page tokens are valid for some hours
	}
	if err != nil {
		return nil, "", err
	}
	if out.Incomplete {
		return nil, "", errors.New("Google could not list all files. This is tried again")
	}
	items := make([]docstore.Item, 0, len(out.Files))
	for _, f := range out.Files {
		if f.belongs(drive) {
			items = append(items, f.item(drive))
		}
	}
	return items, out.Next, nil
}

func (g *source) List(ctx context.Context, d docstore.Drive, page string) ([]docstore.Item, string, error) {
	return g.files(ctx, d.ID, "trashed = false", page)
}

func (g *source) Children(ctx context.Context, folder docstore.Item, page string) ([]docstore.Item, string, error) {
	id := strings.NewReplacer(`\`, `\\`, `'`, `\'`).Replace(folder.ID)
	items, next, err := g.files(ctx, folder.Drive, "'"+id+"' in parents", page)
	if errors.Is(err, docstore.ErrPage) {
		err = errors.New("Google lost the place in a folder listing. This is tried again")
	}
	return items, next, err
}

func (g *source) Changes(ctx context.Context, d docstore.Drive, token string) (docstore.Page, error) {
	c, q := g.where(d.ID)
	q.Set("pageToken", token)
	q.Set("pageSize", "200")
	q.Set("includeRemoved", "true")
	q.Set("fields", "nextPageToken,newStartPageToken,changes(changeType,removed,fileId,file("+fileFields+"))")
	var out struct {
		Next    string `json:"nextPageToken"`
		Start   string `json:"newStartPageToken"`
		Changes []struct {
			ChangeType string
			Removed    bool
			FileID     string
			File       *file
		}
	}
	err := c.Get(ctx, g.drive+"/changes?"+q.Encode(), &out)
	if appkit.Status(err) == http.StatusGone {
		return docstore.Page{}, docstore.ErrExpired
	}
	if err != nil {
		return docstore.Page{}, err
	}
	page := docstore.Page{Next: out.Next, More: out.Next != ""}
	if !page.More {
		page.Next = out.Start
	}
	if page.Next == "" {
		return page, errors.New("Google did not say where its change feed goes on")
	}
	last := map[string]int{} // a file can be mentioned twice: only the last one counts
	for i, one := range out.Changes {
		last[one.FileID] = i
	}
	for i, one := range out.Changes {
		if one.ChangeType == "drive" || one.FileID == "" || last[one.FileID] != i {
			continue
		}
		if one.Removed || one.File == nil || !one.File.belongs(d.ID) {
			page.Gone = append(page.Gone, one.FileID)
		} else {
			page.Items = append(page.Items, one.File.item(d.ID))
		}
	}
	return page, nil
}

// Top stands for a shared drive: its members may see everything in it. A personal drive has none.
// https://developers.google.com/workspace/drive/api/reference/rest/v3/permissions/list
func (g *source) Top(_ context.Context, d docstore.Drive) (docstore.Item, error) {
	kind, id, _ := strings.Cut(d.ID, ":")
	if kind != "shared" {
		return docstore.Item{}, nil
	}
	return docstore.Item{Key: id, ID: id, Drive: d.ID, Folder: true}, nil
}

func (g *source) Find(ctx context.Context, d docstore.Drive, key string) (docstore.Item, bool, error) {
	c, _ := g.where(d.ID)
	var f file
	err := c.Get(ctx, g.drive+"/files/"+url.PathEscape(key)+"?supportsAllDrives=true&fields="+url.QueryEscape(fileFields), &f)
	if appkit.Status(err) == http.StatusNotFound {
		return docstore.Item{}, false, nil
	}
	if err != nil {
		return docstore.Item{}, false, err
	}
	return f.item(d.ID), f.belongs(d.ID), nil
}

func (g *source) Text(ctx context.Context, it docstore.Item) (doctext.Result, error) {
	c, _ := g.where(it.Drive)
	base, kind := g.drive+"/files/"+url.PathEscape(it.ID), ""
	switch {
	case it.MIME == "application/vnd.google-apps.document" || it.MIME == "application/vnd.google-apps.presentation":
		base, kind = base+"/export?mimeType=text%2Fplain", "text"
	case it.MIME == "application/vnd.google-apps.spreadsheet": // as a workbook: the text form has the first sheet only
		base, kind = base+"/export?mimeType="+url.QueryEscape("application/vnd.openxmlformats-officedocument.spreadsheetml.sheet"), "xlsx"
	default:
		if strings.HasPrefix(it.MIME, "application/vnd.google-apps.") {
			return doctext.Result{State: doctext.Unsupported, Note: "Google gives no text for this kind of file"}, nil
		}
		if kind = doctext.KindFor(ctx, it.Name, it.MIME); kind == "" {
			return doctext.Unread(it.Name, it.MIME), nil
		}
		if it.Size > g.fileLimit {
			return doctext.Result{}, appkit.ErrTooLarge
		}
		base += "?alt=media&supportsAllDrives=true"
	}
	_, body, err := c.Do(ctx, appkit.Req{Method: http.MethodGet, URL: base, Limit: g.fileLimit})
	if appkit.Code(err) == "exportSizeLimitExceeded" {
		return doctext.Result{State: doctext.TooLarge, Note: "Google does not export files of this size"}, nil
	}
	if err != nil {
		return doctext.Result{}, err
	}
	return doctext.Extract(ctx, kind, body, g.textLimit), nil
}
