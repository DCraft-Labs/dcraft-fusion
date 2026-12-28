package erase

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"maps"
	"math"
	"math/rand/v2"
	"slices"
	"strings"
	"time"

	"dcraft/platform/internal/worker"
	"github.com/apache/iceberg-go"
	iceio "github.com/apache/iceberg-go/io"
	"github.com/apache/iceberg-go/table"
	"github.com/google/uuid"
)

const commitAttempts = 40

// holds tells whether one manifest entry leads to the person: its file has their rows, or
// the file is already gone and only the entry's statistics still name them.
func (t *task) holds(ctx context.Context, u fileUse) (bool, error) {
	c, err := t.files.check(ctx, u.path, u.format)
	if err != nil {
		return false, err
	}
	if c.missing && u.live {
		return false, fmt.Errorf("the table refers to file %s, which does not exist", base(u.path))
	}
	return c.dirty() || (c.missing && (u.exact || u.similar)), nil
}

func (t *task) anyHolds(ctx context.Context, ms []*manifest) (bool, error) {
	for _, m := range ms {
		for _, u := range m.uses {
			if hit, err := t.holds(ctx, u); hit || err != nil {
				return hit, err
			}
		}
	}
	return false, nil
}

// dirtySnapshots returns the snapshots that refer to a file holding the person.
func (t *task) dirtySnapshots(ctx context.Context) (map[int64]bool, error) {
	all, err := t.inv.snapshots(ctx, t.table.Metadata().Snapshots())
	if err != nil {
		return nil, err
	}
	files := map[string]fileUse{}
	for _, ms := range all {
		for _, m := range ms {
			for _, u := range m.uses {
				files[key(u.path)] = u
			}
		}
	}
	if err := t.files.checkAll(ctx, slices.Collect(maps.Values(files))); err != nil {
		return nil, err
	}
	dirty := map[int64]bool{}
	for id, ms := range all {
		hit, err := t.anyHolds(ctx, ms)
		if err != nil {
			return nil, err
		}
		if hit {
			dirty[id] = true
		}
	}
	return dirty, nil
}

// blockingRefs are branches and tags, other than main, that keep a dirty snapshot alive.
func (t *task) blockingRefs(dirty map[int64]bool) []string {
	var names []string
	for name, ref := range t.table.Metadata().Refs() {
		if name != table.MainBranch && dirty[ref.SnapshotID] {
			names = append(names, name)
		}
	}
	slices.Sort(names)
	return names
}

// refuseRefs stops before anything is changed when a branch or tag would have to go.
func (t *task) refuseRefs(ctx context.Context) error {
	dirty, err := t.dirtySnapshots(ctx)
	if err != nil {
		return err
	}
	if names := t.blockingRefs(dirty); len(names) > 0 && !t.who.mayRemoveRefs {
		return worker.Permanent(fmt.Errorf("these branches or tags still hold the person: %s. Remove them, or allow the privacy module to remove them (erase_may_remove_refs)", strings.Join(names, ", ")))
	}
	return nil
}

// dropTombstones commits a snapshot whose manifests no longer mention the replaced files.
// An entry for a removed file keeps that file's smallest and largest values, which can be
// the person's. The rows of the table do not change.
func (t *task) dropTombstones(ctx context.Context) error {
	cat := t.table.Catalog()
	var last error
	for attempt := range commitAttempts {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return context.Cause(ctx)
			case <-time.After(50*time.Millisecond + rand.N(min(time.Duration(attempt)*200*time.Millisecond, 5*time.Second))):
			}
		}
		if err := t.reload(ctx); err != nil {
			return err
		}
		reqs, updates, written, err := t.stageWithoutTombstones(ctx)
		if err != nil || updates == nil {
			return err
		}
		if err = t.stillAllowed(ctx); err == nil {
			_, _, err = cat.CommitTable(ctx, t.table.Identifier(), reqs, updates)
		} else {
			t.removeAll(ctx, written)
			return err
		}
		if err == nil {
			return t.reload(ctx)
		}
		if !errors.Is(err, table.ErrCommitFailed) {
			return fmt.Errorf("commit cleaned manifests: %w", err)
		}
		t.removeAll(ctx, written)
		last = err
	}
	return fmt.Errorf("commit cleaned manifests: other writers won %d times in a row: %w", commitAttempts, last)
}

func (t *task) removeAll(ctx context.Context, paths []string) {
	for _, p := range paths {
		_ = t.fs.Remove(context.WithoutCancel(ctx), p)
	}
}

// stageWithoutTombstones writes the cleaned manifests. No updates means nothing to clean.
func (t *task) stageWithoutTombstones(ctx context.Context) (_ []table.Requirement, _ []table.Update, written []string, err error) {
	md, snap := t.table.Metadata(), t.table.CurrentSnapshot()
	if snap == nil {
		return nil, nil, nil, nil
	}
	defer func() {
		if err != nil {
			t.removeAll(ctx, written)
		}
	}()
	list, err := snap.Manifests(ctx, t.fs)
	if err != nil {
		return nil, nil, nil, err
	}
	store, ok := t.fs.(iceio.WriteFileIO)
	if !ok {
		return nil, nil, nil, worker.Permanent(errors.New("the table's storage is read-only"))
	}
	where, err := t.table.LocationProvider()
	if err != nil {
		return nil, nil, nil, err
	}
	run := uuid.New()
	id := int64(binary.LittleEndian.Uint64(run[8:]) & math.MaxInt64)
	var kept []iceberg.ManifestFile
	changed := false
	for i, m := range list {
		info, err := t.inv.manifest(ctx, m)
		if err != nil {
			return nil, nil, written, err
		}
		stale, live := false, 0
		for _, u := range info.uses {
			if u.live {
				live++
				continue
			}
			hit, err := t.holds(ctx, u)
			if err != nil {
				return nil, nil, written, err
			}
			stale = stale || hit
		}
		if !stale {
			kept = append(kept, m)
			continue
		}
		changed = true
		if live == 0 {
			continue
		}
		path := where.NewMetadataLocation(fmt.Sprintf("%s-m%d.avro", run, i))
		written = append(written, path)
		clean, err := t.copyLive(ctx, store, m, path, id)
		if err != nil {
			return nil, nil, written, fmt.Errorf("rewrite manifest %s: %w", base(m.FilePath()), err)
		}
		kept = append(kept, clean)
	}
	if !changed {
		return nil, nil, nil, nil
	}

	path := where.NewMetadataLocation(fmt.Sprintf("snap-%d-0-%s.avro", id, run))
	written = append(written, path)
	props := t.table.Stamp(t.job)
	if snap.Summary != nil {
		for k, v := range snap.Summary.Properties {
			if strings.HasPrefix(k, "total-") {
				props[k] = v
			}
		}
	}
	schemaID := md.CurrentSchema().ID
	next := table.Snapshot{SnapshotID: id, ParentSnapshotID: &snap.SnapshotID, TimestampMs: max(time.Now().UnixMilli(), snap.TimestampMs),
		ManifestList: path, SchemaID: &schemaID, Summary: &table.Summary{Operation: table.OpReplace, Properties: props}}
	if md.FormatVersion() >= 2 {
		next.SequenceNumber = md.LastSequenceNumber() + 1
	}
	if err := writeManifestList(ctx, store, md, &next, kept); err != nil {
		return nil, nil, written, fmt.Errorf("write the manifest list: %w", err)
	}
	return []table.Requirement{table.AssertTableUUID(md.TableUUID()), table.AssertRefSnapshotID(table.MainBranch, &snap.SnapshotID)},
		[]table.Update{table.NewAddSnapshotUpdate(&next), moveMain(md, id)}, written, nil
}

// moveMain points main at the snapshot and keeps the branch's own retention settings.
func moveMain(md table.Metadata, id int64) table.Update {
	var refAge, snapAge int64
	var keep int
	for name, ref := range md.Refs() {
		if name != table.MainBranch {
			continue
		}
		if ref.MaxRefAgeMs != nil {
			refAge = *ref.MaxRefAgeMs
		}
		if ref.MaxSnapshotAgeMs != nil {
			snapAge = *ref.MaxSnapshotAgeMs
		}
		if ref.MinSnapshotsToKeep != nil {
			keep = *ref.MinSnapshotsToKeep
		}
	}
	return table.NewSetSnapshotRefUpdate(table.MainBranch, id, table.BranchRef, refAge, snapAge, keep)
}

// copyLive writes a manifest again with only the files that are still in the table.
func (t *task) copyLive(ctx context.Context, store iceio.WriteFileIO, m iceberg.ManifestFile, path string, snapshotID int64) (_ iceberg.ManifestFile, err error) {
	md := t.table.Metadata()
	spec := md.PartitionSpecByID(int(m.PartitionSpecID()))
	if spec == nil {
		return nil, fmt.Errorf("partition spec %d is unknown", m.PartitionSpecID())
	}
	out, err := store.Create(ctx, path)
	if err != nil {
		return nil, err
	}
	size := &counter{w: out}
	w, err := iceberg.NewManifestWriter(md.FormatVersion(), size, *spec, md.CurrentSchema(), snapshotID, iceberg.WithManifestWriterContent(m.ManifestContent()))
	if err != nil {
		return nil, errors.Join(err, out.Close())
	}
	for e, readErr := range m.Entries(ctx, t.fs, true) {
		if readErr != nil {
			err = readErr
			break
		}
		if err = w.Existing(e); err != nil {
			break
		}
	}
	if err = errors.Join(err, w.Close(), out.Close()); err != nil {
		return nil, err
	}
	return w.ToManifestFile(path, size.n, iceberg.WithManifestFileContent(m.ManifestContent()))
}

// writeManifestList also fills in the row ID range that format version 3 needs.
func writeManifestList(ctx context.Context, store iceio.WriteFileIO, md table.Metadata, s *table.Snapshot, ms []iceberg.ManifestFile) (err error) {
	out, err := store.Create(ctx, s.ManifestList)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, out.Close()) }()
	var w *iceberg.ManifestListWriter
	firstRow := md.NextRowID()
	switch md.FormatVersion() {
	case 1:
		w, err = iceberg.NewManifestListWriterV1(out, s.SnapshotID, s.ParentSnapshotID)
	case 2:
		w, err = iceberg.NewManifestListWriterV2(out, s.SnapshotID, s.SequenceNumber, s.ParentSnapshotID)
	case 3:
		w, err = iceberg.NewManifestListWriterV3(out, s.SnapshotID, s.SequenceNumber, firstRow, s.ParentSnapshotID)
	default:
		return worker.Permanent(fmt.Errorf("table format version %d is not supported", md.FormatVersion()))
	}
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, w.Close()) }()
	if err := w.AddManifests(ms); err != nil {
		return err
	}
	if md.FormatVersion() == 3 {
		rows := int64(0)
		if next := w.NextRowID(); next != nil {
			rows = *next - firstRow
		}
		s.FirstRowID, s.AddedRows = &firstRow, &rows
	}
	return nil
}

// expire removes exactly the snapshots that lead to the person. It returns false when the
// newest snapshot is one of them, because another writer came in between.
func (t *task) expire(ctx context.Context, out *outcome) (done bool, err error) {
	if err := t.reload(ctx); err != nil {
		return false, err
	}
	dirty, err := t.dirtySnapshots(ctx)
	if err != nil {
		return false, err
	}
	if len(dirty) == 0 {
		return true, nil
	}
	md := t.table.Metadata()
	if cur := t.table.CurrentSnapshot(); cur != nil && dirty[cur.SnapshotID] {
		return false, nil
	}
	refs := t.blockingRefs(dirty)
	if len(refs) > 0 && !t.who.mayRemoveRefs {
		return false, t.refuseRefs(ctx) // a new one appeared while we worked
	}
	reqs := []table.Requirement{table.AssertTableUUID(md.TableUUID())}
	for name, ref := range md.Refs() {
		if name != table.MainBranch { // main may move on: its newest snapshot is clean, so what follows is too
			reqs = append(reqs, table.AssertRefSnapshotID(name, &ref.SnapshotID))
		}
	}
	var updates []table.Update
	for _, name := range refs {
		updates = append(updates, table.NewRemoveSnapshotRefUpdate(name))
	}
	list := slices.Sorted(maps.Keys(dirty))
	updates = append(updates, table.NewRemoveSnapshotsUpdate(list, false))
	oldest, newest := t.span(list)

	cat := t.table.Catalog()
	if err := t.stillAllowed(ctx); err != nil {
		return false, err
	}
	if _, _, err := cat.CommitTable(ctx, t.table.Identifier(), reqs, updates); err != nil {
		if errors.Is(err, table.ErrCommitFailed) {
			return false, nil // somebody committed first: look again
		}
		return false, fmt.Errorf("expire snapshots: %w", err)
	}
	if err := t.reload(ctx); err != nil {
		return false, err
	}
	for _, id := range list {
		if t.table.SnapshotByID(id) != nil {
			return false, worker.Permanent(fmt.Errorf("the catalog accepted the request to expire snapshot %d but still lists it", id))
		}
	}
	out.SnapshotsExpired = append(out.SnapshotsExpired, ids(list)...)
	out.RefsRemoved = append(out.RefsRemoved, refs...)
	if out.OldestExpired == nil || oldest.Before(*out.OldestExpired) {
		out.OldestExpired = &oldest
	}
	if out.NewestExpired == nil || newest.After(*out.NewestExpired) {
		out.NewestExpired = &newest
	}
	return true, t.record(ctx, "snapshots_expired", map[string]any{
		"snapshot_ids": ids(list), "oldest": oldest, "newest": newest, "refs_removed": refs,
		"note": "time travel to these snapshots is no longer possible"})
}

func (t *task) span(list []int64) (oldest, newest time.Time) {
	for _, id := range list {
		at := time.UnixMilli(t.table.SnapshotByID(id).TimestampMs).UTC()
		if oldest.IsZero() || at.Before(oldest) {
			oldest = at
		}
		if at.After(newest) {
			newest = at
		}
	}
	return oldest, newest
}
