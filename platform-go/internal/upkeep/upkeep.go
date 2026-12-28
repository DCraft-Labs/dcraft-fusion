// Package upkeep keeps lake tables fast: measure, compact, expire, remove orphans, upgrade to v3 (#7).
//
// The sink writes to the same tables all the time and is never paused. Jobs on one table never
// run together: the job queue holds a lock per table, which erasure uses too.
package upkeep

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"time"

	"dcraft/platform/internal/contract"
	"dcraft/platform/internal/cp"
	"dcraft/platform/internal/lake"
	"dcraft/platform/internal/worker"
	"github.com/apache/iceberg-go/table"
	"github.com/apache/iceberg-go/table/compaction"
)

const scheduleEvery = time.Minute

type handlers struct {
	cp      *cp.Client
	lake    *lake.Lake
	history lake.NessieHistory
}

// Register adds this package's job handlers and starts asking the control plane to queue due work.
func Register(w *worker.Worker) {
	h := &handlers{cp: w.CP, lake: lake.New(w.CP)}
	w.Handle(contract.JobMeasure, h.measure)
	w.Handle(contract.JobCompact, h.compact)
	w.Handle(contract.JobExpire, h.expire)
	w.Handle(contract.JobRemoveOrphans, h.removeOrphans)
	w.Handle(contract.JobUpgradeV3, h.upgradeV3)
	w.Handle(jobRetentionPreview, h.retentionPreview)
	w.Handle(jobRetention, h.retain)
	w.Handle(jobWaste, h.waste)
	w.Handle(jobHistory, h.keepHistory)
	w.Handle(jobColdPreview, h.coldPreview)
	w.Handle(jobCold, h.moveCold)
	go h.schedule()
}

// schedule only gives the beat. The control plane decides what is due, and several lakeops
// calling at once queue a job only once.
func (h *handlers) schedule() {
	for range time.Tick(scheduleEvery) {
		ctx, cancel := context.WithTimeout(context.Background(), scheduleEvery)
		var out struct {
			Queued int `json:"queued"`
		}
		if _, err := h.cp.Do(ctx, http.MethodPost, "/lake/schedule", nil, nil, &out); err != nil {
			slog.Error("could not queue upkeep", "err", err)
		} else if out.Queued > 0 {
			slog.Info("queued upkeep", "jobs", out.Queued)
		}
		cancel()
	}
}

// settings is the job payload, written by upkeep_scheduler.py.
type settings struct {
	TargetFileMB  int64 `json:"target_file_mb"`
	KeepSnapshots int   `json:"keep_snapshots"`
	KeepDays      int   `json:"keep_days"`
	MaxKeys       int64 `json:"max_keys"`
	// PlainColumns are the columns a person tagged "none": their partition values may be told.
	PlainColumns []string `json:"plain_columns"`
	MaxSnapshots int      `json:"max_snapshots"` // more versions than this are removed however young they are; 0: no limit
	SortBy       []string `json:"sort_by"`
	ColdBefore   int64    `json:"cold_before_seq"` // sequence number of the table about a day ago; 0 when it is not known

	LookAtClasses bool `json:"look_at_classes"` // some files may be in a storage class where rewriting them costs extra

	frozen map[string]bool  // those files, by place
	order  *table.SortOrder // of SortBy
	cold   map[string]bool  // partitions that were cold when the job began: what it writes itself does not count
}

func (s settings) target() int64 { return s.TargetFileMB << 20 }

func (s settings) compaction() compaction.Config {
	c := compaction.DefaultConfig()
	c.TargetFileSizeBytes = s.target()
	if len(s.SortBy) > 0 { // what is merged now can still be sorted later
		c.TargetFileSizeBytes = min(c.TargetFileSizeBytes, sortBytes)
	}
	c.MinFileSizeBytes = c.TargetFileSizeBytes * 3 / 4
	c.MaxFileSizeBytes = s.target() * 9 / 5
	c.MinInputFiles = minMerge
	c.DeleteRatioThreshold = 0 // see groupsToMerge
	c.DeleteFileThreshold = 1 << 30
	return c
}

func (h *handlers) open(ctx context.Context, job *contract.Job) (settings, *lake.Table, error) {
	cfg := settings{TargetFileMB: 256, KeepSnapshots: 20, KeepDays: 5, MaxKeys: defaultMaxKeys}
	if len(job.Payload) > 0 {
		if err := json.Unmarshal(job.Payload, &cfg); err != nil {
			return cfg, nil, worker.Permanent(fmt.Errorf("job payload: %w", err))
		}
	}
	if cfg.TargetFileMB < 1 || cfg.KeepSnapshots < 1 || cfg.KeepDays < 0 || cfg.MaxKeys < 1 || cfg.MaxSnapshots < 0 {
		return cfg, nil, worker.Permanent(errors.New("job payload: sizes and counts must be positive"))
	}
	t, err := h.lake.ForJob(ctx, job)
	return cfg, t, err
}

// mayMaintain refuses work that the catalog does by itself: two programs merging the same files
// would only undo each other's work. The control plane does not queue such jobs either.
func mayMaintain(t *lake.Table) error {
	if t.Settings.CleansItself() {
		return permanentf("this catalog (%s) merges files and removes old ones by itself", t.Settings.Catalog)
	}
	return nil
}

func permanentf(format string, args ...any) error {
	return worker.Permanent(fmt.Errorf(format, args...))
}
