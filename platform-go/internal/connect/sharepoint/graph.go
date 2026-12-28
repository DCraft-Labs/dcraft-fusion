// Package sharepoint reads files and rights from SharePoint and OneDrive with Microsoft Graph.
// https://learn.microsoft.com/en-us/graph/api/driveitem-delta
package sharepoint

import (
	"context"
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
	"dcraft/platform/internal/connect/doctext"
	"dcraft/platform/internal/connect/entra"
)

const (
	schema = "sharepoint"
	// With these the change feed also tells about changed rights. They need Sites.FullControl.All.
	prefer = "deltashowremovedasdeleted, deltatraversepermissiongaps, deltashowsharingchanges, hierarchicalsharing"
)

func init() { connect.RegisterSource("sharepoint", open) }

type site struct {
	ID, WebURL, DisplayName string
	IsPersonalSite          bool
}

type source struct {
	docstore.Reader
	login     *entra.Login
	chosen    []string
	personal  bool
	textLimit int
	fileLimit int64

	graph   *appkit.Client
	tracker entra.Tracker // people and groups; its Base is the address of Graph

	mu    sync.Mutex
	sites map[string]site           // drive to its site
	rest  map[string]*appkit.Client // SharePoint host to its client
	local locals
}

func open(_ context.Context, s connect.Settings) (connect.Source, error) {
	g, err := newSource(s)
	if err != nil {
		return nil, err // never a nil *source, which would not look like nil
	}
	return docread.With(g, s)
}

func newSource(s connect.Settings) (*source, error) {
	login, err := entra.ReadLogin(s)
	if err != nil {
		return nil, err
	}
	g := &source{login: login, chosen: appkit.Words(s.Str("sites")), personal: s.Bool("include_onedrive", false),
		textLimit: appkit.Between(s.Int("max_text_kb", 1000), 1, 3000) << 10, fileLimit: int64(appkit.Between(s.Int("max_file_mb", 25), 1, 100)) << 20,
		sites: map[string]site{}, rest: map[string]*appkit.Client{}}
	g.graph = login.Connect("Microsoft Graph", "https://graph.microsoft.com/.default", 15)
	g.tracker = entra.Tracker{Base: "https://graph.microsoft.com/v1.0",
		Get: func(ctx context.Context, address string, out any) error { return g.link(ctx, address, nil, out) }}
	g.Reader = docstore.Reader{Store: g, Schema: schema, Poll: time.Duration(appkit.Between(s.Int("poll_seconds", 30), 10, 86400)) * time.Second,
		Sweep:  time.Duration(appkit.Between(s.Int("compare_hours", 24), 1, 720)) * time.Hour,
		People: docstore.PeopleEvery(s)}
	return g, nil
}

func (g *source) Read(ctx context.Context, f *connect.Feed) error { return g.Reader.Read(ctx, f) }

func (g *source) Close() error {
	g.graph.Close()
	g.mu.Lock()
	defer g.mu.Unlock()
	for _, c := range g.rest {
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
		return connect.Fatal(errors.New("the sites have no document library that this login may read"))
	}
	if _, err := g.Start(ctx, drives[0]); err != nil {
		return appkit.Explain(fmt.Errorf("%s: %w", drives[0].Name, err))
	}
	var out struct{}
	if err := g.graph.Get(ctx, g.tracker.Base+"/drives/"+url.PathEscape(drives[0].ID)+"/root/permissions", &out); err != nil {
		return appkit.Explain(fmt.Errorf("who may see a file cannot be read: %w", err))
	}
	for _, what := range []string{"users/delta?$select=id", "groups/delta?$select=id,members"} {
		if err := g.graph.Get(ctx, g.tracker.Base+"/"+what, &out); err != nil {
			what, _, _ = strings.Cut(what, "/")
			return appkit.Explain(fmt.Errorf("%s cannot be read: %w", what, err))
		}
	}
	return nil
}

// list reads a Graph collection to its end.
func list[T any](ctx context.Context, g *source, address string, take func([]T) error) error {
	for address != "" {
		var out struct {
			Value []T    `json:"value"`
			Next  string `json:"@odata.nextLink"`
		}
		if err := g.link(ctx, address, nil, &out); err != nil {
			return err
		}
		if err := take(out.Value); err != nil {
			return err
		}
		address = out.Next
	}
	return nil
}

func (g *source) link(ctx context.Context, address string, h http.Header, out any) error {
	return entra.Follow(ctx, g.graph, g.tracker.Base, address, h, out)
}

func (g *source) Drives(ctx context.Context) ([]docstore.Drive, error) {
	var sites []site
	for _, address := range g.chosen {
		u, err := appkit.CheckURL(address)
		if err != nil {
			return nil, connect.Fatal(fmt.Errorf("a site address is wrong: %w", err))
		}
		at := g.tracker.Base + "/sites/" + url.PathEscape(u.Hostname())
		if p := strings.Trim(u.Path, "/"); p != "" {
			at += ":/" + (&url.URL{Path: p}).EscapedPath()
		}
		var one site
		if err := g.graph.Get(ctx, at, &one); err != nil {
			return nil, err
		}
		sites = append(sites, one)
	}
	if len(g.chosen) == 0 {
		err := list(ctx, g, g.tracker.Base+"/sites/getAllSites", func(page []site) error {
			for _, one := range page {
				if g.personal || !one.IsPersonalSite {
					sites = append(sites, one)
				}
			}
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	var out []docstore.Drive
	found := map[string]site{}
	for _, one := range sites {
		err := list(ctx, g, g.tracker.Base+"/sites/"+url.PathEscape(one.ID)+"/drives?$select=id,name", func(page []struct{ ID, Name string }) error {
			for _, d := range page {
				if _, twice := found[d.ID]; !twice {
					out = append(out, docstore.Drive{ID: d.ID, Name: one.DisplayName + " / " + d.Name})
				}
				found[d.ID] = one
			}
			return nil
		})
		if err != nil && appkit.Status(err) != http.StatusNotFound { // a site that was just deleted
			return nil, err
		}
	}
	g.mu.Lock()
	g.sites = found
	g.mu.Unlock()
	return out, nil
}

type entry struct {
	ID, Name, WebURL, ETag                string
	Size                                  int64
	CreatedDateTime, LastModifiedDateTime time.Time
	File                                  *struct{ MIMEType string }
	Shared                                any `json:"@microsoft.graph.sharedChanged"` // there when rights changed
	Folder, Root, Deleted, Malware        *struct{}
	ParentReference                       struct{ ID string }
	LastModifiedBy                        struct {
		User struct{ Email, DisplayName string }
	}
}

func key(drive, id string) string { return drive + "/" + id }

func (e entry) item(drive string) docstore.Item {
	it := docstore.Item{Key: key(drive, e.ID), Drive: drive, ID: e.ID, Name: e.Name, URL: e.WebURL, Version: e.ETag, Size: e.Size,
		Author: e.LastModifiedBy.User.Email, Folder: e.Folder != nil || e.Root != nil, Created: e.CreatedDateTime, Changed: e.LastModifiedDateTime}
	if e.File != nil {
		it.MIME = e.File.MIMEType
	}
	if e.ParentReference.ID != "" {
		it.Parent = key(drive, e.ParentReference.ID)
	}
	if e.Malware != nil {
		it.Extra = true
	}
	return it
}

type delta struct {
	Value []entry `json:"value"`
	Next  string  `json:"@odata.nextLink"`
	Delta string  `json:"@odata.deltaLink"`
}

// delta reads a page. In a feed "changes" leaves out the folders above an item that changed. They
// would look as if they had changed themselves, see docstore.Item.Quiet.
func (g *source) delta(ctx context.Context, address string, changes bool) (delta, error) {
	var out delta
	h := http.Header{"Prefer": {prefer}}
	if changes {
		h.Set("deltaExcludeParent", "true")
	}
	err := g.link(ctx, address, h, &out)
	if appkit.Status(err) == http.StatusGone {
		return out, docstore.ErrExpired
	}
	if err == nil && out.Next == "" && out.Delta == "" {
		err = errors.New("Microsoft Graph did not say where its change feed goes on")
	}
	return out, err
}

func (g *source) root(d docstore.Drive) string {
	return g.tracker.Base + "/drives/" + url.PathEscape(d.ID) + "/root/delta"
}

func (g *source) Start(ctx context.Context, d docstore.Drive) (string, error) {
	out, err := g.delta(ctx, g.root(d)+"?token=latest", false)
	if err == nil && out.Delta == "" {
		err = errors.New("Microsoft Graph gave no place in its change feed")
	}
	return out.Delta, err
}

// List reads the change feed from its beginning, which names everything that exists.
func (g *source) List(ctx context.Context, d docstore.Drive, page string) ([]docstore.Item, string, error) {
	first := page == ""
	if first {
		page = g.root(d)
	}
	out, err := g.delta(ctx, page, false)
	if errors.Is(err, docstore.ErrExpired) && !first {
		return nil, "", docstore.ErrPage
	}
	if err != nil {
		return nil, "", err
	}
	var items []docstore.Item
	for _, e := range out.Value {
		if e.Deleted == nil {
			items = append(items, e.item(d.ID))
		}
	}
	return items, out.Next, nil
}

func (g *source) Changes(ctx context.Context, d docstore.Drive, token string) (docstore.Page, error) {
	out, err := g.delta(ctx, token, true)
	if err != nil {
		return docstore.Page{}, err
	}
	page := docstore.Page{Next: out.Next, More: out.Next != ""}
	if !page.More {
		page.Next = out.Delta
	}
	last := map[string]int{} // "use the last occurrence you see"
	for i, e := range out.Value {
		last[e.ID] = i
	}
	for i, e := range out.Value {
		switch {
		case last[e.ID] != i:
		case e.Deleted != nil:
			page.Gone = append(page.Gone, key(d.ID, e.ID))
		default:
			it := e.item(d.ID)
			it.Quiet = e.Root != nil && e.Shared == nil // it is never moved or renamed
			page.Items = append(page.Items, it)
		}
	}
	return page, nil
}

func (g *source) at(it docstore.Item) string {
	return g.tracker.Base + "/drives/" + url.PathEscape(it.Drive) + "/items/" + url.PathEscape(it.ID)
}

func (g *source) Children(ctx context.Context, folder docstore.Item, page string) ([]docstore.Item, string, error) {
	if page == "" {
		page = g.at(folder) + "/children?$top=200"
	}
	var out delta
	if err := g.link(ctx, page, nil, &out); err != nil {
		return nil, "", err
	}
	items := make([]docstore.Item, len(out.Value))
	for i, e := range out.Value {
		items[i] = e.item(folder.Drive)
	}
	return items, out.Next, nil
}

// Top is the root folder of a library. It has the rights of the library itself.
func (g *source) Top(ctx context.Context, d docstore.Drive) (docstore.Item, error) {
	var e entry
	if err := g.graph.Get(ctx, g.tracker.Base+"/drives/"+url.PathEscape(d.ID)+"/root", &e); err != nil {
		return docstore.Item{}, err
	}
	if e.ID == "" {
		return docstore.Item{}, errors.New("Microsoft did not name the root folder of a library")
	}
	return e.item(d.ID), nil
}

func (g *source) Find(ctx context.Context, d docstore.Drive, k string) (docstore.Item, bool, error) {
	var e entry
	err := g.graph.Get(ctx, g.at(docstore.Item{Drive: d.ID, ID: strings.TrimPrefix(k, d.ID+"/")}), &e)
	if appkit.Status(err) == http.StatusNotFound {
		return docstore.Item{}, false, nil
	}
	return e.item(d.ID), err == nil && e.Deleted == nil, err
}

func (g *source) Text(ctx context.Context, it docstore.Item) (doctext.Result, error) {
	kind := doctext.KindFor(ctx, it.Name, it.MIME)
	if kind == "" {
		return doctext.Unread(it.Name, it.MIME), nil
	}
	if it.Extra != nil {
		return doctext.Result{State: doctext.Failed, Note: "Microsoft reports malware in this file, so it was not opened"}, nil
	}
	if it.Size > g.fileLimit {
		return doctext.Result{}, appkit.ErrTooLarge
	}
	res, body, err := g.graph.Do(ctx, appkit.Req{Method: http.MethodGet, URL: g.at(it) + "/content", Limit: g.fileLimit, Redirects: true})
	if err == nil && res.StatusCode >= 300 {
		// The answer leads to an address that carries its own right to read, so our token stays here.
		to, bad := res.Location()
		if bad != nil {
			return doctext.Result{}, errors.New("Microsoft Graph gave no address for the content")
		}
		if _, bad := appkit.CheckURL(to.String()); bad != nil {
			return doctext.Result{}, fmt.Errorf("the address for the content: %w", bad)
		}
		_, body, err = g.graph.Do(ctx, appkit.Req{Method: http.MethodGet, URL: to.String(), Limit: g.fileLimit, Plain: true})
	}
	if err != nil {
		return doctext.Result{}, err
	}
	return doctext.Extract(ctx, kind, body, g.textLimit), nil
}
