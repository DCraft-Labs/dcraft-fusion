package upkeep

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"dcraft/platform/internal/contract"
	"dcraft/platform/internal/lake"
	"dcraft/platform/internal/worker"
	"golang.org/x/sync/errgroup"
)

const (
	jobCold        = "cold"         // put old files in a cheaper storage class
	jobColdPreview = "cold_preview" // count them

	quietBefore = 3 * 24 * time.Hour // a file younger than this stays, also in an old partition: it may be merged soon
	movesAtOnce = 16
	movesPerJob = 20_000 // then other jobs of the table get their turn
	askEvery    = 500    // files between two questions whether to go on
)

type coldRule struct {
	Days  int    `json:"days"`
	Class string `json:"class"`
}

// coldResult counts the files that a job would move, or has moved.
type coldResult struct {
	Provider    string `json:"provider"`
	Class       string `json:"class"`
	Days        int    `json:"days"`
	ByColumn    string `json:"by_column,omitempty"` // the partition column that tells the age; else the day a file was written does
	Files       int    `json:"files"`
	Bytes       int64  `json:"bytes"`
	Small       int    `json:"small_files"`       // stay: the provider would charge for more bytes than they have
	Other       int    `json:"other_class_files"` // stay where somebody else put them
	OldVersions bool   `json:"old_versions"`      // files that only older versions use move too, because those are kept long enough
	KeepsCopies *bool  `json:"keeps_copies"`      // the storage keeps every file as it was before, too
	Gone        int    `json:"gone_files,omitempty"`
	TooLarge    int    `json:"too_large_files,omitempty"`
	More        bool   `json:"more"`
}

func (h *handlers) coldPreview(ctx context.Context, job *contract.Job) (any, error) {
	_, _, res, err := h.openCold(ctx, job)
	if err != nil {
		return nil, err
	}
	in := map[string]any{"job_id": job.ID, "preview": res}
	_, err = h.cp.Do(ctx, http.MethodPost, "/lake/cold/preview", nil, in, nil)
	return res, err
}

// moveCold changes no table: files keep their names. No other job of the table runs meanwhile, so a file cannot be
// deleted while it is copied onto itself and come back by that.
func (h *handlers) moveCold(ctx context.Context, job *contract.Job) (any, error) {
	mover, files, res, err := h.openCold(ctx, job)
	if err != nil {
		return nil, err
	}
	return res, moveAll(ctx, mover, files, res, func(ctx context.Context) error {
		var out struct {
			Allowed bool   `json:"allowed"`
			Reason  string `json:"reason"`
		}
		if _, err := h.cp.Do(ctx, http.MethodGet, "/lake/cold/allowed?job_id="+url.QueryEscape(job.ID), nil, nil, &out); err != nil {
			return fmt.Errorf("ask whether files may be moved: %w", err)
		}
		if !out.Allowed {
			return permanentf("stopped: %s", out.Reason)
		}
		return nil
	})
}

func (h *handlers) openCold(ctx context.Context, job *contract.Job) (*lake.Mover, []stored, *coldResult, error) {
	cfg, t, err := h.open(ctx, job)
	if err != nil {
		return nil, nil, nil, err
	}
	if err := mayMaintain(t); err != nil {
		return nil, nil, nil, err
	}
	var rule coldRule
	if err := json.Unmarshal(job.Payload, &rule); err != nil {
		return nil, nil, nil, worker.Permanent(fmt.Errorf("job payload: %w", err))
	}
	return oldFiles(ctx, t, &h.history, cfg, rule)
}

func oldFiles(ctx context.Context, t *lake.Table, history *lake.NessieHistory, cfg settings, rule coldRule) (*lake.Mover, []stored, *coldResult, error) {
	if rule.Days < 1 {
		return nil, nil, nil, permanentf("job payload: the number of days must be positive")
	}
	mover, err := t.Mover(ctx, rule.Class)
	if errors.Is(err, lake.ErrNoClasses) {
		err = worker.Permanent(err)
	}
	if err != nil {
		return nil, nil, nil, err
	}
	class := lake.Classes[mover.Provider][rule.Class]
	if !class.Cold {
		return nil, nil, nil, permanentf("%s is not a cheaper storage class", rule.Class)
	}
	in, err := folderOf(ctx, t, history, cfg)
	if err != nil {
		return nil, nil, nil, err
	}
	s, _, err := t.Files(ctx)
	if err != nil {
		return nil, nil, nil, err
	}
	ages := newAges(t, s)
	res := &coldResult{Provider: mover.Provider, Class: rule.Class, Days: rule.Days, ByColumn: ages.column, KeepsCopies: mover.KeepsCopies,
		OldVersions: cfg.KeepDays >= rule.Days+class.MinDays}
	var files []stored
	for _, f := range in.files {
		current, isData := ages.of(f)
		if !isData && !(res.OldVersions && !in.current.has(f.path) && in.kept.has(f.path) && strings.HasSuffix(f.path, ".parquet")) {
			continue
		}
		if !isData {
			current = f.at
		}
		if time.Since(current) < time.Duration(rule.Days)*24*time.Hour || time.Since(f.at) < quietBefore {
			continue
		}
		switch now, known := lake.Classes[f.provider][f.class]; {
		case f.class == rule.Class:
		case !known || now.Cold || f.class == "INTELLIGENT_TIERING":
			res.Other++
		case f.size < class.MinBytes:
			res.Small++
		default:
			files = append(files, f)
			res.Files++
			res.Bytes += f.size
		}
	}
	return mover, files, res, nil
}

func moveAll(ctx context.Context, m *lake.Mover, files []stored, res *coldResult, allowed func(context.Context) error) error {
	res.Files, res.Bytes = 0, 0
	if len(files) > movesPerJob {
		files, res.More = files[:movesPerJob], true
	}
	for part := range slices.Chunk(files, askEvery) {
		if err := allowed(ctx); err != nil {
			return err
		}
		if err := move(ctx, m, part, res); err != nil {
			return fmt.Errorf("move files to %s: %w", res.Class, err)
		}
	}
	return nil
}

func move(ctx context.Context, m *lake.Mover, files []stored, res *coldResult) error {
	var moved, bytes, gone, large atomic.Int64
	g, ctx := errgroup.WithContext(ctx)
	g.SetLimit(movesAtOnce)
	for _, f := range files {
		g.Go(func() error {
			switch err := m.Move(ctx, f.path); {
			case errors.Is(err, fs.ErrNotExist):
				gone.Add(1)
			case errors.Is(err, lake.ErrTooLarge):
				large.Add(1)
			case errors.Is(err, lake.ErrNoClasses):
				return worker.Permanent(err)
			case err != nil:
				return err
			default:
				moved.Add(1)
				bytes.Add(f.size)
			}
			return nil
		})
	}
	err := g.Wait()
	res.Files += int(moved.Load())
	res.Bytes += bytes.Load()
	res.Gone += int(gone.Load())
	res.TooLarge += int(large.Load())
	return err
}
