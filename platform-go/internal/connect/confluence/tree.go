package confluence

import (
	"context"
	"errors"
	"fmt"
	"hash/fnv"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"dcraft/platform/internal/connect/appkit"
	"dcraft/platform/internal/connect/docstore"
)

// Kinds of content, and the part of the address for each. Pages and blog posts are copied. The
// others only matter because a page below them inherits their restrictions.
var plural = map[string]string{"page": "pages", "blogpost": "blogposts", "folder": "folders", "whiteboard": "whiteboards", "database": "databases",
	"embed": "embeds", "attachment": "attachments"}

// node is a page, a blog post, something else that pages can be below of, or an attachment.
type node struct {
	id, kind, space, parent, parentKind string
	title, url, mime, version, author   string
	size                                int64
	created, changed                    time.Time

	listed  bool    // it is copied: a current page or blog post, or an attachment of one
	round   int     // the comparison that saw it last
	early   bool    // it was there before the first load, which will bring it
	offered string  // the mark of the content that docstore was told about
	lim     *limits // its own restrictions. nil: not known yet
	asked   time.Time
	stale   bool   // the page was edited since, so ask again
	mark    string // what the search said about its restrictions last
}

// remark is a comment. Its text becomes part of the page.
type remark struct {
	page, parent, version, kind string
	round                       int
}

// store is what one Read knows. It is docstore.Store.
type store struct {
	*source
	ready chan struct{} // closed once the whole tree was read

	mu      sync.Mutex
	spaces  map[string]space
	drives  map[string]bool // the spaces that docstore knows
	nodes   map[string]*node
	below   map[string]map[string]bool // node to what is directly below it, attachments included
	remarks map[string]*remark
	on      map[string]map[string]bool // page to its comments
	doors   map[string]*door           // space to who may see it
	out     map[string]*news           // space to what docstore has to be told
	sets    map[string][][]string      // see direct
	lists   map[string][]string        // what direct answered before
	round   int
	started bool
	loading bool
	rights  bool // somebody copies who may see what
	saved   saved
	staged  map[string]string // content that was read since the last save, with its mark
	watched time.Time         // nothing on pages that happened before is unknown
	guarded time.Time         // the same for who may see a space
	whole   bool              // the tree was read once

	// Of the audit log. Only listen uses them.
	noLog     bool
	workspace string
	actions   []string
	events    map[string]time.Time

	bodies struct {
		sync.Mutex
		ids  []string // the pages that docstore works on now
		text map[string]written
	}
}

// news is what changed in a space since docstore asked last.
type news struct{ items, roots, gone map[string]bool }

func newStore(g *source) *store {
	return &store{source: g, ready: make(chan struct{}), spaces: map[string]space{}, drives: map[string]bool{}, nodes: map[string]*node{},
		below: map[string]map[string]bool{}, remarks: map[string]*remark{}, on: map[string]map[string]bool{}, doors: map[string]*door{},
		out: map[string]*news{}, sets: map[string][][]string{}, lists: map[string][]string{}, rights: true, staged: map[string]string{}, events: map[string]time.Time{}}
}

func (s *store) wait(ctx context.Context) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-s.ready:
		return nil
	}
}

func add(m map[string]map[string]bool, k, v string) {
	if m[k] == nil {
		m[k] = map[string]bool{}
	}
	m[k][v] = true
}

// content is what v2 says about a page, a blog post, a folder, an attachment or a comment.
type content struct {
	ID, Status, Title, SpaceID, ParentID, ParentType string
	PageID, BlogPostID, ParentCommentID, AuthorID    string
	MediaType, WebUILink, DownloadLink               string
	FileSize                                         int64
	CreatedAt                                        time.Time
	Version                                          struct {
		Number    int
		CreatedAt time.Time
		AuthorID  string
	}
	Body  struct{ Storage *struct{ Value *string } }
	Links struct{ WebUI string } `json:"_links"`
}

func (c content) node(kind, site string) *node {
	n := &node{id: c.ID, kind: kind, space: c.SpaceID, parent: c.ParentID, parentKind: c.ParentType, title: c.Title, mime: "confluence/" + kind,
		version: strconv.Itoa(c.Version.Number), author: c.Version.AuthorID, size: c.FileSize, created: c.CreatedAt, changed: c.Version.CreatedAt}
	at := c.Links.WebUI
	if kind == "attachment" {
		n.mime, at = c.MediaType, c.WebUILink
		if n.parent, n.parentKind = c.PageID, "page"; n.parent == "" {
			n.parent, n.parentKind = c.BlogPostID, "blogpost"
		}
	}
	if strings.HasPrefix(at, "/") {
		n.url = "https://" + site + "/wiki" + at
	}
	return n
}

func stamp(version string, changed time.Time) string {
	return version + "." + strconv.FormatInt(changed.UnixMilli(), 36)
}

// note is the mark of the content of a node: its version and its comments. The caller holds the lock.
func (s *store) note(n *node) string { return s.marked(n.id, stamp(n.version, n.changed)) }

// marked adds the comments of a page to the mark of what is written on it. The caller holds the lock.
func (s *store) marked(page, out string) string {
	if len(s.on[page]) == 0 {
		return out
	}
	ids := make([]string, 0, len(s.on[page]))
	for id := range s.on[page] {
		ids = append(ids, id+":"+s.remarks[id].version)
	}
	slices.Sort(ids)
	h := fnv.New64a()
	_, _ = h.Write([]byte(strings.Join(ids, " ")))
	return out + "." + strconv.FormatUint(h.Sum64(), 36)
}

// tell notes that docstore has to hear about something. The caller holds the lock.
func (s *store) tell(space, what, id string) {
	if !s.started || !s.drives[space] { // the load, or the first comparison of a new space, brings it
		return
	}
	if s.out[space] == nil {
		s.out[space] = &news{items: map[string]bool{}, roots: map[string]bool{}, gone: map[string]bool{}}
	}
	o := s.out[space]
	switch what {
	case "item":
		o.items[id] = true
		delete(o.gone, id)
	case "root":
		o.roots[id] = true
	case "gone":
		o.gone[id] = true
		delete(o.items, id)
	}
}

// offer tells docstore about content that was not sent in this form. The caller holds the lock.
func (s *store) offer(n *node) {
	need, have := s.note(n), s.staged[n.id]
	if have == "" {
		have = s.saved.Read.Get(n.id)
	}
	if !n.listed || need == have || need == n.offered || s.loading && n.early && have == "" || !s.drives[n.space] || !s.started {
		return
	}
	n.offered = need
	s.tell(n.space, "item", n.id)
}

// see takes in what Confluence says about a node. It returns whether that is new. The caller
// holds the lock.
func (s *store) see(n *node) bool {
	old := s.nodes[n.id]
	n.round, n.early = s.round, !s.started
	if n.kind == "attachment" {
		home := s.nodes[n.parent]
		if home == nil || !home.listed { // not of a chosen space, or of something that is not copied
			return true
		}
		n.space, n.listed = home.space, true
	}
	fresh := old == nil
	if old == nil {
		n.lim = known(s.saved.Limits.Get(n.id))
		if n.lim != nil && n.listed && s.saved.Read.Get(n.id) != s.note(n) {
			n.stale = true
		}
	} else {
		if old.listed == n.listed && old.version == n.version && old.changed.Equal(n.changed) {
			n.stale = old.stale
		} else {
			fresh, n.stale = true, true
		}
		n.offered, n.early, n.lim, n.asked, n.mark = old.offered, old.early, old.lim, old.asked, old.mark
		if old.parent != n.parent {
			delete(s.below[old.parent], n.id)
		}
	}
	s.nodes[n.id] = n
	if n.parent != "" {
		add(s.below, n.parent, n.id)
	}
	if old != nil && (old.space != n.space || old.parent != n.parent) { // moved, with everything below
		fresh = true
		if old.space != n.space && old.listed {
			s.tell(old.space, "gone", n.id)
			n.offered = ""
			for id := range s.below[n.id] {
				if a := s.nodes[id]; a != nil && a.kind == "attachment" {
					s.tell(a.space, "gone", id)
					a.space, a.offered = n.space, ""
					s.tell(a.space, "item", id)
				}
			}
			s.tell(n.space, "item", n.id)
		}
		s.tell(n.space, "root", n.id)
	}
	s.offer(n)
	return fresh
}

// forget removes a node that is gone, archived or hidden from us. The caller holds the lock.
func (s *store) forget(n *node) {
	if s.nodes[n.id] != n {
		return
	}
	for id := range s.below[n.id] {
		if a := s.nodes[id]; a != nil && a.kind == "attachment" {
			s.forget(a)
		}
	}
	if n.listed {
		s.tell(n.space, "gone", n.id)
	}
	for id := range s.on[n.id] {
		delete(s.remarks, id)
	}
	delete(s.on, n.id)
	delete(s.nodes, n.id)
	if delete(s.below[n.parent], n.id); len(s.below[n.parent]) == 0 {
		delete(s.below, n.parent)
	}
	delete(s.staged, n.id)
	s.saved.Read.Remove(n.id)
	s.saved.Limits.Remove(n.id)
}

// fetch asks for one node. It returns nil when it does not exist for us.
func (s *store) fetch(ctx context.Context, kind, id string, body bool) (*node, *content, error) {
	if plural[kind] == "" || strings.Trim(strings.TrimPrefix(id, "att"), "0123456789") != "" {
		return nil, nil, nil
	}
	at := s.v2(plural[kind] + "/" + id)
	if body {
		at += "?body-format=storage"
	}
	var c content
	err := s.c.Get(ctx, at, &c)
	if st := appkit.Status(err); st == http.StatusNotFound || st == http.StatusForbidden {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, err
	}
	if c.ID != id {
		return nil, nil, errors.New("Confluence gave something else than was asked for")
	}
	return c.node(kind, s.site), &c, nil
}

// copied says whether an answer is a page, post or attachment that belongs into the copy.
func (s *store) copied(c *content, n *node) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if n.kind == "attachment" {
		home := s.nodes[n.parent]
		return c.Status == "current" && home != nil && home.listed
	}
	_, chosen := s.spaces[n.space]
	return c.Status == "current" && chosen && (n.kind == "page" || n.kind == "blogpost")
}

// parents makes sure that everything above a node is known, with its restrictions.
// Something above that we may not open stays in the tree and hides all that is below it.
func (s *store) parents(ctx context.Context, id string) error {
	for range deepest {
		s.mu.Lock()
		n := s.nodes[id]
		if n == nil {
			s.mu.Unlock()
			return nil
		}
		look := n.kind != "attachment" && (n.lim == nil || n.stale)
		up, kind := n.parent, n.parentKind
		missing := up != "" && s.nodes[up] == nil
		s.mu.Unlock()
		if look {
			if err := s.readLimits(ctx, n.kind, id); err != nil {
				return err
			}
		}
		if missing {
			if err := s.holder(ctx, kind, up); err != nil {
				return err
			}
		}
		if up == "" {
			return nil
		}
		id = up
	}
	return nil // access hides what is deeper than that
}

const deepest = 200 // levels of a tree. More is a circle

// holder reads a folder, whiteboard, archived page or the like that holds pages.
func (s *store) holder(ctx context.Context, kind, id string) error {
	n, _, err := s.fetch(ctx, kind, id, false)
	if err != nil {
		return fmt.Errorf("what is above a page: %w", err)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if old := s.nodes[id]; old != nil && old.listed {
		return nil
	}
	if n == nil {
		n = &node{id: id, kind: kind}
		s.see(n)
		s.learn(id, &limits{why: "something above this page cannot be opened by the login, so who may see it is not known"}, time.Now())
		return nil
	}
	s.see(n)
	if n.lim != nil && n.lim.why != "" {
		n.stale = true // it can be opened again
	}
	return nil
}

func (n *node) item(space string) docstore.Item {
	return docstore.Item{Key: n.id, Drive: space, ID: n.id, Parent: n.parent, Name: n.title, MIME: n.mime, URL: n.url, Version: n.version,
		Author: n.author, Size: n.size, Created: n.created, Changed: n.changed}
}
