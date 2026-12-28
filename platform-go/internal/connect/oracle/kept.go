package oracle

import (
	"context"
	"log/slog"
	"time"
)

const (
	keepLonger = "Oracle deletes archived logs by the rules of its administrator, so this time can change. To keep them longer in RMAN: " +
		"CONFIGURE ARCHIVELOG DELETION POLICY, and a larger DB_RECOVERY_FILE_DEST_SIZE."
	allThere = "All archived logs are still there, so nothing was deleted yet."
)

// tell says from where the log is still needed and how much of it Oracle has. Nothing depends on it,
// so a failure does not stop the source.
func (r *reader) tell(ctx context.Context) {
	if !r.f.LogDue() {
		return
	}
	// Both times are ages in seconds by the clock of the server. An open transaction needs the log from
	// where it began. A file that is not archived yet cannot be deleted.
	var first, oldest, age *float64
	err := r.data.QueryRowContext(ctx, `SELECT MIN(SEQUENCE#), (SYSDATE - MIN(FIRST_TIME)) * 86400,
  (SYSDATE - MAX(CASE WHEN FIRST_CHANGE# <= TO_NUMBER(:1) AND NEXT_CHANGE# > TO_NUMBER(:2) THEN FIRST_TIME END)) * 86400
FROM V$ARCHIVED_LOG WHERE NAME IS NOT NULL AND DELETED = 'NO' AND STATUS = 'A' AND STANDBY_DEST = 'NO' AND RESETLOGS_CHANGE# = TO_NUMBER(:3)`,
		decimal(r.st.From), decimal(r.st.From), r.resetlogs).Scan(&first, &oldest, &age)
	if err != nil {
		slog.Warn("the age of the archived logs could not be read", "err", explain(err))
		return
	}
	until := time.Now()
	if age != nil {
		until = until.Add(-time.Duration(*age * float64(time.Second)))
	}
	if first == nil || *first <= 1 {
		r.f.LogRead(ctx, until, nil, allThere)
		return
	}
	kept := time.Duration(*oldest * float64(time.Second))
	r.f.LogRead(ctx, until, &kept, keepLonger)
}
