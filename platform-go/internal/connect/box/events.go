package box

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"dcraft/platform/internal/connect/appkit"
	"dcraft/platform/internal/connect/docstore"
)

// The events that are read. https://developer.box.com/guides/events/enterprise-events/for-enterprise
var (
	aboutContent = []string{"UPLOAD", "EDIT", "COPY", "RENAME", "DELETE", "FILE_VERSION_RESTORE", "ITEM_MODIFY"}
	aboutMoves   = []string{"MOVE", "UNDELETE"}
	aboutRights  = []string{"COLLABORATION_ACCEPT", "COLLABORATION_INVITE", "COLLABORATION_REMOVE", "COLLABORATION_ROLE_CHANGE", "COLLABORATION_EXPIRATION",
		"UPDATE_COLLABORATION_EXPIRATION", "CHANGE_FOLDER_PERMISSION", "ADVANCED_FOLDER_SETTINGS_UPDATE", "GROUP_ADD_ITEM", "GROUP_REMOVE_ITEM"}
	aboutLinks  = []string{"SHARE", "UNSHARE", "ITEM_SHARED_UPDATE", "SHARE_EXPIRATION", "UPDATE_SHARE_EXPIRATION"}
	aboutGroups = []string{"GROUP_ADD_USER", "GROUP_REMOVE_USER", "GROUP_CREATION", "GROUP_DELETION", "GROUP_EDITED"}
	aboutPeople = []string{"NEW_USER", "EDIT_USER", "DELETE_USER", "EMAIL_ALIAS_PRIMARY"}
	// Turning a barrier on deletes the collaborations that cross it.
	// https://support.box.com/hc/en-us/articles/9920431507603
	aboutWalls = []string{"SHIELD_INFORMATION_BARRIER_ENABLED"}
	mostEvents = strings.Join(slices.Concat(aboutContent, aboutMoves, aboutRights, aboutLinks, aboutGroups, aboutPeople), ",")
	allEvents  = mostEvents + "," + strings.Join(aboutWalls, ",")
)

// The stream holds two weeks of events. We stop a little earlier.
const keep = 13 * 24 * time.Hour

// ident is an ID that Box writes as a number in some events and as text in others.
type ident string

func (i *ident) UnmarshalJSON(raw []byte) error {
	if text := string(bytes.Trim(raw, `"`)); text != "null" {
		*i = ident(text)
	}
	return nil
}

type event struct {
	ID      string              `json:"event_id"`
	Type    string              `json:"event_type"`
	By      *struct{ ID ident } `json:"created_by"`
	Source  json.RawMessage     `json:"source"`
	Details json.RawMessage     `json:"additional_details"`

	about about
}

// about is what an event is about. Events for items name them as item_id, those for
// collaborations as folder_id or file_id, and those for people as id.
// https://developer.box.com/guides/events/event-triggers/event-source
type about struct {
	Type     string
	ID       ident
	ItemType string              `json:"item_type"`
	ItemID   ident               `json:"item_id"`
	FileID   ident               `json:"file_id"`
	FolderID ident               `json:"folder_id"`
	GroupID  ident               `json:"group_id"`
	UserID   ident               `json:"user_id"`
	OwnedBy  *struct{ ID ident } `json:"owned_by"`
}

// read takes what can be understood. Whatever stays empty is treated as unknown later.
func (e *event) read() {
	_ = json.Unmarshal(e.Source, &e.about)
	var more struct {
		GroupID ident `json:"group_id"`
	}
	_ = json.Unmarshal(e.Details, &more)
	if e.about.GroupID == "" {
		e.about.GroupID = more.GroupID
	}
	if e.about.GroupID == "" && e.about.Type == "group" {
		e.about.GroupID = e.about.ID
	}
	if e.about.UserID == "" && e.about.Type == "user" {
		e.about.UserID = e.about.ID
	}
}

// item returns which file or folder the event names.
func (a about) item() (kind, id string) {
	switch {
	case a.ItemID != "" && (a.ItemType == "file" || a.ItemType == "folder"):
		return a.ItemType, string(a.ItemID)
	case a.FileID != "":
		return "file", string(a.FileID)
	case a.FolderID != "":
		return "folder", string(a.FolderID)
	case a.ID != "" && (a.Type == "file" || a.Type == "folder"):
		return a.Type, string(a.ID)
	}
	return "", ""
}

// hub reads the one event stream of the enterprise for all drives and for the people, so that
// each part of it is asked for once.
type hub struct {
	mu    sync.Mutex
	got   map[string]*batch // by the place where it begins
	order []string
	tail  string    // the newest place
	since time.Time // when tail was reached
	most  bool      // Box does not know the events about barriers as a filter
}

type batch struct {
	events []event
	next   string
	at     time.Time

	mu   sync.Mutex
	news *news     // what it means, once somebody asked
	read time.Time // when news was found out
}

func (b *batch) last(pos string) bool { return len(b.events) == 0 || b.next == pos }

func (s *source) fetch(ctx context.Context, pos string) (*batch, error) {
	if b := s.log.got[pos]; b != nil && (!b.last(pos) || time.Since(b.at) < s.Poll/2) {
		return b, nil
	}
	b := &batch{at: time.Now()}
	var in struct {
		Entries []event
		Next    ident `json:"next_stream_position"`
	}
	ask := func(types string) error {
		q := url.Values{"stream_type": {"admin_logs_streaming"}, "stream_position": {pos}, "limit": {"500"}, "event_type": {types}}
		return s.get(ctx, "", "/events?"+q.Encode(), &in)
	}
	types := allEvents
	if s.log.most {
		types = mostEvents
	}
	err := ask(types)
	if appkit.Status(err) == http.StatusBadRequest && !s.log.most {
		// The guide lists the events about barriers, the reference of this filter does not.
		if err = ask(mostEvents); err == nil {
			s.log.most = true
			slog.Warn("Box does not tell when an information barrier is turned on. The next comparison of everything finds what it changed")
		}
	}
	if err != nil {
		return nil, err
	}
	if in.Next == "" {
		return nil, errors.New("Box did not say where its events go on")
	}
	b.events, b.next = in.Entries, string(in.Next)
	for i := range b.events {
		e := &b.events[i]
		e.read()
		s.crew.hear(e)
		if kind, id := e.about.item(); kind == "folder" {
			s.folders.drop(id)
		} else if slices.Contains(aboutWalls, e.Type) || kind == "" && slices.Contains(aboutRights, e.Type) {
			s.folders.drop("")
		}
	}
	if s.log.got == nil {
		s.log.got = map[string]*batch{}
	}
	if s.log.got[pos] == nil {
		s.log.order = append(s.log.order, pos)
	}
	s.log.got[pos] = b
	if len(s.log.order) > 200 { // who needs an older one asks Box again
		delete(s.log.got, s.log.order[0])
		s.log.order = s.log.order[1:]
	}
	if pos == s.log.tail && b.next != pos {
		s.log.tail, s.log.since = b.next, time.Now()
	}
	return b, nil
}

// advance reads the events up to now.
func (s *source) advance(ctx context.Context) error {
	s.log.mu.Lock()
	defer s.log.mu.Unlock()
	if s.log.tail == "" {
		var in struct {
			Next ident `json:"next_stream_position"`
		}
		if err := s.get(ctx, "", "/events?stream_type=admin_logs_streaming&stream_position=now", &in); err != nil {
			return err
		}
		if in.Next == "" {
			return errors.New("Box did not say where its events go on")
		}
		s.log.tail, s.log.since = string(in.Next), time.Now()
	}
	for {
		pos := s.log.tail
		if b, err := s.fetch(ctx, pos); err != nil || b.last(pos) {
			return err
		}
	}
}

// A token is a place in the stream and when it was reached, because Box does not say that a place
// is too old.
func token(pos string) string { return pos + "@" + strconv.FormatInt(time.Now().Unix(), 10) }

func (s *source) Start(ctx context.Context, _ docstore.Drive) (string, error) {
	if err := s.advance(ctx); err != nil {
		return "", err
	}
	s.log.mu.Lock()
	defer s.log.mu.Unlock()
	return token(s.log.tail), nil
}

func (s *source) Changes(ctx context.Context, d docstore.Drive, from string) (docstore.Page, error) {
	pos, when, _ := strings.Cut(from, "@")
	at, err := strconv.ParseInt(when, 10, 64)
	if err != nil || pos == "" || time.Since(time.Unix(at, 0)) > keep {
		return docstore.Page{}, docstore.ErrExpired
	}
	if err := s.advance(ctx); err != nil {
		return docstore.Page{}, err
	}
	s.log.mu.Lock()
	b, err := s.fetch(ctx, pos)
	page := docstore.Page{}
	if err == nil {
		if page.Next = b.next; !b.last(pos) {
			page.More = true
		} else if s.log.since.Before(b.at) {
			// After a restart drives can be at different places. This one has seen everything that
			// there was when tail was reached, so it can go on there, and one question serves all.
			page.Next = s.log.tail
		}
		page.Next = token(page.Next)
	}
	s.log.mu.Unlock()
	if appkit.Status(err) == http.StatusBadRequest && time.Since(time.Unix(at, 0)) > 24*time.Hour {
		return docstore.Page{}, docstore.ErrExpired
	}
	if err != nil {
		return docstore.Page{}, err
	}
	n, read, err := s.digest(ctx, b)
	if err != nil {
		return docstore.Page{}, err
	}
	return page, s.pick(ctx, ownerOf(d.ID), n, read, &page)
}

// pick fills in what concerns one person.
func (s *source) pick(ctx context.Context, user string, n *news, when time.Time, page *docstore.Page) error {
	if n.closed[user] {
		if !s.seen.complete(user) {
			return docstore.ErrExpired // compares, and finds that nothing can be opened
		}
		page.Gone = s.seen.all(user)
		return nil
	}
	page.Items = slices.Clone(n.items[user])
	page.Gone = slices.Clone(n.gone[user])
	for i, it := range page.Items {
		if time.Since(when) < s.Poll/2 {
			break
		}
		// Found out a while ago for another person, so the link and the folders may differ by now.
		now, there, err := s.Find(ctx, docstore.Drive{ID: it.Drive}, it.Key)
		if err != nil {
			return err
		}
		if !there {
			page.Items[i].Trashed = !it.Folder // folders that went have an event of their own
			continue
		}
		e := now.Extra.(entry)
		e.stamp = it.Extra.(entry).stamp
		page.Items[i] = e.item()
	}
	if !s.seen.complete(user) { // otherwise it would be known that it was here
		for k, owner := range n.away {
			if owner != user {
				page.Gone = append(page.Gone, k)
			}
		}
	}
	stamp := n.whole[user]
	if stamp == "" {
		stamp = n.whole[""]
	}
	if stamp == "" {
		return nil
	}
	open := s.roots
	if len(open) == 0 {
		open = []string{"0"}
	}
	for _, folder := range open { // walking through these brings new rights to everything
		for mark := ""; ; {
			items, next, err := s.inside(ctx, user, folder, mark)
			if err != nil {
				if _, err := s.refused(ctx, user, err); err != nil {
					return err
				}
				break
			}
			for _, it := range items {
				e := it.Extra.(entry)
				e.stamp = stamp
				page.Items = append(page.Items, e.item())
			}
			if mark = next; mark == "" {
				break
			}
		}
	}
	return nil
}
