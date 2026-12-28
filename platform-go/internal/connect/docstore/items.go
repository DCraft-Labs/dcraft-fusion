package docstore

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"hash/fnv"
	"slices"
	"strings"

	"golang.org/x/sync/errgroup"

	"dcraft/platform/internal/connect/appkit"
	"dcraft/platform/internal/connect/doctext"
)

const atOnce = 6 // files that are read at the same time

// what is wanted of items.
const (
	rights = 1 << iota
	text
	feed  // the change feed names them, so a changed folder concerns everything below
	below // found by a walk, which goes on into the folders
	both  = rights | text
)

// outcome is what was read about one item.
type outcome struct {
	access appkit.Access
	text   doctext.Result
	again  bool // the system failed; try later
}

// items sends a page of items.
func (r *Reader) items(ctx context.Context, d Drive, items []Item, what int) error {
	items = lastOnly(items)
	if err := r.note(ctx, r.st.Drives[d.ID], items, what); err != nil {
		return err
	}
	for len(items) > 0 {
		n := min(len(items), 2*atOnce)
		if err := r.some(ctx, d, items[:n], what); err != nil {
			return err
		}
		if err := r.tick(ctx); err != nil {
			return err
		}
		items = items[n:]
	}
	return nil
}

// note stores which files are about to be sent for the first time. Without that, a file that goes
// away while the service is stopped could stay at the destination, because nobody knows about it.
func (r *Reader) note(ctx context.Context, ds *driveState, items []Item, what int) error {
	var fresh []Item
	for _, it := range items {
		if !it.Folder && !it.Trashed && !ds.Known.Has(it.Key) {
			if err := ds.Known.Add(it.Key); err != nil {
				return err
			}
			fresh = append(fresh, it)
		}
	}
	if len(fresh) == 0 {
		return nil
	}
	if what&text == 0 {
		if err := r.later(ds, fresh); err != nil {
			return err
		}
	}
	return r.save(ctx, false)
}

// lastOnly keeps the last mention of every item, which is the newest one.
func lastOnly(items []Item) []Item {
	at := map[string]int{}
	for i, it := range items {
		at[it.Key] = i
	}
	out := make([]Item, 0, len(at))
	for i, it := range items {
		if at[it.Key] == i {
			out = append(out, it)
		}
	}
	return out
}

func (r *Reader) some(ctx context.Context, d Drive, items []Item, what int) error {
	found := make([]outcome, len(items))
	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(atOnce)
	failed := make([]error, len(items))
	for i, it := range items {
		if it.Trashed {
			continue
		}
		g.Go(appkit.Calm(func() error {
			found[i], failed[i] = r.inspect(gctx, it, what)
			return failed[i]
		}))
	}
	if err := g.Wait(); err != nil {
		return err
	}
	ds := r.st.Drives[d.ID]
	for i, it := range items {
		o := found[i]
		switch {
		case it.Trashed:
			if it.Folder {
				ds.Folders.Remove(it.Key)
				r.queue(d, it, true, false)
				continue
			}
			if err := r.drop(ctx, ds, it.Key); err != nil {
				return err
			}
		case it.Folder:
			if what&rights == 0 {
				continue
			}
			if err := r.folder(d, ds, it, markOf(o.access), what); err != nil {
				return err
			}
		default:
			if err := r.send(ctx, d, ds, it, o, what); err != nil {
				return err
			}
		}
	}
	return nil
}

// firm in front of a mark says that everything below the folder was read, or will be read by a
// walk, after the folder had these rights. A mark without it comes from a listing: files that were
// listed before the folder may still have what it gave before.
const firm = "="

// folder notes the rights of a folder and decides whether everything below must be read again.
func (r *Reader) folder(d Drive, ds *driveState, it Item, mark string, what int) error {
	before := ds.Folders.Get(it.Key)
	same := strings.TrimPrefix(before, firm) == mark
	switch {
	case what&below != 0:
		mark = firm + mark
	case what&feed != 0:
		if !same || !it.Quiet && before != firm+mark {
			r.queue(d, it, false, false)
			before = firm
		}
		if strings.HasPrefix(before, firm) {
			mark = firm + mark
		}
	case before != "" && !same: // the feed did not tell, or not yet
		r.queue(d, it, false, true)
		mark = firm + mark
	}
	return ds.Folders.Set(it.Key, mark)
}

func (r *Reader) send(ctx context.Context, d Drive, ds *driveState, it Item, o outcome, what int) error {
	if err := ds.Known.Add(it.Key); err != nil {
		return err
	}
	delete(r.st.Again, it.Key)
	if r.faults++; !o.again { // a service that does not answer is not counted: rights must go on
		r.faults = 0
	} else if r.faults > 20 { // not one odd file: the system is down
		return errors.New("the system fails for every file. They are read again later")
	}
	if o.again {
		if len(r.st.Again) >= maxAgain {
			return errors.New("the system fails for too many files. They will be read again later")
		}
		r.st.Again[it.Key] = d.ID
	}
	if what&rights != 0 {
		if delete(r.st.Ends, it.Key); !o.access.Until.IsZero() {
			r.st.Ends[it.Key] = o.access.Until.Unix()
		}
	}
	if what&rights != 0 && r.out.Wants(appkit.AccessTable) {
		o.access.Table, o.access.ID = FilesTable, it.Key
		if err := r.out.PutAccess(ctx, o.access); err != nil {
			return err
		}
	}
	if what&text == 0 {
		return nil
	}
	ds.Later.Remove(it.Key)
	if !r.out.Wants(FilesTable) {
		return nil
	}
	if ds.Unread.Remove(it.Key); o.text.State != doctext.Read {
		if err := ds.Unread.Set(it.Key, o.text.State); err != nil {
			return err
		}
	}
	return r.out.Put(ctx, FilesTable, d.row(it, o.text))
}

// inspect reads rights and content of one item.
func (r *Reader) inspect(ctx context.Context, it Item, what int) (o outcome, err error) {
	if what&rights != 0 && r.out.Copied(appkit.AccessTable) {
		o.access, err = r.Store.Rights(ctx, it)
		switch {
		case err == nil:
		case appkit.Status(err) == 401, appkit.Setup(err):
			return o, err
		case appkit.Lasting(err):
			o.access = appkit.Hidden("the source did not let us read who may see this file")
		case appkit.Status(err) >= 500:
			o.access, o.again = appkit.Hidden("the source failed when asked who may see this file. It is tried again"), true
		default:
			return o, err
		}
	}
	if what&text == 0 || it.Folder || !r.out.Wants(FilesTable) {
		return o, nil
	}
	o.text, err = r.Store.Text(ctx, it)
	switch {
	case err == nil:
	case appkit.Status(err) == 401, appkit.Setup(err):
		return o, err
	case errors.Is(err, appkit.ErrTooLarge):
		o.text = doctext.Result{State: doctext.TooLarge, Note: "the file is larger than the limit of this source"}
	case appkit.Lasting(err):
		o.text = doctext.Result{State: doctext.Failed, Note: "the source did not let us download this file"}
	case appkit.Status(err) >= 500:
		o.text, o.again = doctext.Result{State: doctext.Failed, Note: "the source failed to give the content. It is tried again"}, true
	default:
		return o, err
	}
	return o, nil
}

// markOf is a short mark of who may see a folder. When it is the same as before, nothing that
// the items below inherit has changed.
func markOf(a appkit.Access) string {
	raw, _ := json.Marshal([]any{a.State, a.Readers, a.LimitedTo})
	h := fnv.New64a()
	_, _ = h.Write(raw)
	return base64.RawStdEncoding.EncodeToString(h.Sum(nil))
}

// retry reads items again for which the system failed before.
func (r *Reader) retry(ctx context.Context) error {
	if err := r.readAgain(doctext.ServiceFailed); err != nil {
		return err
	}
	for key, id := range r.st.Again {
		d, ok := r.drives[id]
		if !ok {
			delete(r.st.Again, key)
			continue
		}
		if err := r.check(ctx, d, key); err != nil {
			return err
		}
	}
	return nil
}

// readAgain puts files without a text among those whose content is still to be read. They are read
// between two looks at the change feeds, so rights do not wait for them.
func (r *Reader) readAgain(states ...string) error {
	for _, ds := range r.st.Drives {
		for _, key := range ds.Unread.Some(ds.Unread.Len()) {
			if slices.Contains(states, ds.Unread.Get(key)) {
				if err := ds.Later.Add(key); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

// services notices that a person named a service, or another one, for pictures and recordings.
// Without a service everything stays as it is.
func (r *Reader) services(ctx context.Context) error {
	mark := doctext.MarkOf(ctx)
	if mark == "" || mark == r.st.Services {
		return nil
	}
	r.st.Services = mark
	return r.readAgain(doctext.NoText, doctext.Partly, doctext.Unsupported, doctext.ServiceFailed)
}

// check asks for one item and sends or removes it.
func (r *Reader) check(ctx context.Context, d Drive, key string) error {
	it, there, err := r.Store.Find(ctx, d, key)
	if err != nil {
		return err
	}
	if !there || it.Trashed {
		return r.drop(ctx, r.st.Drives[d.ID], key)
	}
	return r.items(ctx, d, []Item{it}, both)
}
