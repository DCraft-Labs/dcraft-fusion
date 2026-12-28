package confluence

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"dcraft/platform/internal/connect/appkit"
	"dcraft/platform/internal/connect/docstore"
	"dcraft/platform/internal/connect/doctext"
)

// The spaces are docstore's drives. Pages, blog posts and attachments are its files.

func (s *store) Drives(ctx context.Context) ([]docstore.Drive, error) {
	found, err := s.source.spaces(ctx)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.drives = map[string]bool{}
	out := make([]docstore.Drive, 0, len(found))
	for id, sp := range found {
		s.drives[id] = true
		out = append(out, docstore.Drive{ID: id, Name: sp.Name})
	}
	for id := range s.out {
		if !s.drives[id] { // docstore removes all of it
			delete(s.out, id)
		}
	}
	return out, nil
}

// Start gives no place: what docstore has to hear is kept here, and compared again after a start.
func (s *store) Start(context.Context, docstore.Drive) (string, error) { return "compared", nil }

func (s *store) List(ctx context.Context, d docstore.Drive, page string) ([]docstore.Item, string, error) {
	if err := s.wait(ctx); err != nil {
		return nil, "", err
	}
	s.mu.Lock()
	var ids []string
	for id, n := range s.nodes {
		if n.listed && n.space == d.ID && id > page {
			ids = append(ids, id)
		}
	}
	slices.Sort(ids)
	next := ""
	if len(ids) > 200 {
		ids = ids[:200]
		next = ids[199]
	}
	items := make([]docstore.Item, len(ids))
	for i, id := range ids {
		items[i] = s.nodes[id].item(d.ID)
	}
	s.mu.Unlock()
	s.bodies.Lock()
	s.bodies.ids, s.bodies.text = ids, map[string]written{}
	s.bodies.Unlock()
	return items, next, nil
}

func (s *store) Changes(ctx context.Context, d docstore.Drive, token string) (docstore.Page, error) {
	p := docstore.Page{Next: token}
	if err := s.wait(ctx); err != nil {
		return p, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	o := s.out[d.ID]
	if o == nil {
		return p, nil
	}
	delete(s.out, d.ID)
	for id := range o.items {
		if n := s.nodes[id]; n != nil && n.listed && n.space == d.ID {
			p.Items = append(p.Items, n.item(d.ID))
		}
	}
	for id := range o.roots {
		p.Items = append(p.Items, folder(id, d.ID))
	}
	for id := range o.gone {
		p.Gone = append(p.Gone, id)
	}
	return p, nil
}

// folder stands for a node and all that is below it, when all of it needs new rows. "space" is
// the whole space.
func folder(id, space string) docstore.Item {
	return docstore.Item{Key: "below/" + id, ID: id, Drive: space, Folder: true}
}

const wholeSpace = "space"

// Children gives everything below at once, from memory.
func (s *store) Children(_ context.Context, in docstore.Item, page string) ([]docstore.Item, string, error) {
	const most = 500
	s.mu.Lock()
	defer s.mu.Unlock()
	var ids []string
	take := func(id string) {
		if n := s.nodes[id]; n != nil && n.listed && n.space == in.Drive && id > page {
			ids = append(ids, id)
		}
	}
	if in.ID == wholeSpace {
		for id := range s.nodes {
			take(id)
		}
	} else {
		done := map[string]bool{in.ID: true}
		for open := []string{in.ID}; len(open) > 0; {
			id := open[len(open)-1]
			open = open[:len(open)-1]
			take(id)
			for next := range s.below[id] {
				if !done[next] {
					done[next] = true
					open = append(open, next)
				}
			}
		}
	}
	slices.Sort(ids)
	next := ""
	if len(ids) > most {
		ids = ids[:most]
		next = ids[most-1]
	}
	out := make([]docstore.Item, len(ids))
	for i, id := range ids {
		out[i] = s.nodes[id].item(in.Drive)
	}
	return out, next, nil
}

// Find asks for one page or attachment. A page brings its text along.
func (s *store) Find(ctx context.Context, d docstore.Drive, key string) (docstore.Item, bool, error) {
	if err := s.wait(ctx); err != nil {
		return docstore.Item{}, false, err
	}
	kinds := []string{"page", "blogpost"}
	s.mu.Lock()
	if n := s.nodes[key]; n != nil {
		kinds = []string{n.kind}
	} else if strings.HasPrefix(key, "att") {
		kinds = []string{"attachment"}
	}
	s.mu.Unlock()
	for _, kind := range kinds {
		n, c, err := s.fetch(ctx, kind, key, kind != "attachment")
		if err != nil {
			return docstore.Item{}, false, err
		}
		if n == nil {
			continue
		}
		if !s.copied(c, n) {
			break
		}
		s.mu.Lock()
		n.listed = true
		s.see(n)
		space := n.space
		it := n.item(space)
		s.mu.Unlock()
		if c.Body.Storage != nil && c.Body.Storage.Value != nil {
			it.Extra = *c.Body.Storage.Value
		}
		return it, space == d.ID, nil
	}
	// To a login that no longer works, everything that is not public looks deleted.
	if err := s.signedIn(ctx); err != nil {
		return docstore.Item{}, false, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if n := s.nodes[key]; n != nil && n.listed {
		s.forget(n)
	}
	return docstore.Item{}, false, nil
}

func (s *store) Text(ctx context.Context, it docstore.Item) (doctext.Result, error) {
	s.mu.Lock()
	kind, remarks := "", 0
	if n := s.nodes[it.ID]; n != nil {
		// The mark is that of the version that is read here. A newer one may be known already.
		kind, remarks, s.staged[it.ID] = n.kind, len(s.on[it.ID]), s.marked(it.ID, stamp(it.Version, it.Changed))
	}
	s.mu.Unlock()
	switch kind {
	case "attachment":
		return s.attached(ctx, it)
	case "page", "blogpost":
	default:
		return doctext.Result{State: doctext.Failed, Note: "this page is gone"}, nil
	}
	body, ok := it.Extra.(string)
	if !ok {
		var err error
		var version string
		if body, version, err = s.body(ctx, kind, it.ID); errors.Is(err, errNoBody) {
			return doctext.Result{State: doctext.Failed, Note: "Confluence gave this page without its content"}, nil
		} else if err != nil {
			return doctext.Result{}, err
		}
		s.mu.Lock()
		s.staged[it.ID] = s.marked(it.ID, version)
		s.mu.Unlock()
	}
	text := readable(ctx, body, s.textLimit)
	if remarks > 0 && s.comments {
		said, err := s.said(ctx, kind, it.ID)
		if err != nil {
			return doctext.Result{}, fmt.Errorf("the comments of a page: %w", err)
		}
		if said != "" {
			text += "\n\nComments:\n" + said
		}
	}
	out := doctext.Extract(ctx, "text", []byte(text), s.textLimit)
	if out.State == doctext.NoText {
		out.Note = "the page holds no text. It may show only pictures or what a macro finds elsewhere"
	}
	return out, nil
}

type written struct{ text, version string }

var errNoBody = errors.New("a page without its content")

// body returns what was written on a page. During a load many pages come with one question.
func (s *store) body(ctx context.Context, kind, id string) (text, version string, err error) {
	const together = 25
	s.bodies.Lock()
	defer s.bodies.Unlock()
	if at := slices.Index(s.bodies.ids, id); at >= 0 {
		if _, have := s.bodies.text[id]; !have {
			var ids []string
			s.mu.Lock()
			for _, one := range s.bodies.ids[at:] {
				if n := s.nodes[one]; n != nil && n.kind == kind && len(ids) < together {
					ids = append(ids, one)
				}
			}
			s.mu.Unlock()
			q := url.Values{"id": {strings.Join(ids, ",")}, "body-format": {"storage"}, "limit": {"25"}}
			err := list(ctx, s.c, s.v2(plural[kind]), q, func(page []content) (bool, error) {
				for _, c := range page {
					if c.Body.Storage != nil && c.Body.Storage.Value != nil {
						s.bodies.text[c.ID] = written{*c.Body.Storage.Value, stamp(strconv.Itoa(c.Version.Number), c.Version.CreatedAt)}
					}
				}
				return true, nil
			})
			if err != nil && !errors.Is(err, appkit.ErrTooLarge) {
				return "", "", err
			}
		}
		if got, have := s.bodies.text[id]; have {
			delete(s.bodies.text, id)
			return got.text, got.version, nil
		}
	}
	var c content
	if err := s.c.Get(ctx, s.v2(plural[kind]+"/"+url.PathEscape(id)+"?body-format=storage"), &c); err != nil {
		return "", "", err
	}
	if c.Body.Storage == nil || c.Body.Storage.Value == nil { // missing is not empty
		return "", "", errNoBody
	}
	return *c.Body.Storage.Value, stamp(strconv.Itoa(c.Version.Number), c.Version.CreatedAt), nil
}

// attached reads a file. Confluence answers with an address that carries its own right to read.
// https://developer.atlassian.com/cloud/confluence/rest/v1/api-group-content---attachments/
func (s *store) attached(ctx context.Context, it docstore.Item) (doctext.Result, error) {
	kind := doctext.KindFor(ctx, it.Name, it.MIME)
	if kind == "" {
		return doctext.Unread(it.Name, it.MIME), nil
	}
	if it.Size > s.fileLimit {
		return doctext.Result{}, appkit.ErrTooLarge
	}
	ask := appkit.Req{Method: http.MethodGet, Limit: s.fileLimit, Redirects: true,
		URL: s.v1("content/" + url.PathEscape(it.Parent) + "/child/attachment/" + url.PathEscape(it.ID) + "/download")}
	var body []byte
	for hop := 0; ; hop++ {
		res, got, err := s.c.Do(ctx, ask)
		if err != nil {
			return doctext.Result{}, err
		}
		if body = got; res.StatusCode < 300 {
			break
		}
		to, bad := res.Location()
		if bad != nil || hop == 3 {
			return doctext.Result{State: doctext.Failed, Note: "Confluence did not say where this attachment is"}, nil
		}
		if _, bad := appkit.CheckURL(to.String()); bad != nil {
			return doctext.Result{}, fmt.Errorf("the address of an attachment: %w", bad)
		}
		ask.URL, ask.Plain = to.String(), true // our login stays with Confluence
	}
	return doctext.Extract(ctx, kind, body, s.textLimit), nil
}
