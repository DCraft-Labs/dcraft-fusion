package sqlserver

import (
	"context"
	"log/slog"
	"time"
)

const (
	keepLonger = "To keep changes longer, a db_owner runs: EXEC sys.sp_cdc_change_job @job_type = N'cleanup', @retention = <minutes>"
	notKnown   = "It is not known how long the source keeps its changes (3 days unless somebody changed it). To show it, run in the database msdb: " +
		"GRANT SELECT ON dbo.cdc_jobs TO the user of this login."
)

// tell says how far the changes were read and how long SQL Server keeps them. Nothing depends on it,
// so a failure does not stop the source.
func (r *reader) tell(ctx context.Context) {
	if !r.f.LogDue() {
		return
	}
	until := time.Now()
	if r.st.At != r.seen {
		var ms int64
		err := r.db.QueryRowContext(ctx, "SELECT ISNULL(MAX("+r.millis("tran_end_time")+"), 0) FROM cdc.lsn_time_mapping WHERE start_lsn <= @p1", r.st.At[:]).Scan(&ms)
		if err != nil {
			slog.Warn("the time of the saved position could not be read", "err", err)
			return
		}
		if ms == 0 {
			return // nothing was read yet
		}
		until = time.UnixMilli(ms)
	}
	jobs := "msdb.dbo.cdc_jobs"
	if r.azure {
		jobs = "cdc.cdc_jobs"
	}
	var minutes int64
	if err := r.db.QueryRowContext(ctx, "SELECT retention FROM "+jobs+" WHERE database_id = DB_ID() AND job_type = N'cleanup'").Scan(&minutes); err != nil {
		r.f.LogRead(ctx, until, nil, notKnown)
		return
	}
	kept := time.Duration(minutes) * time.Minute
	r.f.LogRead(ctx, until, &kept, keepLonger)
}
