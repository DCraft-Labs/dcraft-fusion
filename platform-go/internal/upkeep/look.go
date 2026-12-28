package upkeep

import (
	"context"
	"time"

	"dcraft/platform/internal/contract"
	"dcraft/platform/internal/lake"
)

// Health is what one look at a table finds, for a scan without an installation. It reads metadata
// and the list of files, never data, and changes nothing.
type Health struct {
	Rows, Bytes                         int64
	DataFiles, SmallFiles, DeleteFiles  int
	Versions, Format                    int
	Oldest                              time.Time // the oldest version that is kept
	SmallBytes, OldBytes, UnusedBytes   int64
	OldFiles, UnusedFiles, EqualityLeft int
	NoFiles                             string // why old and unused files could not be counted
}

// Look measures a table with the usual settings: files of 256 MB, 20 versions, 5 days.
func Look(ctx context.Context, t *lake.Table) (*Health, error) {
	cfg, none, ref := settings{TargetFileMB: 256, KeepSnapshots: 20, KeepDays: 5, MaxKeys: defaultMaxKeys}, "", ""
	s, err := statsOf(ctx, &contract.Job{DestinationID: &none, TableRef: &ref}, t, cfg)
	if err != nil {
		return nil, err
	}
	out := &Health{Rows: s.Rows, Bytes: s.Bytes, DataFiles: s.DataFiles, SmallFiles: s.SmallFiles, DeleteFiles: s.DeleteFiles,
		Versions: s.Snapshots, Format: s.FormatVersion, EqualityLeft: s.EqualityDeletes}
	for _, snap := range t.Metadata().Snapshots() {
		if at := time.UnixMilli(snap.TimestampMs); out.Oldest.IsZero() || at.Before(out.Oldest) {
			out.Oldest = at
		}
	}
	if t.Settings.CleansItself() {
		out.NoFiles = "the catalog cleans up by itself and does not show its files"
		return out, nil
	}
	w, err := wasteOf(ctx, t, &lake.NessieHistory{}, cfg)
	if err != nil {
		out.NoFiles = err.Error()
		return out, nil
	}
	out.SmallBytes, out.OldBytes, out.OldFiles, out.UnusedBytes, out.UnusedFiles = w.Small, w.Old, w.OldFiles, w.Unused, w.UnusedFiles
	return out, nil
}
