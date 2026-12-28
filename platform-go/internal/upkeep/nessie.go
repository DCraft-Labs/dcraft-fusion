package upkeep

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"dcraft/platform/internal/contract"
	"dcraft/platform/internal/lake"
)

const deleteBatch = 1000

// sweep removes files that a Nessie catalog no longer needs. Nessie writes one metadata file per version of
// a table, and branches, tags and old commits point to them. A file stays when a version uses it that
//   - a branch or tag shows,
//   - a commit of the last keep_days names, on any branch or tag,
//   - was made in the last keep_days, or was the current one when they began,
//   - is one of the newest keep_snapshots.
//
// Files younger than orphanAge always stay. Whatever cannot be read stops the job before it deletes anything.
type sweep struct {
	t       *lake.Table
	n       *lake.Nessie
	history *lake.NessieHistory
	since   time.Time
	folder  string
	ids     map[string]bool // Nessie's ids of this table; a table registered twice has two
	reach   *reach
	files   []stored
	seen    map[lake.NessieRef]bool

	// For tests.
	age          time.Duration
	beforeDelete func()
}

func (h *handlers) sweepNessie(ctx context.Context, job *contract.Job, cfg settings, t *lake.Table) (any, error) {
	s, err := newSweep(ctx, t, &h.history, cfg)
	if err != nil {
		return nil, err
	}
	res := &removedResult{}
	if err := s.delete(ctx, s.unused(), res); err != nil {
		return res, fmt.Errorf("%d files were removed, then it stopped: %w", res.Files, err)
	}
	if s.reach.gone > 0 {
		res.Notes = append(res.Notes, fmt.Sprintf("%d old versions could not be read any more", s.reach.gone))
	}
	if t, err = t.Reload(ctx); err != nil {
		return res, err
	}
	return res, h.saveStats(ctx, job, t, cfg)
}

// newSweep finds out what is in the folder and what of it is used. It changes nothing.
func newSweep(ctx context.Context, t *lake.Table, history *lake.NessieHistory, cfg settings) (*sweep, error) {
	n, err := t.Settings.Nessie()
	if err != nil {
		return nil, err
	}
	store, err := t.Table.FS(ctx)
	if err != nil {
		return nil, err
	}
	s := &sweep{t: t, n: n, history: history, since: time.Now().Add(-time.Duration(cfg.KeepDays) * 24 * time.Hour),
		folder: strings.TrimRight(lake.Place(t.Metadata().Location()), "/"), ids: map[string]bool{}, reach: newReach(store), seen: map[lake.NessieRef]bool{}, age: orphanAge}
	if !strings.Contains(s.folder, "/") {
		return nil, permanentf("the table has no folder of its own, so its unused files cannot be told from others")
	}
	if s.files, err = filesOf(ctx, store, t.Metadata().Location()); err != nil {
		return nil, err
	}
	if err := ownFolder(ctx, store, t, s.files); err != nil {
		return nil, err
	}
	// The branches are read after the files: a file that is not in the list is never deleted.
	refs, err := n.Refs(ctx)
	if err != nil {
		return nil, err
	}
	if err := s.findIDs(ctx, refs); err != nil {
		return nil, err
	}
	if err := s.follow(ctx, refs); err != nil {
		return nil, err
	}
	return s, s.reach.versions(ctx, s.recent(cfg.KeepSnapshots), false)
}

func (s *sweep) findIDs(ctx context.Context, refs []lake.NessieRef) error {
	branch, err := s.n.Branch(ctx)
	if err != nil {
		return err
	}
	i := slices.IndexFunc(refs, func(r lake.NessieRef) bool { return r.Name == branch })
	if i < 0 {
		return fmt.Errorf("the Nessie server does not list branch %s", branch)
	}
	tables, err := s.n.Tables(ctx, refs[i])
	if err != nil {
		return err
	}
	for _, t := range tables {
		if slices.Equal(t.Name, s.t.Identifier()) {
			s.ids[t.ID] = true
			return nil
		}
	}
	return permanentf("the Nessie server does not list table %s on branch %s", strings.Join(s.t.Identifier(), "."), branch)
}

func (s *sweep) inside(path string) bool { return strings.HasPrefix(lake.Place(path), s.folder+"/") }

// follow protects what branches and tags show that were not seen like this before, and what their
// recent commits name.
func (s *sweep) follow(ctx context.Context, refs []lake.NessieRef) error {
	var heads []string
	var fresh []lake.NessieRef
	for _, ref := range refs {
		if s.seen[ref] {
			continue
		}
		fresh = append(fresh, ref)
		tables, err := s.n.Tables(ctx, ref)
		if err != nil {
			return err
		}
		for _, t := range tables {
			// The id stays when a table is renamed. A table registered a second time gets a new one, but shares the folder.
			if s.ids[t.ID] || s.inside(t.Metadata) {
				heads = append(heads, t.Metadata)
			}
		}
	}
	if len(fresh) == 0 {
		return nil
	}
	slices.Sort(heads)
	if err := s.reach.versions(ctx, slices.Compact(heads), true); err != nil {
		return fmt.Errorf("a branch or tag shows a version that cannot be read, so nothing is deleted: %w", err)
	}
	named, err := s.history.Named(ctx, s.n, fresh, s.since)
	if err != nil {
		return err
	}
	var old []string
	for _, f := range s.files {
		if f.isMetadata() && named(lake.Place(f.path)) {
			old = append(old, f.path)
		}
	}
	if err := s.reach.versions(ctx, old, false); err != nil {
		return err
	}
	for _, ref := range fresh {
		s.seen[ref] = true
	}
	return nil
}

// recent lists the versions that stay because of their age or number.
func (s *sweep) recent(newest int) (out []string) {
	var all []stored
	for _, f := range s.files {
		if f.isMetadata() {
			all = append(all, f)
		}
	}
	slices.SortFunc(all, func(a, b stored) int { return cmp.Or(b.at.Compare(a.at), cmp.Compare(b.path, a.path)) })
	for i, f := range all {
		out = append(out, f.path)
		if i+1 >= newest && f.at.Before(s.since) { // this one was current when the time began
			break
		}
	}
	return out
}

// unused lists what may go: data first, the metadata of old versions last. When the job dies in between,
// the next run finds the rest, because it starts from the folder and not from the versions.
func (s *sweep) unused() []stored {
	var out []stored
	limit := time.Now().Add(-s.age)
	for _, f := range s.files {
		if f.at.Before(limit) && known(f.path) && s.inside(f.path) && !s.reach.has(f.path) {
			out = append(out, f)
		}
	}
	slices.SortStableFunc(out, func(a, b stored) int { return cmp.Compare(depth(a), depth(b)) })
	return out
}

// known says whether writers of Iceberg tables make files like this. Others are somebody's own.
func known(path string) bool {
	for _, end := range []string{".parquet", ".avro", ".orc", ".puffin", ".stats", ".metadata.json", ".metadata.json.gz"} {
		if strings.HasSuffix(path, end) {
			return true
		}
	}
	return false
}

func depth(f stored) int {
	switch {
	case f.isMetadata():
		return 2
	case strings.HasSuffix(f.path, ".avro"):
		return 1
	}
	return 0
}

func (s *sweep) delete(ctx context.Context, files []stored, res *removedResult) error {
	for batch := range slices.Chunk(files, deleteBatch) {
		if s.beforeDelete != nil {
			s.beforeDelete()
		}
		// Somebody may have made a branch from an old commit, or moved one back, since we looked.
		refs, err := s.n.Refs(ctx)
		if err != nil {
			return err
		}
		if err := s.follow(ctx, refs); err != nil {
			return err
		}
		sizes := map[string]int64{}
		versions := 0
		for _, f := range batch {
			if !s.reach.has(f.path) {
				sizes[f.path] = f.size
				if f.isMetadata() {
					versions++
				}
			}
		}
		if len(sizes) == 0 {
			continue
		}
		if err := deleteAll(ctx, s.t, sizes, res); err != nil {
			return err
		}
		res.Snapshots += versions
	}
	return nil
}
