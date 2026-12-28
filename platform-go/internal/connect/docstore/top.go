package docstore

import (
	"context"
	"slices"

	"golang.org/x/sync/errgroup"

	"dcraft/platform/internal/connect/appkit"
)

// topsAtOnce is how many drives are asked in one round. With more of them they take turns: small
// tenants of Microsoft may ask for the rights of only about 240 items a minute.
const topsAtOnce = 50

// allTops asks who may see whole drives, the ones that waited longest first.
func (r *Reader) allTops(ctx context.Context) error {
	if _, ok := r.Store.(topped); !ok || !r.out.Copied(appkit.AccessTable) {
		return nil
	}
	ids := r.ids()
	if len(ids) > topsAtOnce {
		from := r.turn % len(ids)
		r.turn += topsAtOnce
		ids = slices.Concat(ids[from:], ids[:from])[:topsAtOnce]
	}
	ids = slices.DeleteFunc(ids, func(id string) bool { return r.st.Drives[id] == nil })
	found := make([]string, len(ids))
	folders := make([]Item, len(ids))
	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(atOnce)
	for i, id := range ids {
		it, known := r.tops[id]
		g.Go(appkit.Calm(func() (err error) {
			folders[i], found[i], err = r.topOf(gctx, r.drives[id], it, known)
			return err
		}))
	}
	if err := g.Wait(); err != nil {
		return err
	}
	for i, id := range ids {
		r.tops[id] = folders[i]
		// Without a mark a full comparison is still to come, see top.
		if ds := r.st.Drives[id]; folders[i].Key != "" && ds.Folders.Has(folders[i].Key) {
			it := folders[i]
			it.Quiet = true
			if err := r.folder(r.drives[id], ds, it, found[i], rights|feed); err != nil {
				return err
			}
		}
	}
	return nil
}

func (r *Reader) topOf(ctx context.Context, d Drive, it Item, known bool) (Item, string, error) {
	if !known {
		var err error
		if it, err = r.Store.(topped).Top(ctx, d); err != nil || it.Key == "" {
			return it, "", err
		}
		it.Folder = true
	}
	if it.Key == "" {
		return it, "", nil
	}
	o, err := r.inspect(ctx, it, rights)
	return it, markOf(o.access), err
}

// top notes who may see a whole drive before everything in it is listed.
func (r *Reader) top(ctx context.Context, id string) error {
	if _, ok := r.Store.(topped); !ok || !r.out.Copied(appkit.AccessTable) {
		return nil
	}
	known, there := r.tops[id]
	it, mark, err := r.topOf(ctx, r.drives[id], known, there)
	if err != nil {
		return err
	}
	if r.tops[id] = it; it.Key == "" {
		return nil
	}
	ds := r.st.Drives[id]
	if before := ds.Folders.Get(it.Key); before == "" {
		return ds.Folders.Set(it.Key, firm+mark) // everything in it is read after this
	}
	it.Quiet = true
	return r.folder(r.drives[id], ds, it, mark, rights|feed)
}
