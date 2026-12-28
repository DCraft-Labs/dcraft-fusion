package upkeep

import (
	"context"
	"fmt"

	"dcraft/platform/internal/contract"
	"dcraft/platform/internal/lake"
	"github.com/apache/iceberg-go/table"
)

// upgradeV3 moves a table to format 3, which has deletion vectors. It cannot be undone, and a
// reader that does not know format 3 can no longer read the table. Only a person starts this job.
func (h *handlers) upgradeV3(ctx context.Context, job *contract.Job) (any, error) {
	cfg, t, err := h.open(ctx, job)
	if err != nil {
		return nil, err
	}
	if limit := t.Settings.MaxFormatVersion; limit < 3 {
		return nil, permanentf("%s accepts tables up to format %d", t.Settings.Catalog, limit)
	}
	if t.Settings.Catalog == "unity" {
		return nil, permanentf("Unity Catalog lets only Databricks upgrade a table to format 3")
	}
	before := t.Metadata().FormatVersion()
	done, err := t.Commit(ctx, func(_ context.Context, now *lake.Table, tx *table.Transaction) error {
		if now.Metadata().FormatVersion() >= 3 {
			return lake.ErrNothingToCommit
		}
		return tx.UpgradeFormatVersion(3)
	})
	if err != nil {
		return nil, fmt.Errorf("the catalog did not accept format 3: %w", err)
	}
	// Some catalogs accept the request and keep the old format.
	if done, err = done.Reload(ctx); err != nil {
		return nil, err
	}
	after := done.Metadata().FormatVersion()
	if after < 3 {
		return nil, permanentf("the catalog accepted the upgrade but the table is still format %d", after)
	}
	var res compactResult
	if done.CurrentSnapshot() != nil {
		if done, err = convertPositions(ctx, job, done, &res); err != nil {
			return nil, err
		}
	}
	return map[string]int{"from": before, "to": after, "converted_delete_files": res.ConvertedDeletes}, h.saveStats(ctx, job, done, cfg)
}
