package dropbox

import (
	"context"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"

	"dcraft/platform/internal/connect/appkit"
)

// hub reads the activity log of the team, once for all spaces. The change feeds of Dropbox tell
// about files, not about rights: the log says at once which folder or file has other members now.
//
// Its place is not stored. After a start the members of every folder are read anyway.
type hub struct {
	mu     sync.Mutex
	cursor string
	asked  time.Time // when it was read last
	count  int64     // of the events about rights
	all    int64     // the last one that may concern every folder
	folder map[string]int64
	named  map[string]map[string]bool // files with other members, by space
	stir   map[string]bool            // spaces in which something happened
}

// Events can come late, so a new beginning looks back a little.
const back = 15 * time.Minute

type event struct {
	Type   tag `json:"event_type"`
	Assets []struct {
		tag
		File string `json:"file_id"`
		Path struct {
			In struct {
				Space string `json:"ns_id"`
				Path  string `json:"relative_path"`
			} `json:"namespace_relative"`
		}
	}
}

// rights says whether an event is about who may read something. Links do not count, because
// nobody finds anything through a link here. The names are those of EventType in team_log.stone.
func (e event) rights() bool {
	name := e.Type.Tag
	if rest, ok := strings.CutPrefix(name, "shared_content_"); ok {
		for _, w := range []string{"view", "download", "copy", "add_link", "change_link", "remove_link", "request_access", "change_viewer", "change_downloads"} {
			if strings.HasPrefix(rest, w) {
				return false
			}
		}
		return true
	}
	return strings.HasPrefix(name, "sf_") || strings.HasPrefix(name, "team_folder_") ||
		strings.HasPrefix(name, "shared_folder_") && !strings.HasSuffix(name, "mount") && name != "shared_folder_change_link_policy"
}

func (h *hub) read(ctx context.Context, s *source) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.cursor != "" && time.Since(h.asked) < s.Poll/2 {
		return nil
	}
	if h.folder == nil {
		h.folder, h.named, h.stir = map[string]int64{}, map[string]map[string]bool{}, map[string]bool{}
	}
	for again := false; ; {
		began := time.Now()
		in, route := any(map[string]any{"cursor": h.cursor}), "team_log/get_events/continue"
		if h.cursor == "" {
			since := h.asked
			if since.IsZero() {
				since = began
			}
			in, route = map[string]any{"limit": 1000, "time": map[string]any{"start_time": since.Add(-back).UTC().Format("2006-01-02T15:04:05Z")}}, "team_log/get_events"
		}
		var page struct {
			more
			Events []event
		}
		err := s.ask(ctx, nil, route, in, &page)
		if appkit.Status(err) == 409 && h.cursor != "" && !again {
			slog.Warn("the place in the activity log of Dropbox is no longer valid; the members of all folders are read again")
			h.cursor, again = "", true
			h.count++
			h.all = h.count
			continue
		}
		if err != nil {
			return err
		}
		if slices.ContainsFunc(page.Events, func(e event) bool { return strings.HasPrefix(e.Type.Tag, "team_folder_") }) {
			if err := s.archives(ctx); err != nil { // so that archived folders are closed at once
				return err
			}
		}
		for _, e := range page.Events {
			h.take(e, s)
		}
		if h.cursor = page.Cursor; !page.More {
			h.asked = began
			return nil
		}
	}
}

func (h *hub) take(e event, s *source) {
	rights := e.rights()
	if rights {
		h.count++
	}
	known := false
	for _, a := range e.Assets {
		in, file := a.Path.In.Space, a.File
		if a.Tag == "file" && in == "" && rights {
			in = s.holder(file)
		}
		if in != "" {
			h.stir[in] = true
		}
		if !rights {
			continue
		}
		switch at := s.vault.space(file); {
		case a.Tag == "file":
			if known = true; in == "" {
				continue // no space has this file, so it is none of ours
			}
			if h.named[in] == nil {
				h.named[in] = map[string]bool{}
			}
			h.named[in][file] = true
		case a.Tag != "folder":
			known = true // documents of other sorts are not read
		case at != "": // the log names the space around a shared folder, so its own ID is looked up
			known, h.folder[at] = true, h.count
		case in != "" && strings.Trim(a.Path.In.Path, "/") == "":
			known, h.folder[in] = true, h.count
		}
	}
	if rights && !known {
		h.all = h.count
	}
}

func (h *hub) now() int64 {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.count
}

// last returns the newest event about one of these folders.
func (h *hub) last(chain []string) int64 {
	h.mu.Lock()
	defer h.mu.Unlock()
	n := h.all
	for _, id := range chain {
		n = max(n, h.folder[id])
	}
	return n
}

// pick returns, once, whether something happened in a space, and which files have other members.
func (h *hub) pick(id string) (stirred bool, files []string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for f := range h.named[id] {
		files = append(files, f)
	}
	stirred = h.stir[id] || len(files) > 0
	delete(h.stir, id)
	delete(h.named, id)
	return stirred, files
}

// holder finds the space that has a file.
func (s *source) holder(file string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	for id, sp := range s.spaces {
		if sp.tree.has(file) {
			return id
		}
	}
	return ""
}
