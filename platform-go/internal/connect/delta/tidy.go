package delta

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/RoaringBitmap/roaring/v2/roaring64"
	"gocloud.dev/blob"

	"dcraft/platform/internal/connect"
)

const (
	together = 16        // files of about the same size that are joined
	largest  = 256 << 20 // bytes; larger files are left alone
	marker   = logDir + "_connect_cleaned"
)

// tidy keeps the table fast to read: a checkpoint of the log, and fewer and larger files.
func (x *table) tidy(ctx context.Context, t *connect.Target) error {
	if err := x.join(ctx, t); err != nil {
		return err
	}
	since := x.snap.version - max(x.snap.checkpoint, 0)
	if state := int64(len(x.snap.files) + len(x.snap.gone)); since >= min(max(state/200, 20), 500) {
		x.snap.clean(time.Now().Add(-x.snap.kept("delta.deletedFileRetentionDuration")).UnixMilli())
		if err := x.snap.writeCheckpoint(ctx, x.b); err != nil {
			return err
		}
	}
	return nil
}

// clean looks once an hour for tables whose files were not cleaned up for a day. It goes through
// the whole folder, because a table may get no changes any more.
func (d *destination) clean(ctx context.Context) {
	for wait := time.Minute; ; wait = time.Hour {
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
		if err := d.cleanAll(ctx, time.Now()); err != nil && ctx.Err() == nil {
			slog.Warn("old files of Delta tables could not be deleted", "err", err)
		}
	}
}

func (d *destination) cleanAll(ctx context.Context, now time.Time) error {
	root, err := d.bucket()
	if err != nil {
		return err
	}
	defer root.Close()
	schemas, err := folders(ctx, root, "")
	if err != nil {
		return err
	}
	for _, schema := range schemas {
		tables, err := folders(ctx, root, schema)
		if err != nil {
			return err
		}
		for _, path := range tables {
			at, there, err := modified(ctx, root, path+marker)
			if err != nil {
				return storage("looking for old files", err)
			}
			if !there { // not a table of this service
				continue
			}
			if now.Sub(at) < 24*time.Hour {
				continue
			}
			if err := d.cleanOne(ctx, path, now); err != nil {
				slog.Warn("old files of a Delta table could not be deleted", "table", path, "err", err)
			}
			if ctx.Err() != nil {
				return ctx.Err()
			}
		}
	}
	return nil
}

func (d *destination) cleanOne(ctx context.Context, path string, now time.Time) error {
	b, err := d.folder(path)
	if err != nil {
		return err
	}
	defer b.Close()
	x := &table{b: b}
	if err := x.vacuum(ctx, now); err != nil {
		return err
	}
	return x.mark(ctx)
}

// mark notes the time of the cleaning.
func (x *table) mark(ctx context.Context) error {
	return storage("noting that old files were deleted", save(ctx, x.b, marker, []byte("{}"), &blob.WriterOptions{ContentType: "application/json"}))
}

func folders(ctx context.Context, b *blob.Bucket, in string) ([]string, error) {
	var out []string
	for it := b.List(&blob.ListOptions{Prefix: in, Delimiter: "/"}); ; {
		o, err := it.Next(ctx)
		if errors.Is(err, io.EOF) {
			return out, nil
		}
		if err != nil {
			return nil, storage("listing the folders", err)
		}
		if o.IsDir {
			out = append(out, o.Key)
		}
	}
}

// tier puts files of about the same size together, so that a row is copied only a few times.
func tier(size int64) int {
	n := 0
	for limit := int64(1 << 20); size > limit; limit *= 8 {
		n++
	}
	return n
}

// candidates are the files to join next, or none. Files with different marks are never joined, or
// the end of a reload could not tell their rows apart, see reload.go.
func (x *table) candidates() []*addFile {
	type group struct {
		tier int
		mark string
	}
	tiers := map[group][]*addFile{}
	var order []group
	for _, p := range x.snap.paths() {
		f := x.snap.files[p]
		if n := f.facts().NumRecords; f.DeletionVector != nil && n > 1000 && f.DeletionVector.Cardinality > n/2 && f.Size < 4*largest {
			return []*addFile{f} // most of its rows are deleted
		}
		if f.Size < largest {
			mark, _ := markOf(p)
			at := group{tier(f.Size), mark}
			if tiers[at] == nil {
				order = append(order, at)
			}
			tiers[at] = append(tiers[at], f)
		}
	}
	slices.SortStableFunc(order, func(a, b group) int { return a.tier - b.tier })
	for _, at := range order {
		if len(tiers[at]) < together {
			continue
		}
		out, size := []*addFile{}, int64(0)
		for _, f := range tiers[at] {
			if size += f.Size; len(out) == 4*together || size > 2*largest && len(out) > 1 {
				break
			}
			out = append(out, f)
		}
		return out
	}
	return nil
}

// join copies small files into one. Nothing changes for readers.
func (x *table) join(ctx context.Context, t *connect.Target) error {
	files := x.candidates()
	if len(files) == 0 {
		return nil
	}
	hidden := map[string]*roaring64.Bitmap{}
	for _, f := range files {
		set, err := f.DeletionVector.read(ctx, x.b)
		if err != nil {
			return err
		}
		hidden[f.Path] = set
	}
	source := x.source
	next, err := x.rewrite(ctx, t, files, hidden, false)
	if err != nil {
		return err
	}
	return x.change(ctx, "OPTIMIZE", func() ([]action, error) {
		var out []action
		for _, f := range files {
			now := x.snap.files[f.Path]
			if now == nil || now.DeletionVector.id() != f.DeletionVector.id() || source != x.source {
				return nil, nil // another writer changed them, so the copy is worth nothing; vacuum deletes it
			}
			out = append(out, removal(f, false))
		}
		if next != nil {
			out = append(out, action{Add: next})
		}
		return out, nil
	})
}

// vacuum deletes data files that belong to no row and were removed long enough ago, files that
// a writer left behind, and old log entries.
func (x *table) vacuum(ctx context.Context, now time.Time) error {
	if err := x.refresh(ctx); err != nil || x.snap.version < 0 {
		return err
	}
	before := now.Add(-x.snap.kept("delta.deletedFileRetentionDuration"))
	x.snap.clean(before.UnixMilli())
	needed := map[string]bool{}
	need := func(f *addFile) error {
		key, err := f.location()
		if err != nil {
			return err
		}
		list, err := f.DeletionVector.name()
		needed[key], needed[list] = true, true
		return err
	}
	for _, f := range x.snap.files {
		if err := need(f); err != nil {
			return err
		}
	}
	for _, r := range x.snap.gone {
		if err := need(&addFile{Path: r.Path, DeletionVector: r.DeletionVector}); err != nil {
			return err
		}
	}
	count := 0
	for it := x.b.List(&blob.ListOptions{Delimiter: "/"}); ; {
		o, err := it.Next(ctx)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return storage("listing the data files", err)
		}
		mine := strings.HasPrefix(o.Key, "part-") && strings.HasSuffix(o.Key, ".parquet") || strings.HasPrefix(o.Key, "deletion_vector_")
		if o.IsDir || !mine || needed[o.Key] || !o.ModTime.Before(before) {
			continue
		}
		if err := x.b.Delete(ctx, o.Key); err != nil && !absent(err) {
			return storage("deleting an old data file", err)
		}
		count++
	}
	n, err := x.shorten(ctx, now.Add(-x.snap.kept("delta.logRetentionDuration")))
	if count+n > 0 {
		slog.Info("old files of a Delta table were deleted", "data", count, "log", n)
	}
	return err
}

// shorten deletes log entries before the newest checkpoint that is old enough.
func (x *table) shorten(ctx context.Context, before time.Time) (int, error) {
	type entry struct {
		key     string
		version int64
	}
	var all []entry
	keep := int64(-1)
	newest := int64(-1) // the newest version that is old enough
	var checkpoints []int64
	for it := x.b.List(&blob.ListOptions{Prefix: logDir, Delimiter: "/"}); ; {
		o, err := it.Next(ctx)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return 0, storage("listing the Delta log", err)
		}
		v, kind, ok := logVersion(strings.TrimPrefix(o.Key, logDir))
		if !ok || o.IsDir {
			continue
		}
		all = append(all, entry{o.Key, v})
		if kind == "json" && !o.ModTime.After(before) {
			newest = max(newest, v)
		}
		if parts, whole := checkpointParts(kind); whole && parts == 0 {
			checkpoints = append(checkpoints, v)
		}
	}
	for _, v := range checkpoints {
		if v <= newest {
			keep = max(keep, v)
		}
	}
	slices.SortFunc(all, func(a, b entry) int { return int(a.version - b.version) })
	count := 0
	for _, e := range all { // the oldest first, so that a stop in the middle leaves no hole
		if e.version >= keep {
			break
		}
		if err := x.b.Delete(ctx, e.key); err != nil && !absent(err) {
			return count, storage("deleting an old log entry", err)
		}
		count++
	}
	return count, nil
}
