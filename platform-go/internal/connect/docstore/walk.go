package docstore

import (
	"context"
	"slices"
	"time"

	"golang.org/x/sync/errgroup"

	"dcraft/platform/internal/connect/appkit"
)

// walk brings the change of a folder to everything below it. It is stored, so that a restart in
// the middle leaves no file with the old rights.
type walk struct {
	Drive string  `json:"drive"`
	Root  string  `json:"root"`
	Gone  bool    `json:"gone,omitempty"` // the folder is in the bin: its files are removed
	Begun bool    `json:"begun,omitempty"`
	Late  bool    `json:"late,omitempty"` // found by a comparison, which reads the files too: others go first
	Open  []place `json:"open"`           // folders that were not looked into yet
}

type place struct {
	Key string `json:"key"`
	ID  string `json:"id"`
}

func (r *Reader) queue(d Drive, folder Item, gone, late bool) {
	for _, w := range r.st.Walks {
		if !w.Begun && w.Drive == d.ID && w.Root == folder.Key && w.Gone == gone {
			w.Late = w.Late && late
			return // it will see this change too
		}
	}
	r.st.Walks = append(r.st.Walks, &walk{Drive: d.ID, Root: folder.Key, Gone: gone, Late: late, Open: []place{{Key: folder.Key, ID: folder.ID}}})
}

// walk goes on with the folders that wait, at least one, until the time is over.
func (r *Reader) walk(ctx context.Context, end time.Time) error {
	for n := 0; len(r.st.Walks) > 0 && (n == 0 || time.Now().Before(end)); n++ {
		at := max(0, slices.IndexFunc(r.st.Walks, func(w *walk) bool { return !w.Late }))
		w := r.st.Walks[at]
		d, ok := r.drives[w.Drive]
		if !ok || r.st.Drives[w.Drive] == nil || len(w.Open) == 0 {
			r.st.Walks = slices.Delete(r.st.Walks, at, at+1)
			continue
		}
		last := len(w.Open) - 1
		next := w.Open[last]
		inside, err := r.inside(ctx, d, next, w.Gone)
		if err != nil {
			return err
		}
		w.Begun, w.Open = true, append(w.Open[:last], inside...)
	}
	return nil
}

// inside handles what is directly in a folder and returns the folders in it. The content did not
// change, so it is not read. The rights of the folders in it are noted before their content is
// looked at, see firm.
func (r *Reader) inside(ctx context.Context, d Drive, folder place, gone bool) (deeper []place, err error) {
	ds := r.st.Drives[d.ID]
	for page := ""; ; {
		items, more, err := r.Store.Children(ctx, Item{Key: folder.Key, ID: folder.ID, Drive: d.ID, Folder: true}, page)
		if appkit.Status(err) == 404 {
			return nil, nil // the folder itself went away; the feed tells about it
		}
		if err != nil {
			return nil, err
		}
		var files, folders []Item
		for _, it := range items {
			switch {
			case it.Folder:
				if gone {
					ds.Folders.Remove(it.Key)
				} else if it.Trashed {
					continue
				} else {
					folders = append(folders, it)
				}
				deeper = append(deeper, place{Key: it.Key, ID: it.ID})
			case gone:
				if err := r.drop(ctx, ds, it.Key); err != nil {
					return nil, err
				}
			case !it.Trashed:
				files = append(files, it)
			}
		}
		if err := r.items(ctx, d, append(folders, files...), rights|below); err != nil {
			return nil, err
		}
		if page = more; page == "" {
			return deeper, nil
		}
	}
}

// ended reads the rights again of files with an entry that has ended by now.
func (r *Reader) ended(ctx context.Context) error {
	now := time.Now().Unix()
	for key, at := range r.st.Ends {
		if at > now {
			continue
		}
		delete(r.st.Ends, key)
		for _, id := range r.ids() {
			if ds := r.st.Drives[id]; ds == nil || !ds.Known.Has(key) {
				continue
			}
			it, there, err := r.Store.Find(ctx, r.drives[id], key)
			if err != nil {
				return err
			}
			if !there || it.Trashed {
				err = r.drop(ctx, r.st.Drives[id], key)
			} else {
				err = r.items(ctx, r.drives[id], []Item{it}, rights)
			}
			if err != nil {
				return err
			}
		}
	}
	return nil
}

// later notes files whose content must be read.
func (r *Reader) later(ds *driveState, items []Item) error {
	if !r.out.Copied(FilesTable) {
		return nil
	}
	for _, it := range items {
		if !it.Folder && !it.Trashed {
			if err := ds.Later.Add(it.Key); err != nil {
				return err
			}
		}
	}
	return nil
}

// texts reads the content of files that wait for it. Each file is asked for again, because it
// may have changed or gone since it was noted.
func (r *Reader) texts(ctx context.Context, end time.Time) error {
	for _, id := range r.ids() {
		ds := r.st.Drives[id]
		for n := 0; ds != nil && ds.Later.Len() > 0 && (n == 0 || time.Now().Before(end)); n++ {
			keys := ds.Later.Some(2 * atOnce)
			found, there := make([]Item, len(keys)), make([]bool, len(keys))
			g, gctx := errgroup.WithContext(ctx)
			g.SetLimit(atOnce)
			for i, key := range keys {
				g.Go(appkit.Calm(func() (err error) {
					found[i], there[i], err = r.Store.Find(gctx, r.drives[id], key)
					return err
				}))
			}
			if err := g.Wait(); err != nil {
				return err
			}
			var items []Item
			for i, key := range keys {
				if there[i] && !found[i].Trashed && !found[i].Folder {
					items = append(items, found[i])
				} else if err := r.drop(ctx, ds, key); err != nil {
					return err
				}
			}
			if err := r.items(ctx, r.drives[id], items, text); err != nil {
				return err
			}
			if err := r.save(ctx, false); err != nil {
				return err
			}
		}
	}
	return nil
}
