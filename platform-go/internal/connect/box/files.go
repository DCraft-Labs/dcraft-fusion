package box

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"dcraft/platform/internal/connect/appkit"
	"dcraft/platform/internal/connect/docstore"
	"dcraft/platform/internal/connect/doctext"
)

const fields = "name,size,etag,created_at,modified_at,modified_by,owned_by,parent,path_collection,item_status,has_collaborations,shared_link"

// entry is a file or folder. https://developer.box.com/reference/resources/file--full
type entry struct {
	Type, ID, Name, Etag string
	Size                 json.Number
	Created              *time.Time `json:"created_at"`
	Modified             *time.Time `json:"modified_at"`
	ModifiedBy           account    `json:"modified_by"`
	Owner                account    `json:"owned_by"`
	Parent               struct{ ID string }
	Path                 struct{ Entries []struct{ ID string } } `json:"path_collection"`
	State                string                                  `json:"item_status"`
	Shared               *bool                                   `json:"has_collaborations"`
	Link                 *link                                   `json:"shared_link"`

	// stamp names the event that may have changed the rights of a folder. See Rights.
	stamp string
}

type link struct {
	Access     string
	Effective  string `json:"effective_access"`
	Permission string `json:"effective_permission"`
}

// key keeps files and folders apart, because Box counts their IDs separately.
func key(kind, id string) string {
	if kind == "folder" {
		return "folder:" + id
	}
	return id
}

func (e entry) item() docstore.Item {
	size, _ := e.Size.Int64()
	it := docstore.Item{Key: key(e.Type, e.ID), Drive: "user:" + e.Owner.ID, ID: e.ID, Parent: e.Parent.ID, Name: e.Name, Version: e.Etag,
		Author: e.ModifiedBy.Login, Folder: e.Type == "folder", Size: size, Extra: e}
	if !it.Folder { // this form is in the description of file_id in the reference
		it.URL = "https://app.box.com/files/" + e.ID
	}
	if e.Created != nil {
		it.Created = *e.Created
	}
	if e.Modified != nil {
		it.Changed = *e.Modified
	}
	return it
}

// belongs says whether an item is part of what is read of a person. Items that others own appear
// in the person's folders too, and are read with their owner, so that each is copied once.
func (s *source) belongs(e *entry, user string) bool {
	if e.Type != "file" && e.Type != "folder" || e.Owner.ID != user || e.State != "" && e.State != "active" {
		return false
	}
	if len(s.roots) == 0 || slices.Contains(s.roots, e.ID) && e.Type == "folder" {
		return true
	}
	for _, up := range e.Path.Entries {
		if slices.Contains(s.roots, up.ID) {
			return true
		}
	}
	return false
}

// inside returns a page of what is directly in a folder.
// https://developer.box.com/reference/get-folders-id-items
func (s *source) inside(ctx context.Context, user, folder, mark string) ([]docstore.Item, string, error) {
	q := url.Values{"usemarker": {"true"}, "limit": {"1000"}, "fields": {fields}}
	if mark != "" {
		q.Set("marker", mark)
	}
	var page struct {
		Entries []entry
		Next    string `json:"next_marker"`
	}
	if err := s.get(ctx, user, "/folders/"+url.PathEscape(folder)+"/items?"+q.Encode(), &page); err != nil {
		return nil, "", err
	}
	var out []docstore.Item
	for _, e := range page.Entries {
		if s.belongs(&e, user) {
			s.seen.put(user, e)
			out = append(out, e.item())
		}
	}
	return out, page.Next, nil
}

// place is where a listing is: the folders to look into, the last one first.
type place struct {
	Open []string `json:"open"`
	Mark string   `json:"mark,omitempty"`
}

// List goes through the folders of a person, because Box has no list of all files.
func (s *source) List(ctx context.Context, d docstore.Drive, page string) ([]docstore.Item, string, error) {
	user, at := ownerOf(d.ID), place{}
	if page == "" {
		if s.seen.begin(user); len(s.roots) > 0 {
			at.Open = slices.Clone(s.roots)
		} else {
			at.Open = []string{"0"}
		}
	} else if json.Unmarshal([]byte(page), &at) != nil || len(at.Open) == 0 {
		return nil, "", docstore.ErrPage
	}
	last := len(at.Open) - 1
	folder := at.Open[last]
	items, next, err := s.inside(ctx, user, folder, at.Mark)
	if err != nil {
		if at.Mark != "" && appkit.Status(err) == http.StatusBadRequest {
			return nil, "", docstore.ErrPage
		}
		why, err := s.refused(ctx, user, err)
		switch {
		case err != nil:
			return nil, "", err
		case why == closed:
			return nil, "", nil // nothing of this person can be opened any more
		}
		items, next = nil, "" // this folder went away meanwhile
	}
	to := place{Open: slices.Clone(at.Open[:last]), Mark: next}
	for _, it := range items {
		if it.Folder {
			to.Open = append(to.Open, it.ID)
		}
	}
	if next != "" {
		to.Open = append(to.Open, folder)
	}
	if len(to.Open) == 0 {
		s.seen.end(user)
		return items, "", nil
	}
	raw, err := json.Marshal(to)
	return items, string(raw), err
}

func (s *source) Children(ctx context.Context, folder docstore.Item, page string) ([]docstore.Item, string, error) {
	user := ownerOf(folder.Drive)
	items, next, err := s.inside(ctx, user, folder.ID, page)
	if err != nil {
		if _, err := s.refused(ctx, user, err); err != nil {
			return nil, "", err
		}
		return nil, "", nil // the folder went away; an event tells about it
	}
	return items, next, nil
}

// find asks for one item as a person, and returns nil when that person cannot open it.
func (s *source) find(ctx context.Context, user, kind, id string) (*entry, error) {
	var e entry
	err := s.get(ctx, user, "/"+kind+"s/"+url.PathEscape(id)+"?fields="+url.QueryEscape(fields), &e)
	if err != nil {
		_, err = s.refused(ctx, user, err)
		return nil, err
	}
	return &e, nil
}

func (s *source) Find(ctx context.Context, d docstore.Drive, id string) (docstore.Item, bool, error) {
	kind := "file"
	if rest, ok := strings.CutPrefix(id, "folder:"); ok {
		kind, id = "folder", rest
	}
	user := ownerOf(d.ID)
	e, err := s.find(ctx, user, kind, id)
	if err != nil || e == nil || !s.belongs(e, user) {
		return docstore.Item{}, false, err
	}
	s.seen.put(user, *e)
	return e.item(), true, nil
}

// Text downloads a file. Box sends us to another host for the content, and says 202 while a new
// file is not ready. https://developer.box.com/guides/downloads/file
func (s *source) Text(ctx context.Context, it docstore.Item) (doctext.Result, error) {
	kind := doctext.KindFor(ctx, it.Name, it.MIME)
	if kind == "" {
		return doctext.Unread(it.Name, it.MIME), nil
	}
	if it.Size > s.fileLimit {
		return doctext.Result{}, appkit.ErrTooLarge
	}
	path := "/files/" + url.PathEscape(it.ID) + "/content"
	res, body, err := s.box.Do(ctx, appkit.Req{Method: http.MethodGet, URL: s.api + path, Header: s.as(ownerOf(it.Drive)), Limit: s.fileLimit, Redirects: true})
	if err != nil {
		if appkit.Status(err) == http.StatusUnauthorized { // the framework stops at 401, but one closed account is no reason to stop
			if _, err := s.refused(ctx, ownerOf(it.Drive), err); err != nil {
				return doctext.Result{}, err
			}
			return doctext.Result{State: doctext.Failed, Note: "the source did not let us download this file"}, nil
		}
		return doctext.Result{}, err
	}
	switch {
	case res.StatusCode == http.StatusAccepted:
		return doctext.Result{}, &appkit.StatusError{System: "Box", Method: http.MethodGet, Path: path, Status: http.StatusServiceUnavailable, Code: "not_ready"}
	case res.StatusCode >= 300:
		to, bad := res.Location()
		if bad != nil {
			return doctext.Result{}, errors.New("Box gave no address for the content")
		}
		if _, bad := appkit.CheckURL(to.String()); bad != nil {
			return doctext.Result{}, fmt.Errorf("the address for the content: %w", bad)
		}
		if _, body, err = s.store.Do(ctx, appkit.Req{Method: http.MethodGet, URL: to.String(), Limit: s.fileLimit, Plain: true}); err != nil {
			return doctext.Result{}, err
		}
	}
	return doctext.Extract(ctx, kind, body, s.textLimit), nil
}
