package upkeep

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"dcraft/platform/internal/contract"
	"dcraft/platform/internal/lake"
	"github.com/apache/iceberg-go"
	iceio "github.com/apache/iceberg-go/io"
	"github.com/apache/iceberg-go/table"
	"github.com/apache/iceberg-go/table/compaction"
)

const (
	minMerge      = 5       // fewer small files than this in a partition are left alone
	deadShare     = 0.3     // rewrite a file once this share of its rows is deleted
	commitGroups  = 10      // commit after this many groups ...
	commitBytes   = 2 << 30 // ... or this much data
	readersAtOnce = 4
	batchRows     = 16 << 10
)

// mergeFiles rewrites small files, and files with many deleted rows, into files of the target size.
//
// Sequence numbers, or how a delete that arrives during the rewrite still works. The rewrite reads
// files that no equality delete of the table changes any more, as they were at S0, and applies
// their position deletes. That takes minutes, and the sink commits
// meanwhile: snapshot S0+3 may delete key 7 with an equality delete, and key 7 is in our new file.
// An equality delete only affects data files with a lower data sequence number than its own. If the
// new file got the number of our commit, say S0+9, the delete from S0+3 would no longer apply and
// key 7 would come back. So the new files are committed with data sequence number S0: "this holds
// the rows as they were in S0". Deletes up to S0 no longer apply to them, which is right because
// they were replaced by position deletes before. Every later one does.
//
// Position deletes and deletion vectors name one file, so a sequence number cannot make them follow
// rows into another. On format 3 the sink writes vectors all the time, and lake.Moves finds the
// deleted rows in the new files by their _row_id. On format 2 the sink writes none. If another
// engine added one for a file we rewrote, that group is dropped and the next run does it again.
func mergeFiles(ctx context.Context, job *contract.Job, t *lake.Table, cfg settings, res *compactResult) (*lake.Table, error) {
	base, _, err := t.Files(ctx)
	if err != nil {
		return nil, err
	}
	groups, more, err := groupsToMerge(t, base, cfg)
	if err != nil {
		return nil, err
	}
	res.More = more
	now := t
	var ready []merged
	var bytes int64
	settled := base.Settled()
	for i, g := range groups {
		out, err := table.ExecuteCompactionGroup(ctx, t.Table, g.CompactionTaskGroup, g.options(cfg)...)
		if err != nil {
			return nil, err
		}
		ready = append(ready, merged{out, movesOf(base, g.CompactionTaskGroup, out)})
		if g.order != nil {
			res.SortedFiles += len(out.NewDataFiles)
		}
		bytes += out.BytesBefore
		if len(ready) < commitGroups && bytes < commitBytes && i < len(groups)-1 {
			continue
		}
		if now, err = swapFiles(ctx, job, now, base, settled, ready, res, nil); err != nil {
			return nil, err
		}
		ready, bytes = nil, 0
	}
	// Also without a merge there can be deletes that no row needs any more.
	return swapFiles(ctx, job, now, base, base.Seq, nil, res, nil)
}

// group is one rewrite.
type group struct {
	table.CompactionTaskGroup
	order *table.SortOrder // sort the rows
	cut   bool             // into files that can be sorted later
}

func (g group) options(cfg settings) []table.CompactionGroupOption {
	readers, target := readersAtOnce, cfg.target()
	if g.cut {
		target = min(target, sortBytes)
	}
	var out []table.CompactionGroupOption
	if g.order != nil {
		readers, out = mergeWidth, append(out, table.WithCompactionSortOrder(*g.order))
	}
	return append(out, table.WithCompactionTargetFileSize(target), table.WithCompactionScanConcurrency(readers),
		table.WithCompactionArrowBatchSize(batchRows), table.WithCompactionRecordBatchBufferSize(8))
}

// groupsToMerge picks files by size and by deleted rows separately: the library would skip a
// single full-size file however many of its rows are deleted.
//
// Files that an equality delete can still change are left for later. Reading them would mean to hold all of its keys.
func groupsToMerge(t *lake.Table, files *lake.Files, cfg settings) (out []group, more bool, err error) {
	settled := files.Settled()
	tasks := slices.DeleteFunc(files.Tasks(), func(task table.FileScanTask) bool { return *task.DataSequenceNumber > settled })
	// During a reload only files with new rows are merged: the old ones are about to go, and a file
	// with both could not be told apart from a new one.
	if before, open := t.ReloadMark(); open {
		tasks = slices.DeleteFunc(tasks, func(task table.FileScanTask) bool {
			return *task.DataSequenceNumber <= before
		})
	}
	tasks = slices.DeleteFunc(tasks, func(task table.FileScanTask) bool { return cfg.frozen[lake.Place(task.File.FilePath())] })
	var dirty, rest []table.FileScanTask
	for _, task := range tasks {
		if mostlyDeleted(task) {
			dirty = append(dirty, task)
		} else {
			rest = append(rest, task)
		}
	}
	var size int64
	if cfg.order != nil {
		// Files with many deleted rows in a cold partition are rewritten below, and put in order by the next pass.
		for _, g := range coldGroups(t, rest, *cfg.order, cfg.cold) {
			if size += g.TotalSizeBytes; size > coldBytes && len(out) > 0 {
				more = true
				break
			}
			out = append(out, g)
		}
		rest = slices.DeleteFunc(rest, func(task table.FileScanTask) bool { return cfg.cold[lake.PartitionKey(task.File)] })
	}
	bySize := cfg.compaction()
	all := bySize
	all.RewriteAll = true
	for _, p := range []struct {
		cfg   compaction.Config
		tasks []table.FileScanTask
	}{{all, dirty}, {bySize, rest}} {
		chosen, err := p.cfg.PlanCompaction(p.tasks)
		if err != nil {
			return nil, false, fmt.Errorf("choose files: %w", err)
		}
		for _, g := range chosen.Groups {
			one := group{CompactionTaskGroup: table.CompactionTaskGroup{PartitionKey: g.PartitionKey, Tasks: g.Tasks, TotalSizeBytes: g.TotalSizeBytes}}
			if cfg.order != nil && canSort(t, g.Tasks, g.TotalSizeBytes, *cfg.order) {
				one.order = cfg.order
			}
			out = append(out, one)
		}
	}
	return out, more, nil
}

func mostlyDeleted(task table.FileScanTask) bool {
	dead := deadRows(task)
	return dead > 0 && float64(dead) >= deadShare*float64(task.File.Count())
}

// deadRows counts the rows of a file that position deletes and deletion vectors remove.
func deadRows(task table.FileScanTask) (dead int64) {
	for _, d := range append(task.DeleteFiles[:len(task.DeleteFiles):len(task.DeleteFiles)], task.DeletionVectorFiles...) {
		if ref := d.ReferencedDataFile(); ref != nil && *ref == task.File.FilePath() {
			dead += d.Count()
		}
	}
	return dead
}

// merged is a finished group and what is needed to find its rows again.
type merged struct {
	table.CompactionGroupResult
	moves *lake.Moves
}

func movesOf(base *lake.Files, g table.CompactionTaskGroup, out table.CompactionGroupResult) *lake.Moves {
	m := &lake.Moves{New: out.NewDataFiles}
	for _, task := range g.Tasks {
		m.Old = append(m.Old, lake.OldFile{File: task.File, FirstRowID: task.FirstRowID, Applied: base.PerFile[task.File.FilePath()]})
	}
	return m
}

// swapFiles commits finished groups on the newest table state, and drops deletes nothing needs.
// allowed, when given, is asked before every try. seq is the state that the new files show: see mergeFiles.
func swapFiles(ctx context.Context, job *contract.Job, t *lake.Table, base *lake.Files, seq int64, groups []merged, res *compactResult, allowed func(context.Context) error) (*lake.Table, error) {
	var part compactResult
	done, err := t.Commit(ctx, func(ctx context.Context, now *lake.Table, tx *table.Transaction) error {
		part = compactResult{}
		if allowed != nil {
			if err := allowed(ctx); err != nil {
				return err
			}
		}
		s, store, err := now.Files(ctx)
		if err != nil {
			return err
		}
		rewrite := tx.NewRewrite(now.Stamp(job)).DataSequenceNumber(seq)
		gone := map[string]struct{}{}
		for i, g := range groups {
			if s.NewLoose(base.Seq) || !s.AllLive(g.OldDataFiles) {
				part.skipped = append(part.skipped, i)
				continue
			}
			add, replaced, err := g.moves.Follow(ctx, now, store, func(path string) []iceberg.DataFile { return s.PerFile[path] })
			if errors.Is(err, lake.ErrCannotFollow) {
				part.skipped = append(part.skipped, i)
				continue
			}
			if err != nil {
				return err
			}
			for _, f := range replaced {
				rewrite.DeleteFile(f)
			}
			for _, f := range add {
				rewrite.AddDeleteFile(f)
			}
			part.MovedDeletes += len(add)
			for _, f := range g.OldDataFiles {
				gone[f.FilePath()] = struct{}{}
				rewrite.DeleteFile(f) // takes the file's deletion vector with it
			}
			for _, f := range g.NewDataFiles {
				rewrite.AddDataFile(f)
			}
			part.FilesBefore += len(g.OldDataFiles)
			part.FilesAfter += len(g.NewDataFiles)
			part.BytesBefore += g.BytesBefore
			part.BytesAfter += g.BytesAfter
		}
		var dead []iceberg.DataFile
		if part.MovedDeletes == 0 { // one commit cannot do both; the last call always does this
			if dead, err = unneeded(ctx, now, s, store, seq, gone); err != nil {
				return err
			}
		}
		for _, f := range dead {
			rewrite.DeleteFile(f)
		}
		part.DroppedDeletes = len(dead)
		if len(gone)+len(dead) == 0 {
			return lake.ErrNothingToCommit
		}
		return rewrite.Commit(ctx)
	})
	if err != nil {
		return nil, err
	}
	res.SkippedGroups += len(part.skipped)
	res.skipped = part.skipped
	res.FilesBefore += part.FilesBefore
	res.FilesAfter += part.FilesAfter
	res.BytesBefore += part.BytesBefore
	res.BytesAfter += part.BytesAfter
	res.DroppedDeletes += part.DroppedDeletes
	res.MovedDeletes += part.MovedDeletes
	return done, nil
}

// unneeded returns the deletes that affect no row once the files in gone are replaced.
//
// Equality deletes newer than S0 are never dropped here: they may apply to the files being added,
// which this snapshot does not show yet.
func unneeded(ctx context.Context, t *lake.Table, s *lake.Files, store iceio.IO, s0 int64, gone map[string]struct{}) ([]iceberg.DataFile, error) {
	survivors := compaction.NewSurvivorSurvey()
	for path, e := range s.Data {
		if _, replaced := gone[path]; !replaced {
			survivors.AddSurvivorWithSpec(e.DataFile().SpecID(), e.DataFile().Partition(), e.DataSequenceNumber())
		}
	}
	var old []iceberg.ManifestEntry
	for _, e := range s.Equality {
		if e.DataSequenceNumber() <= s0 {
			old = append(old, e)
		}
	}
	dead, err := compaction.DecideDeadEqualityDeletesWithSpecs(survivors, old, t.Metadata())
	if err != nil {
		return nil, err
	}
	listed := map[string]bool{}
	for target, files := range s.PerFile {
		_, replaced := gone[target]
		if _, live := s.Data[target]; live && !replaced {
			continue
		}
		for _, f := range files {
			if !lake.IsVector(f) && !listed[f.FilePath()] {
				listed[f.FilePath()] = true
				dead = append(dead, f)
			}
		}
	}
	if len(s.Loose) > 0 {
		more, err := compaction.CollectDeadPositionDeletes(ctx, store, t.CurrentSnapshot(), gone)
		if err != nil {
			return nil, err
		}
		for _, f := range more {
			if !listed[f.FilePath()] {
				listed[f.FilePath()] = true
				dead = append(dead, f)
			}
		}
	}
	return dead, nil
}
