package erase

import (
	"context"
	"fmt"

	"dcraft/platform/internal/worker"
)

// waitForCatalog ends an erasure in a catalog that removes old snapshots and files by itself and
// does not let us do it. The person is out of the current table by now. As long as an older snapshot
// still leads to them, the job fails and says so: calling it done would be wrong. When it is
// started again after the catalog has cleaned up, nothing is left to rewrite and it succeeds.
//
// Files that no snapshot uses stay in the catalog's storage a little longer, where nobody can list
// them. The result says so with folder_listed: false, which the certificate repeats.
func (t *task) waitForCatalog(ctx context.Context) error {
	if err := t.reload(ctx); err != nil {
		return err
	}
	dirty, err := t.dirtySnapshots(ctx)
	if err != nil || len(dirty) == 0 {
		return err
	}
	if cur := t.table.CurrentSnapshot(); cur != nil && dirty[cur.SnapshotID] {
		return fmt.Errorf("another writer brought the person's rows back while they were being removed")
	}
	how := "Amazon S3 Tables removes them after the time set in the table's maintenance settings (5 days by default)"
	if t.table.Settings.Catalog == "unity" {
		how = "Databricks removes them with predictive optimization, or when somebody runs VACUUM on the table"
	}
	return worker.Permanent(fmt.Errorf("the person's rows are gone from the table, but %d older versions of it still hold them, and only the catalog may delete those. %s. Start this erasure again after that", len(dirty), how))
}
