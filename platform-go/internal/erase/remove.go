package erase

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"slices"
	"strings"
	"time"

	"golang.org/x/sync/errgroup"
)

// settleTime: a file nobody refers to may belong to a commit that is still running somewhere else.
// It is a variable only so that tests need not wait.
var settleTime = 10 * time.Minute

const namesKept = 200

// leftover is a file outside every snapshot that leads to the person.
type leftover struct {
	path     string
	manifest bool
	wait     time.Time // do not delete before; zero when a snapshot used the file until now
}

// references is everything the remaining snapshots use.
type references struct{ files, manifests, names map[string]bool }

func (t *task) references(ctx context.Context) (*references, error) {
	all, err := t.inv.snapshots(ctx, t.table.Metadata().Snapshots())
	if err != nil {
		return nil, err
	}
	r := &references{files: map[string]bool{}, manifests: map[string]bool{}, names: map[string]bool{}}
	for _, ms := range all {
		for _, m := range ms {
			r.manifests[key(m.path)] = true
			r.names[base(m.path)] = true
			for _, u := range m.uses {
				if u.live {
					r.files[key(u.path)] = true
					r.names[base(u.path)] = true
				}
			}
		}
	}
	return r, nil
}

// leftovers finds dirty files no snapshot uses: those of snapshots seen by this job, and
// those lying in the table's folder, such as files of commits that failed long ago.
func (t *task) leftovers(ctx context.Context, refs *references) (found []leftover, listed bool, unreadable int, err error) {
	seen := map[string]bool{}
	for _, m := range t.inv.all() {
		if !refs.manifests[key(m.path)] {
			hit, err := t.anyHolds(ctx, []*manifest{{uses: asGone(m.uses)}})
			if err != nil {
				return nil, false, 0, err
			}
			if hit {
				seen[key(m.path)] = true
				found = append(found, leftover{path: m.path, manifest: true})
			}
		}
		for _, u := range m.uses {
			c, ok := t.files.known(u.path)
			if ok && c.dirty() && !refs.files[key(u.path)] && !seen[key(u.path)] {
				seen[key(u.path)] = true
				found = append(found, leftover{path: u.path})
			}
		}
	}
	if t.table.Settings.CleansItself() {
		return found, false, 0, nil // its storage cannot be listed or cleaned by us
	}
	data, meta, listed, err := list(ctx, t.fs, t.table.Metadata())
	if err != nil {
		return nil, false, 0, err
	}
	results := make([]int8, len(data)+len(meta)) // 1 dirty, 2 unreadable
	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(filesAtOnce)
	for i, f := range data {
		if refs.files[key(f.path)] || seen[key(f.path)] {
			continue
		}
		g.Go(func() error {
			format, ok := formatOf(f.path)
			if !ok {
				results[i] = 2
				return nil
			}
			c, err := t.files.check(gctx, f.path, format)
			if err != nil {
				results[i] = 2
			} else if c.dirty() {
				results[i] = 1
			}
			return gctx.Err()
		})
	}
	for i, f := range meta {
		if refs.manifests[key(f.path)] || seen[key(f.path)] || !strings.HasSuffix(f.path, ".avro") {
			continue
		}
		g.Go(func() error {
			m, err := t.inv.orphanManifest(gctx, f.path)
			if errors.Is(err, fs.ErrNotExist) || (err == nil && m == nil) {
				return gctx.Err()
			}
			hit := false
			if err == nil {
				hit, err = t.anyHolds(gctx, []*manifest{{uses: asGone(m.uses)}})
			}
			if err != nil {
				results[len(data)+i] = 2
			} else if hit {
				results[len(data)+i] = 1
			}
			return gctx.Err()
		})
	}
	if err := g.Wait(); err != nil {
		return nil, false, 0, err
	}
	for i, r := range results {
		f, isManifest := stored{}, i >= len(data)
		if isManifest {
			f = meta[i-len(data)]
		} else {
			f = data[i]
		}
		switch r {
		case 1:
			found = append(found, leftover{path: f.path, manifest: isManifest, wait: f.modified.Add(settleTime)})
		case 2:
			unreadable++
		}
	}
	return found, listed, unreadable, nil
}

// asGone lets entries of manifests nobody uses point at files that no longer exist.
func asGone(uses []fileUse) []fileUse {
	out := slices.Clone(uses)
	for i := range out {
		out[i].live = false
	}
	return out
}

func (v *inventory) all() []*manifest {
	v.mu.Lock()
	defer v.mu.Unlock()
	out := make([]*manifest, 0, len(v.seen))
	for _, m := range v.seen {
		out = append(out, m)
	}
	return out
}

// deleteFiles removes the old files. Only files outside every remaining snapshot are touched.
func (t *task) deleteFiles(ctx context.Context, out *outcome) error {
	refs, err := t.references(ctx)
	if err != nil {
		return err
	}
	found, listed, unreadable, err := t.leftovers(ctx, refs)
	if err != nil {
		return err
	}
	out.FolderListed, out.FolderUnreadable = listed, unreadable
	if len(found) == 0 {
		return nil
	}
	var until time.Time
	for _, f := range found {
		if f.wait.After(until) {
			until = f.wait
		}
	}
	if wait := time.Until(until); wait > 0 {
		slog.Info("waiting before deleting young files that no snapshot uses", "job", t.job.ID, "wait", wait.Round(time.Second))
		select {
		case <-ctx.Done():
			return context.Cause(ctx)
		case <-time.After(min(wait, settleTime)):
		}
	}
	// Look once more: a commit may have started to use one of them.
	if err := t.stillAllowed(ctx); err != nil {
		return err
	}
	if _, err := t.refuseNessieRefs(ctx); err != nil {
		return err
	}
	if err := t.reload(ctx); err != nil {
		return err
	}
	if refs, err = t.references(ctx); err != nil {
		return err
	}
	var gone []string
	var failed error
	for _, f := range found {
		if refs.files[key(f.path)] || refs.manifests[key(f.path)] || refs.names[base(f.path)] {
			failed = errors.Join(failed, fmt.Errorf("file %s holds the person, but a snapshot uses it or a file of the same name", base(f.path)))
			continue
		}
		if err := t.fs.Remove(ctx, f.path); err != nil && !errors.Is(err, fs.ErrNotExist) {
			failed = errors.Join(failed, fmt.Errorf("delete %s: %w", base(f.path), err))
			continue
		}
		gone = append(gone, f.path)
		if f.manifest {
			out.ManifestsDeleted++
		} else {
			out.FilesDeleted++
		}
	}
	if len(gone) > 0 {
		names, digest := t.names(gone)
		err := t.record(ctx, "files_deleted", map[string]any{"data_files": out.FilesDeleted, "manifests": out.ManifestsDeleted,
			"names": names, "names_left_out": len(gone) - len(names), "paths_sha256": digest})
		failed = errors.Join(failed, err)
	}
	return failed
}

// names lists file names for the ledger, and a hash over all full paths.
func (t *task) names(paths []string) (names []string, digest string) {
	slices.Sort(paths)
	h := sha256.New()
	for _, p := range paths {
		h.Write([]byte(p + "\n"))
		if len(names) < namesKept && !t.who.in(base(p)) {
			names = append(names, base(p))
		}
	}
	return names, hex.EncodeToString(h.Sum(nil))
}
