package docstore

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"time"

	"golang.org/x/sync/errgroup"

	"dcraft/platform/internal/connect"
	"dcraft/platform/internal/connect/appkit"
	"dcraft/platform/internal/contract"
)

// Reader follows a store.
type Reader struct {
	Store  Store
	Schema string
	Poll   time.Duration // between two looks at the change feeds
	Sweep  time.Duration // between two comparisons of everything
	People time.Duration // between two readings of people and groups

	crowd  *appkit.Crowd
	looked time.Time // when the change feeds were read last
	out    *appkit.Out
	st     state
	drives map[string]Drive
	sweeps map[string]*sweep
	due    map[string]time.Time // drive to its next sweep
	quick  map[string]bool      // drives to look through soon for files that are gone
	tops   map[string]Item      // drive to the folder that stands for all of it, see topped
	turn   int                  // where allTops goes on
	faults int                  // server errors in a row
	saved  time.Time
}

type state struct {
	Load   *loading               `json:"load,omitempty"`
	Drives map[string]*driveState `json:"drives"`
	People appkit.Directory       `json:"people"`
	// Again holds items that the system could not answer for, with their drive. They are tried again.
	Again map[string]string `json:"again,omitempty"`
	// Walks are folders whose change has to be brought to everything below, oldest first.
	// Ends holds files with an entry that ends by itself, and when, in seconds.
	Ends   map[string]int64 `json:"ends,omitempty"`
	Walks  []*walk          `json:"walks,omitempty"`
	Rights appkit.Pulses    `json:"rights"`
	// Texts counts the files by what happened to their text. The console shows it.
	Texts map[string]int `json:"texts,omitempty"`
	// Services is the mark of the services that read pictures and recordings, when there are any.
	Services string `json:"services,omitempty"`
}

type driveState struct {
	Token string `json:"token"`
	// New means that not everything in the drive was sent yet.
	New   bool          `json:"new,omitempty"`
	Known appkit.KeySet `json:"known"` // files that were sent
	// Folders holds a mark of the rights of each folder, to see whether those below changed.
	Folders appkit.KeySet `json:"folders"`
	// Later holds files whose content is still to be read. Their rights were sent at once.
	Later appkit.KeySet `json:"later"`
	// Unread holds files whose text is missing or not complete, with the reason as text_state has it.
	Unread appkit.KeySet `json:"unread"`
}

// loading is a first load that is under way.
type loading struct {
	At     contract.Pos `json:"at"`
	Tables []string     `json:"tables"`
	Done   []string     `json:"done,omitempty"` // drives
	Drive  string       `json:"drive,omitempty"`
	Page   string       `json:"page,omitempty"`
}

const maxAgain = 5000

// Read is connect.Source.Read.
func (r *Reader) Read(ctx context.Context, f appkit.Feed) error {
	return appkit.Explain(r.read(ctx, f))
}

func (r *Reader) read(ctx context.Context, f appkit.Feed) error {
	r.out, r.st = appkit.NewOut(f, r.Schema), state{}
	r.looked, r.crowd = time.Now(), &appkit.Crowd{Every: r.People, Read: r.Store.People}
	if old, ok := r.Store.(interface{ PeopleSince() time.Time }); ok {
		r.crowd.Since = old.PeopleSince
	}
	r.sweeps, r.due, r.quick, r.tops, r.faults = map[string]*sweep{}, map[string]time.Time{}, map[string]bool{}, map[string]Item{}, 0
	if _, err := f.State(&r.st); err != nil {
		return err
	}
	if r.st.Drives == nil {
		r.st.Drives = map[string]*driveState{}
	}
	if r.st.Again == nil {
		r.st.Again = map[string]string{}
	}
	if r.st.Ends == nil {
		r.st.Ends = map[string]int64{}
	}
	for _, t := range layouts(r.Schema) {
		if r.out.Copied(t.Name) {
			if err := f.Schema(ctx, t); err != nil {
				return err
			}
		}
	}
	if err := r.list(ctx); err != nil {
		return err
	}
	if err := r.services(ctx); err != nil {
		return err
	}
	if r.out.Copied(appkit.PrincipalsTable) {
		ctx, stop := context.WithCancel(ctx)
		defer stop()
		r.crowd.Start(ctx)
	}
	if err := r.load(ctx); err != nil {
		return err
	}
	return r.follow(ctx)
}

// list asks which drives there are.
func (r *Reader) list(ctx context.Context) error {
	found, err := r.Store.Drives(ctx)
	if err != nil {
		return err
	}
	r.drives = map[string]Drive{}
	for _, d := range found {
		r.drives[d.ID] = d
	}
	if len(r.drives) == 0 {
		return connect.Fatal(errors.New("this login sees no drive or library that was chosen"))
	}
	return nil
}

func (r *Reader) ids() []string {
	out := make([]string, 0, len(r.drives))
	for id := range r.drives {
		out = append(out, id)
	}
	slices.Sort(out)
	return out
}

// load sends everything to the connections that have nothing yet.
func (r *Reader) load(ctx context.Context) error {
	tables := r.out.Unloaded()
	if len(tables) == 0 {
		r.st.Load = nil // void, see Wanted.Loaded
		return nil
	}
	if l := r.st.Load; l == nil || !slices.Equal(l.Tables, tables) {
		for _, id := range r.ids() { // the places in the feeds come first, so that nothing falls between
			if r.st.Drives[id] == nil {
				token, err := r.Store.Start(ctx, r.drives[id])
				if err != nil {
					return err
				}
				r.st.Drives[id] = &driveState{Token: token}
			}
		}
		r.st.Load = &loading{At: r.out.StartLoad(contract.Pos{}), Tables: tables}
		if err := r.out.Save(ctx, r.st); err != nil {
			return err
		}
	} else {
		r.out.StartLoad(l.At)
	}
	l := r.st.Load
	if r.out.Wants(appkit.PrincipalsTable) {
		if err := r.first(ctx); err != nil {
			return err
		}
	}
	for _, id := range r.ids() {
		if slices.Contains(l.Done, id) || r.st.Drives[id] == nil { // a drive that appeared since: follow finds it
			continue
		}
		if l.Drive != id {
			l.Drive, l.Page = id, ""
			if err := r.top(ctx, id); err != nil {
				return err
			}
		}
		for again := false; ; {
			items, next, err := r.Store.List(ctx, r.drives[id], l.Page)
			if errors.Is(err, ErrPage) && l.Page != "" && !again {
				l.Page, again = "", true
				continue
			}
			if err != nil {
				return err
			}
			if err := r.items(ctx, r.drives[id], items, both); err != nil {
				return err
			}
			for _, t := range tables {
				r.out.Progress(ctx, r.Schema, t, r.out.Sent[t], 0)
			}
			// Connections that were loaded before must not wait for this load.
			if time.Since(r.looked) >= r.Poll {
				if err := r.out.Aside(ctx, func() error { return r.look(ctx, time.Now().Add(r.Poll)) }); err != nil {
					return err
				}
			}
			if l.Page = next; next == "" {
				break
			}
			if err := r.save(ctx, false); err != nil {
				return err
			}
		}
		l.Done = append(l.Done, id)
		if err := r.save(ctx, true); err != nil {
			return err
		}
	}
	r.st.Load = nil
	return r.out.Loaded(ctx, r.st, tables...)
}

// first sends all people to the connections that have none yet.
func (r *Reader) first(ctx context.Context) error {
	for {
		list, _, ok, err := r.crowd.Take()
		if err != nil {
			return err
		}
		if ok {
			return r.st.People.Sync(ctx, r.out, list)
		}
		if err := r.crowd.Sleep(ctx, time.Second); err != nil {
			return err
		}
	}
}

// tick sends people and groups as soon as they were read. It is called in the middle of all long work.
func (r *Reader) tick(ctx context.Context) error {
	return r.crowd.Bring(ctx, r.out, &r.st.People, &r.st.Rights)
}

func (r *Reader) follow(ctx context.Context) error {
	// After a start everything is due: rights may have changed while nobody looked.
	var listed, again time.Time
	for {
		r.out.Now()
		now := time.Now()
		if now.Sub(listed) > 10*time.Minute {
			if !listed.IsZero() {
				if err := r.list(ctx); err != nil {
					return err
				}
			}
			listed = now
			if err := r.match(ctx); err != nil {
				return err
			}
		}
		end := now.Add(r.Poll)
		if err := r.look(ctx, end); err != nil {
			return err
		}
		if now.Sub(again) > 30*time.Minute {
			again = now
			if err := r.retry(ctx); err != nil {
				return err
			}
		}
		// With many drives or a slow system the looks may take all the time. The comparison must
		// still come to its end, because only it finds some deletes.
		until := end
		if least := time.Now().Add(r.Poll / 4); least.After(end) {
			until = least
		}
		if err := r.sweepFor(ctx, until); err != nil {
			return err
		}
		if err := r.save(ctx, false); err != nil {
			return err
		}
		for {
			if err := r.tick(ctx); err != nil {
				return err
			}
			left := time.Until(end)
			if left <= 0 {
				break
			}
			if err := r.crowd.Sleep(ctx, left); err != nil {
				return err
			}
		}
	}
}

// look reads the change feeds of all drives. What takes rights away is sent before anything that
// takes long: first the rights of the items that changed, then those below changed folders,
// then content for as long as there is time.
func (r *Reader) look(ctx context.Context, end time.Time) error {
	if err := r.tick(ctx); err != nil {
		return err
	}
	from, ids := time.Now(), r.ids()
	r.looked = from
	pages, failed := make([]Page, len(ids)), make([]error, len(ids))
	var g errgroup.Group
	g.SetLimit(8)
	for i, id := range ids {
		if ds := r.st.Drives[id]; ds != nil {
			g.Go(func() error {
				failed[i] = appkit.Calm(func() (err error) { pages[i], err = r.Store.Changes(ctx, r.drives[id], ds.Token); return err })()
				return nil
			})
		}
	}
	_ = g.Wait()
	for i, id := range ids {
		if r.st.Drives[id] == nil {
			continue
		}
		if err := r.changes(ctx, r.drives[id], pages[i], failed[i]); err != nil {
			return err
		}
	}
	if err := r.allTops(ctx); err != nil {
		return err
	}
	if err := r.ended(ctx); err != nil {
		return err
	}
	if err := r.walk(ctx, end); err != nil {
		return err
	}
	if err := r.out.Flush(ctx); err != nil {
		return err
	}
	if r.st.Rights.Waiting = len(r.st.Walks); len(r.st.Walks) == 0 {
		if r.st.Rights.Items == nil {
			r.st.Rights.Items = &appkit.Pulse{}
		}
		r.st.Rights.Items.Done(from)
	}
	if err := r.save(ctx, false); err != nil {
		return err
	}
	// A third of the time is left for the comparisons.
	return r.texts(ctx, end.Add(-r.Poll/3))
}

// match begins with drives that are new, and removes the files of drives that are gone.
func (r *Reader) match(ctx context.Context) error {
	for _, id := range r.ids() {
		if r.st.Drives[id] == nil {
			token, err := r.Store.Start(ctx, r.drives[id])
			if err != nil {
				return err
			}
			r.st.Drives[id] = &driveState{Token: token, New: true}
		}
	}
	for id, ds := range r.st.Drives {
		if _, ok := r.drives[id]; ok {
			continue
		}
		slog.Info("a drive is gone or no longer chosen; its files are removed", "files", ds.Known.Len())
		for _, key := range ds.Known.All() {
			if err := r.drop(ctx, ds, key); err != nil {
				return err
			}
		}
		delete(r.st.Drives, id)
		delete(r.sweeps, id)
	}
	return nil
}

func (r *Reader) changes(ctx context.Context, d Drive, page Page, err error) error {
	ds := r.st.Drives[d.ID]
	for {
		if errors.Is(err, ErrExpired) {
			slog.Warn("the change feed of a drive no longer reaches back far enough; everything in it is compared")
			token, err := r.Store.Start(ctx, d)
			if err != nil {
				return err
			}
			ds.Token, ds.New = token, true
			delete(r.sweeps, d.ID)
			return nil
		}
		if err != nil {
			return err
		}
		if err := r.items(ctx, d, page.Items, rights|feed); err != nil {
			return err
		}
		if err := r.later(ds, page.Items); err != nil {
			return err
		}
		for _, key := range page.Gone {
			if ds.Folders.Has(key) {
				// We may not be told what was in it, so look soon which files are gone.
				ds.Folders.Remove(key)
				r.quick[d.ID] = true
			}
			if err := r.drop(ctx, ds, key); err != nil {
				return err
			}
		}
		if ds.Token = page.Next; !page.More {
			return nil
		}
		if err := r.save(ctx, false); err != nil {
			return err
		}
		page, err = r.Store.Changes(ctx, d, ds.Token)
	}
}

// drop removes a file and its rights at the destination, unless it now belongs to another drive.
func (r *Reader) drop(ctx context.Context, ds *driveState, key string) error {
	ds.Known.Remove(key)
	ds.Later.Remove(key)
	ds.Unread.Remove(key)
	for _, other := range r.st.Drives {
		if other != ds && other.Known.Has(key) {
			return nil
		}
	}
	delete(r.st.Again, key)
	delete(r.st.Ends, key)
	if err := r.out.Delete(ctx, FilesTable, map[string]any{"item_id": key}); err != nil {
		return err
	}
	return r.out.DeleteAccess(ctx, FilesTable, key)
}

// save stores the state. With many files it is large, so it is then stored less often; what is
// read twice after a restart does no harm.
func (r *Reader) save(ctx context.Context, now bool) error {
	n := 0
	r.st.Texts = map[string]int{}
	for _, ds := range r.st.Drives {
		if r.out.Copied(FilesTable) {
			r.st.Texts["files"] += ds.Known.Len()
			r.st.Texts["waiting"] += ds.Later.Len()
			for _, key := range ds.Unread.Some(ds.Unread.Len()) {
				r.st.Texts[ds.Unread.Get(key)]++
			}
		}
		n += ds.Known.Len() + ds.Folders.Len() + ds.Later.Len()
	}
	if wait := min(time.Duration(n/20_000)*15*time.Second, 5*time.Minute); !now && time.Since(r.saved) < wait {
		return r.out.Flush(ctx)
	}
	r.saved = time.Now()
	return r.out.Save(ctx, r.st)
}
