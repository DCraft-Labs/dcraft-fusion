// Package docstore copies files with their text and the people who may see them. Google Drive
// and SharePoint tell it what is there and what changed; it does the rest.
//
// The rule for rights is: when in doubt, nobody. Rights are sent before content, a folder whose
// rights changed has everything below it read again, and from time to time all files are compared.
package docstore

import (
	"context"
	"errors"
	"time"

	"dcraft/platform/internal/connect"
	"dcraft/platform/internal/connect/appkit"
	"dcraft/platform/internal/connect/doctext"
)

// ErrExpired means that the place in a change feed is no longer known: compare everything.
var ErrExpired = errors.New("the place in the change feed is too old")

// ErrPage means that a place in a listing is no longer valid: list again from the beginning.
var ErrPage = errors.New("the place in the listing is too old")

// Drive is a shared drive, a personal drive or a document library, with its own change feed.
type Drive struct{ ID, Name string }

// Item is a file or folder.
type Item struct {
	Key     string // the value of item_id
	Drive   string
	ID      string // as the system calls it
	Parent  string
	Name    string
	MIME    string
	URL     string
	Version string
	Author  string // who changed it last
	Folder  bool
	Trashed bool
	// Quiet is for a folder in a change feed that is only named because something in it changed.
	Quiet   bool
	Size    int64
	Created time.Time
	Changed time.Time
	Extra   any // what the store wants to remember about it
}

// Page is a part of a change feed.
type Page struct {
	Items []Item
	Gone  []string // keys of items that were deleted or that we may no longer see
	Next  string   // where to go on, also after a restart
	More  bool     // there is more right now
}

// Store is one system.
type Store interface {
	Drives(ctx context.Context) ([]Drive, error)
	// Start is the place in the change feed after everything that exists now.
	Start(ctx context.Context, d Drive) (string, error)
	// List returns a page of everything in a drive, and the next page, "" at the end.
	List(ctx context.Context, d Drive, page string) ([]Item, string, error)
	Changes(ctx context.Context, d Drive, token string) (Page, error)
	// Children returns what is directly in a folder, trashed items included.
	Children(ctx context.Context, folder Item, page string) ([]Item, string, error)
	// Find returns one item, and false when it is gone or hidden from us.
	Find(ctx context.Context, d Drive, key string) (Item, bool, error)
	Rights(ctx context.Context, it Item) (appkit.Access, error)
	// Text reads the content. It returns an error only when trying again can help.
	Text(ctx context.Context, it Item) (doctext.Result, error)
	People(ctx context.Context) ([]appkit.Principal, error)
}

// topped is a Store whose drives have members or rights of their own, which everything in them
// inherits, and whose change feed may not tell when they change. Top returns the folder that
// stands for the whole drive. An empty Key means that this drive has none.
type topped interface {
	Top(ctx context.Context, d Drive) (Item, error)
}

// PeopleEvery is how often people and groups are read. The people_minutes of older versions is
// ignored: it was stored as 30 also when nobody chose it, and the screen no longer shows it.
func PeopleEvery(s connect.Settings) time.Duration {
	return time.Duration(appkit.Between(s.Int("people_seconds", 60), 10, 3600)) * time.Second
}

// FilesTable is the table with the content.
const FilesTable = "files"

func layouts(schema string) []connect.Table {
	text := func(name string) connect.Column {
		return connect.Column{Name: name, Type: connect.String, Nullable: true}
	}
	return []connect.Table{
		{Schema: schema, Name: FilesTable, Keys: []string{"item_id"}, Columns: []connect.Column{
			{Name: "item_id", Type: connect.String}, text("drive_id"), text("drive_name"), text("parent_id"), text("name"), text("mime_type"),
			{Name: "size_bytes", Type: connect.Long, Nullable: true}, text("web_url"), text("version"), text("changed_by"),
			{Name: "created_at", Type: connect.Timestamptz, Nullable: true}, {Name: "changed_at", Type: connect.Timestamptz, Nullable: true},
			text("text"), {Name: "text_state", Type: connect.String}, text("text_note")}},
		appkit.AccessLayout(schema),
		appkit.PrincipalsLayout(schema),
	}
}

// Tables is what the console shows.
func Tables(schema string) []connect.Table { return layouts(schema) }

func (d Drive) row(it Item, text doctext.Result) map[string]any {
	return map[string]any{"item_id": it.Key, "drive_id": appkit.Text(it.Drive), "drive_name": appkit.Text(d.Name),
		"parent_id": appkit.Text(it.Parent), "name": appkit.Text(it.Name), "mime_type": appkit.Text(it.MIME), "size_bytes": it.Size,
		"web_url": appkit.Text(it.URL), "version": appkit.Text(it.Version), "changed_by": appkit.Text(it.Author),
		"created_at": appkit.Stamp(it.Created), "changed_at": appkit.Stamp(it.Changed),
		"text": appkit.Text(text.Text), "text_state": text.State, "text_note": appkit.Text(text.Note)}
}
