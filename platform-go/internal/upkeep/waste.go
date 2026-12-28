package upkeep

import (
	"context"
	"net/http"
	"time"

	"dcraft/platform/internal/contract"
	"dcraft/platform/internal/lake"
	"github.com/apache/iceberg-go/table"
)

const jobWaste = "waste" // where a table's storage goes

// waste says what the files in a table's folder are good for. Every file is counted once.
type waste struct {
	DestinationID string  `json:"destination_id"`
	BankID        *string `json:"bank_id"`
	TableRef      string  `json:"table_ref"`

	Current     int64 `json:"current_bytes"` // the table as it is now
	Old         int64 `json:"old_bytes"`     // only older versions use these
	OldFiles    int   `json:"old_files"`
	Unused      int64 `json:"unused_bytes"` // no version that is kept uses these
	UnusedFiles int   `json:"unused_files"`
	Waiting     int64 `json:"waiting_bytes"` // the same, but so young that they may belong to a commit that is still running
	Other       int64 `json:"other_bytes"`   // not made by a writer of Iceberg tables
	Small       int64 `json:"small_bytes"`   // current files that are smaller than they should be

	Storage *classUse `json:"storage"` // nil when the storage has no classes
}

func (h *handlers) waste(ctx context.Context, job *contract.Job) (any, error) {
	cfg, t, err := h.open(ctx, job)
	if err != nil {
		return nil, err
	}
	if err := mayMaintain(t); err != nil {
		return nil, err
	}
	out, err := wasteOf(ctx, t, &h.history, cfg)
	if err != nil {
		return nil, err
	}
	out.DestinationID, out.BankID, out.TableRef = *job.DestinationID, job.BankID, *job.TableRef
	_, err = h.cp.Do(ctx, http.MethodPost, "/lake/waste", nil, out, nil)
	return map[string]any{"old_bytes": out.Old, "unused_bytes": out.Unused, "small_bytes": out.Small}, err
}

// folder is what lies in a table's folder, and which of it is in use.
type folder struct {
	files         []stored
	kept, current *reach // by a version that stays, by the table as it is now
}

func folderOf(ctx context.Context, t *lake.Table, history *lake.NessieHistory, cfg settings) (*folder, error) {
	for _, name := range []string{table.WriteDataPathKey, table.WriteMetadataPathKey} {
		if t.Properties()[name] != "" {
			return nil, permanentf("the table keeps files outside its own folder (%s), so they cannot be counted", name)
		}
	}
	store, err := t.Table.FS(ctx)
	if err != nil {
		return nil, err
	}
	var files []stored
	var kept *reach
	if t.Settings.Catalog == "nessie" {
		s, err := newSweep(ctx, t, history, cfg)
		if err != nil {
			return nil, err
		}
		files, kept = s.files, s.reach
	} else {
		if files, err = filesOf(ctx, store, t.Metadata().Location()); err != nil {
			return nil, err
		}
		// Read after the files: what was committed since is in the newer version, not in the list.
		if t, err = t.Reload(ctx); err != nil {
			return nil, err
		}
		kept = newReach(store)
		if err := kept.metadata(ctx, t.Metadata(), t.Metadata().Snapshots()); err != nil {
			return nil, err
		}
		for old := range t.Metadata().PreviousFiles() {
			kept.add(old.MetadataFile)
		}
	}
	current := newReach(store)
	current.add(t.MetadataLocation())
	if snap := t.CurrentSnapshot(); snap != nil {
		if err := current.metadata(ctx, t.Metadata(), []table.Snapshot{*snap}); err != nil {
			return nil, err
		}
	}
	return &folder{files, kept, current}, nil
}

func wasteOf(ctx context.Context, t *lake.Table, history *lake.NessieHistory, cfg settings) (*waste, error) {
	in, err := folderOf(ctx, t, history, cfg)
	if err != nil {
		return nil, err
	}
	out := &waste{}
	limit := time.Now().Add(-orphanAge)
	for _, f := range in.files {
		switch {
		case in.current.has(f.path):
			out.Current += f.size
		case in.kept.has(f.path):
			out.Old += f.size
			out.OldFiles++
		case !known(f.path):
			out.Other += f.size
		case f.at.After(limit):
			out.Waiting += f.size
		default:
			out.Unused += f.size
			out.UnusedFiles++
		}
	}
	s, _, err := t.Files(ctx)
	if err != nil {
		return nil, err
	}
	smallest, small, count := cfg.compaction().MinFileSizeBytes, map[string]int64{}, map[string]int{}
	for _, e := range s.Data {
		if df := e.DataFile(); df.FileSizeBytes() < smallest {
			small[lake.PartitionKey(df)] += df.FileSizeBytes()
			count[lake.PartitionKey(df)]++
		}
	}
	for key, n := range count {
		if n >= minMerge {
			out.Small += small[key]
		}
	}
	out.Storage = classesOf(t, in, s)
	return out, nil
}
