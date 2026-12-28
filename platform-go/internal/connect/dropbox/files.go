package dropbox

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"time"

	"dcraft/platform/internal/connect/appkit"
	"dcraft/platform/internal/connect/docstore"
	"dcraft/platform/internal/connect/doctext"
)

// entry is a file, a folder, or a path where nothing is any more. Metadata in files.stone.
type entry struct {
	tag
	ID, Name, Rev string
	Path          string     `json:"path_lower"`
	Changed       *time.Time `json:"server_modified"`
	Made          *time.Time `json:"client_modified"`
	Size          json.Number
	URL           string `json:"preview_url"`
	Explicit      *bool  `json:"has_explicit_shared_members"`
	Download      *bool  `json:"is_downloadable"`
	Export        *struct {
		As      string   `json:"export_as"`
		Options []string `json:"export_options"`
	} `json:"export_info"`
	Sharing *struct {
		Parent string `json:"parent_shared_folder_id"`
		By     string `json:"modified_by"`
	} `json:"sharing_info"`
}

func (sp *space) item(e entry) docstore.Item {
	size, _ := e.Size.Int64()
	it := docstore.Item{Key: e.ID, Drive: prefix + sp.id, ID: e.ID, Parent: sp.tree.parent(e.Path), Name: e.Name, URL: e.URL, Version: e.Rev, Size: size, Extra: e}
	if it.Parent == "" {
		it.Parent = prefix + sp.id
	}
	if e.Changed != nil {
		it.Changed = *e.Changed
	}
	if e.Made != nil { // the time that the computer of the person told
		it.Created = *e.Made
	}
	if e.Sharing != nil && e.Sharing.By != "" {
		it.Author = personID(e.Sharing.By)
	}
	return it
}

// root stands for the space. All files in a space have the same rights, apart from people a single
// file was shared with, so it is the only folder that the framework hears of.
func (sp *space) root() docstore.Item {
	return docstore.Item{Key: prefix + sp.id, Drive: prefix + sp.id, ID: sp.id, Name: sp.name, Folder: true}
}

// question asks for everything in a space, but not for the shared folders in it: these are spaces
// of their own.
var question = map[string]any{"path": "", "recursive": true, "include_mounted_folders": false, "include_has_explicit_shared_members": true, "limit": 2000}

type page struct {
	more
	Entries []entry
}

func (s *source) list(ctx context.Context, sp *space, cursor string) (page, error) {
	var out page
	in, route := any(question), "files/list_folder"
	if cursor != "" {
		in, route = map[string]any{"cursor": cursor}, "files/list_folder/continue"
	}
	err := s.ask(ctx, sp, route, in, &out)
	if err == nil && out.Cursor == "" {
		err = errors.New("Dropbox did not say where a listing goes on")
	}
	return out, err
}

func (s *source) latest(ctx context.Context, sp *space) (string, error) {
	var out more
	err := s.ask(ctx, sp, "files/list_folder/get_latest_cursor", question, &out)
	return out.Cursor, err
}

// shutToken is the place in the feed of a space that cannot be opened now.
const shutToken = "closed"

func (s *source) Start(ctx context.Context, d docstore.Drive) (string, error) {
	sp := s.space(d.ID)
	cursor, err := s.latest(ctx, sp)
	if err != nil {
		if shut, err := s.shut(ctx, sp, err); !shut {
			return "", err
		}
		return shutToken, nil
	}
	return cursor, nil
}

// take returns the files of a page as items, and notes files that it takes away.
func (sp *space) take(entries []entry) (items []docstore.Item, gone []string) {
	gone = sp.tree.apply(entries)
	for _, e := range entries {
		if e.Tag == "file" && e.ID != "" && !slices.Contains(gone, e.ID) {
			items = append(items, sp.item(e))
		}
	}
	return items, gone
}

// listed is take for a listing. It also tells what went while it was under way, but only Changes
// can take files away.
func (sp *space) listed(entries []entry) []docstore.Item {
	items, gone := sp.take(entries)
	sp.mu.Lock()
	defer sp.mu.Unlock()
	for _, id := range gone {
		sp.owed[id] = true
	}
	return items
}

func (s *source) List(ctx context.Context, d docstore.Drive, cursor string) ([]docstore.Item, string, error) {
	sp := s.space(d.ID)
	if cursor == "" {
		sp.tree.begin()
	}
	got, err := s.list(ctx, sp, cursor)
	if err != nil {
		again, err := s.broken(ctx, sp, err)
		if err != nil {
			return nil, "", err
		}
		if again && cursor != "" {
			return nil, "", docstore.ErrPage
		}
		if again {
			return nil, "", errors.New("Dropbox refused to list a folder that it lets us open")
		}
		return nil, "", nil // cannot be opened: the framework asks for each file and removes it
	}
	items := sp.listed(got.Entries)
	if cursor == "" {
		items = append([]docstore.Item{sp.root()}, items...)
	}
	if !got.More {
		sp.tree.end()
		return items, "", nil
	}
	return items, got.Cursor, nil
}

// broken finds out what a refused listing means: true when only the place in it is no longer
// valid, false when the space cannot be opened at all.
func (s *source) broken(ctx context.Context, sp *space, err error) (bool, error) {
	if _, err := s.shut(ctx, sp, err); err != nil {
		return false, err
	}
	if _, err = s.latest(ctx, sp); err == nil {
		return true, nil
	}
	_, err = s.shut(ctx, sp, err)
	return false, err
}

// Children returns all files of a space, however deep.
func (s *source) Children(ctx context.Context, folder docstore.Item, cursor string) ([]docstore.Item, string, error) {
	sp := s.space(folder.Drive)
	got, err := s.list(ctx, sp, cursor)
	if err != nil {
		again, err := s.broken(ctx, sp, err)
		if err != nil {
			return nil, "", err
		}
		if again {
			return nil, "", errors.New("Dropbox broke off a listing. It is done again")
		}
		return nil, "", nil // Changes takes the files away
	}
	items := sp.listed(got.Entries)
	if !got.More {
		return items, "", nil
	}
	return items, got.Cursor, nil
}

// Changes reads the feed of a space, and who may read it when that may have changed. Many quiet
// spaces take turns; one that the log named is read at once.
func (s *source) Changes(ctx context.Context, d docstore.Drive, cursor string) (docstore.Page, error) {
	sp := s.space(d.ID)
	if err := s.log.read(ctx, s); err != nil {
		return docstore.Page{}, err
	}
	stirred, named := s.log.pick(sp.id)
	if _, err := s.may(ctx, sp, true); err != nil {
		return docstore.Page{}, err
	}
	out := docstore.Page{Next: cursor, Items: []docstore.Item{sp.root()}}
	quiet := time.Since(sp.looked) < s.turn()
	if cursor == shutToken {
		if quiet {
			return docstore.Page{Next: cursor}, nil
		}
		sp.looked = time.Now()
		if _, err := s.latest(ctx, sp); err != nil {
			_, err := s.shut(ctx, sp, err)
			return docstore.Page{Next: cursor}, err
		}
		return docstore.Page{}, docstore.ErrExpired // it can be opened again
	}
	if !quiet || cursor != sp.at || stirred {
		began := time.Now()
		got, err := s.list(ctx, sp, cursor)
		if err != nil {
			again, err := s.broken(ctx, sp, err)
			if err != nil {
				return docstore.Page{}, err
			}
			files, all := sp.tree.empty()
			if again || !all {
				return docstore.Page{}, docstore.ErrExpired
			}
			return docstore.Page{Next: shutToken, Gone: files}, nil
		}
		items, gone := sp.take(got.Entries)
		out.Items, out.Gone = append(out.Items, items...), gone
		if out.Next, out.More = got.Cursor, got.More; !got.More {
			sp.at, sp.looked = got.Cursor, began
		}
	}
	sp.mu.Lock()
	for id := range sp.owed {
		named = append(named, id)
	}
	sp.owed = map[string]bool{}
	sp.mu.Unlock()
	for _, id := range named {
		it, there, err := s.Find(ctx, d, id)
		if err != nil {
			return docstore.Page{}, err
		}
		if there {
			out.Items = append(out.Items, it)
		} else {
			out.Gone = append(out.Gone, id)
		}
	}
	return out, nil
}

// turn is the time between two looks at a space in which nothing happened as far as we know.
func (s *source) turn() time.Duration {
	s.mu.Lock()
	defer s.mu.Unlock()
	return time.Duration(float64(4*len(s.spaces)) / perSecond * float64(time.Second))
}

// Find asks for a file by its ID. It may have moved to another space, where it has other rights,
// so it counts as gone unless it is still in this one.
func (s *source) Find(ctx context.Context, d docstore.Drive, id string) (docstore.Item, bool, error) {
	sp := s.space(d.ID)
	if sp == nil {
		return docstore.Item{}, false, nil
	}
	var e entry
	err := s.ask(ctx, sp, "files/get_metadata", map[string]any{"path": id, "include_has_explicit_shared_members": true}, &e)
	if err != nil {
		_, err := s.shut(ctx, sp, err)
		return docstore.Item{}, false, err
	}
	if e.Tag != "file" || e.Path == "" || e.Sharing != nil && e.Sharing.Parent != "" && e.Sharing.Parent != sp.id {
		return docstore.Item{}, false, nil
	}
	return sp.item(e), true, nil
}

// Text downloads a file. Documents of Dropbox Paper and of Google have to be exported.
func (s *source) Text(ctx context.Context, it docstore.Item) (doctext.Result, error) {
	sp, e := s.space(it.Drive), it.Extra.(entry)
	question, route := map[string]string{"path": e.ID}, "files/download"
	kind := doctext.KindFor(ctx, it.Name, "")
	if e.Download != nil && !*e.Download {
		kind, route = "", "files/export"
		if e.Export != nil {
			for _, as := range append([]string{e.Export.As}, e.Export.Options...) {
				if k := doctext.Kind("x."+as, ""); k != "" && as != "" {
					kind, question["export_format"] = k, as
					break
				}
			}
		}
	}
	if kind == "" {
		return doctext.Unread(it.Name, ""), nil
	}
	if it.Size > s.fileLimit {
		return doctext.Result{}, appkit.ErrTooLarge
	}
	if sp == nil {
		return doctext.Result{State: doctext.Failed, Note: "the folder of this file is no longer there"}, nil
	}
	raw, err := json.Marshal(question)
	if err != nil {
		return doctext.Result{}, err
	}
	h := s.header(sp, true)
	h.Set("Dropbox-API-Arg", string(raw)) // IDs and formats are plain ASCII, as a header must be
	_, body, err := s.box.Do(ctx, appkit.Req{Method: http.MethodPost, URL: s.content + route, Header: h, Limit: s.fileLimit})
	if appkit.Status(err) == http.StatusUnauthorized {
		if shut, err := s.shut(ctx, sp, err); !shut {
			return doctext.Result{}, err
		}
		return doctext.Result{State: doctext.Failed, Note: "the source did not let us download this file"}, nil
	}
	if err != nil {
		return doctext.Result{}, err
	}
	return doctext.Extract(ctx, kind, body, s.textLimit), nil
}
