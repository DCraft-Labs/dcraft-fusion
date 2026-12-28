package scan

import (
	"context"
	"errors"
	"fmt"
	"os"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// Postgres opens a session that cannot change anything. address may be empty: then PGHOST and the
// other usual variables count, and the file .pgpass.
func openPostgres(ctx context.Context, address string) (*pgx.Conn, error) {
	cfg, err := pgx.ParseConfig(address)
	if err != nil {
		return nil, errors.New("the address of the database cannot be read. It looks like postgresql://user@host:5432/database") // the error could repeat a password
	}
	cfg.RuntimeParams["default_transaction_read_only"] = "on"
	cfg.RuntimeParams["statement_timeout"] = "60000"
	cfg.RuntimeParams["lock_timeout"] = "2000"
	cfg.RuntimeParams["application_name"] = "dcraft scan"
	if cfg.ConnectTimeout == 0 {
		cfg.ConnectTimeout = 15 * time.Second
	}
	conn, err := pgx.ConnectConfig(ctx, cfg)
	if err != nil {
		return nil, fmt.Errorf("the database %s cannot be opened: %s", cfg.Host, why(err))
	}
	return conn, nil
}

// why is the server's own reason, without what was sent.
func why(err error) string {
	var pg *pgconn.PgError
	if errors.As(err, &pg) {
		return pg.Message
	}
	var parse *pgconn.ParseConfigError
	if errors.As(err, &parse) {
		return "the settings are not valid"
	}
	if errors.Is(err, os.ErrDeadlineExceeded) || errors.Is(err, context.DeadlineExceeded) {
		return "it did not answer in time"
	}
	var net *pgconn.ConnectError
	if errors.As(err, &net) {
		if inner := errors.Unwrap(net); inner != nil {
			return inner.Error()
		}
	}
	return err.Error()
}

func denied(err error) bool {
	var pg *pgconn.PgError
	return errors.As(err, &pg) && pg.Code == "42501"
}

// log is what the server says about its change log.
type wal struct {
	version              int
	standby              bool
	level                string
	max, slotLimit, keep int64 // bytes; slotLimit is -1 without a limit
	size                 int64 // -1: not allowed to see
	segments             int
	slots                []slot
	archive              bool
	archiveFailing       bool
	archiveFailed        int64
	prepared             int
	longest              time.Duration
}

type slot struct {
	name, plugin, kind, status string
	active                     bool
	held                       int64 // bytes of log that it keeps
	safe                       *int64
	idle                       *time.Time
}

// PostgresLog looks at the space that the change log takes, and at who keeps it.
func PostgresLog(ctx context.Context, address string) (*Report, error) {
	conn, err := openPostgres(ctx, address)
	if err != nil {
		return nil, err
	}
	defer conn.Close(context.WithoutCancel(ctx))
	w, err := readLog(ctx, conn)
	if err != nil {
		return nil, fmt.Errorf("the database did not answer a question: %s", why(err))
	}
	r := &Report{Title: "Change log of a PostgreSQL server", Of: "Database " + conn.Config().Host, Taken: time.Now()}
	w.judge(r, time.Now())
	return r, nil
}

func readLog(ctx context.Context, conn *pgx.Conn) (*wal, error) {
	w := &wal{size: -1}
	err := conn.QueryRow(ctx, `SELECT current_setting('server_version_num')::int, pg_is_in_recovery(), current_setting('wal_level'),
		pg_size_bytes(current_setting('max_wal_size')), current_setting('archive_mode') <> 'off'`).Scan(&w.version, &w.standby, &w.level, &w.max, &w.archive)
	if err != nil {
		return nil, err
	}
	w.slotLimit = -1
	if w.version >= 130000 {
		if err := conn.QueryRow(ctx, `SELECT CASE WHEN a.setting::bigint < 0 THEN -1 ELSE a.setting::bigint * 1048576 END, b.setting::bigint * 1048576
			FROM pg_settings a, pg_settings b WHERE a.name = 'max_slot_wal_keep_size' AND b.name = 'wal_keep_size'`).Scan(&w.slotLimit, &w.keep); err != nil {
			return nil, err
		}
	}
	err = conn.QueryRow(ctx, `SELECT coalesce(sum(size), 0)::bigint, count(*)::int FROM pg_ls_waldir()`).Scan(&w.size, &w.segments)
	if denied(err) {
		w.size = -1
	} else if err != nil {
		return nil, err
	}
	if err := w.readSlots(ctx, conn); err != nil {
		return nil, err
	}
	if err := conn.QueryRow(ctx, `SELECT failed_count, last_failed_time IS NOT NULL AND (last_archived_time IS NULL OR last_failed_time > last_archived_time)
		FROM pg_stat_archiver`).Scan(&w.archiveFailed, &w.archiveFailing); err != nil {
		return nil, err
	}
	var seconds float64
	err = conn.QueryRow(ctx, `SELECT (SELECT count(*) FROM pg_prepared_xacts)::int,
		coalesce((SELECT max(extract(epoch FROM now() - xact_start)) FROM pg_stat_activity WHERE backend_type = 'client backend' AND pid <> pg_backend_pid()), 0)::float8`).
		Scan(&w.prepared, &seconds)
	w.longest = time.Duration(seconds * float64(time.Second))
	return w, err
}

func (w *wal) readSlots(ctx context.Context, conn *pgx.Conn) error {
	now, status, safe, idle := "pg_current_wal_lsn()", "wal_status", "safe_wal_size", "NULL::timestamptz"
	if w.standby {
		now = "pg_last_wal_receive_lsn()"
	}
	if w.version < 130000 {
		status, safe = "''", "NULL::bigint"
	}
	if w.version >= 170000 {
		idle = "inactive_since"
	}
	rows, err := conn.Query(ctx, `SELECT slot_name::text, coalesce(plugin::text, ''), slot_type, active, coalesce(`+status+`, ''),
		coalesce(pg_wal_lsn_diff(`+now+`, restart_lsn), 0)::bigint, `+safe+`, `+idle+` FROM pg_replication_slots ORDER BY 6 DESC`)
	if err != nil {
		return err
	}
	w.slots, err = pgx.CollectRows(rows, func(row pgx.CollectableRow) (s slot, err error) {
		return s, row.Scan(&s.name, &s.plugin, &s.kind, &s.active, &s.status, &s.held, &s.safe, &s.idle)
	})
	return err
}

const longTransaction = time.Hour

func (w *wal) judge(r *Report, now time.Time) {
	r.fact("Version", "%d", w.version/10000)
	if w.size >= 0 {
		r.fact("Log on disk", "%s in %s", size(w.size), some(w.segments, "file", "files"))
	} else {
		r.fact("Log on disk", "%s", Unknown)
		r.find(Unknown, "The size of the log on disk could not be read.", "This login may not look into the folder of the log.", "Give it the role pg_monitor, and scan again.")
	}
	r.fact("Slots", "%d", len(w.slots))
	limit := "none"
	if w.slotLimit >= 0 {
		limit = size(w.slotLimit)
	}
	r.fact("Limit for slots", "%s", limit)
	r.fact("Setting wal_level", "%s", w.level)

	table := Table{Title: "Slots", Head: []string{"Slot", "Kind", "Plugin", "In use", "Keeps", "State", "Room left", "Idle since"}}
	worst := int64(0)
	for _, s := range w.slots {
		worst = max(worst, s.held)
		room, idle := "no limit", ""
		if s.safe != nil {
			room = size(max(*s.safe, 0))
		}
		if s.idle != nil && !s.active {
			idle = s.idle.UTC().Format(time.DateTime)
		}
		used := "no"
		if s.active {
			used = "yes"
		}
		table.Rows = append(table.Rows, []string{s.name, s.kind, s.plugin, used, size(s.held), s.status, room, idle})
		since := ""
		if idle != "" {
			since = " for " + ago(now.Sub(*s.idle))
		}
		switch {
		case s.status == "lost":
			r.find(Problem, "The slot "+s.name+" has lost its place.", "The server removed log that it still needed. Whoever reads from it has a gap.", "Load its tables again, then drop the slot and make a new one.")
		case !s.active && s.held > 1<<30:
			r.find(Problem, fmt.Sprintf("Nobody has read from the slot %s%s, and it keeps %s of log.", s.name, since, size(s.held)),
				"The log grows until the disk is full. Then the database stops.", "Start its reader again, or drop the slot if nobody needs it: SELECT pg_drop_replication_slot(…).")
		case !s.active:
			r.find(Look, "Nobody reads from the slot "+s.name+since+".", fmt.Sprintf("It keeps %s of log, and this grows with every change.", size(s.held)), "Start its reader again, or drop the slot if nobody needs it.")
		case s.held > max(w.max, 1<<30)*2:
			r.find(Problem, fmt.Sprintf("The reader of the slot %s is %s behind.", s.name, size(s.held)), "The server keeps all of it on disk until it was read.", "Look at why the reader is slow.")
		}
	}
	if len(w.slots) > 0 && w.slotLimit < 0 && w.version >= 130000 {
		r.find(Look, "Slots may keep log without a limit.", "One reader that stops can fill the disk of the server.",
			"Set max_slot_wal_keep_size to what the disk can spare. A reader that falls behind further has to load its tables again.")
	}
	if w.size > 0 && w.size > 2*max(w.max, w.keep) && worst < w.size/2 {
		r.find(Look, fmt.Sprintf("The log takes %s, more than twice of max_wal_size (%s), and slots do not explain it.", size(w.size), size(w.max)),
			"", "Look at archiving, at wal_keep_size and at replicas that are behind.")
	}
	if w.archiveFailing {
		r.find(Problem, "The last try to archive the log failed.", fmt.Sprintf("It failed %d times since the statistics were reset. The server keeps every file until it is archived.", w.archiveFailed), "Look at archive_command and at the place it writes to.")
	}
	if w.prepared > 0 {
		r.find(Look, fmt.Sprintf("%s for a decision (two-phase commit).", some(w.prepared, "prepared transaction waits", "prepared transactions wait")), "Slots cannot move past them, so the log grows.", "Commit or roll back what is left over: see pg_prepared_xacts.")
	}
	if w.longest > longTransaction {
		r.find(Look, "A transaction has been open for "+ago(w.longest)+".", "The log since its start stays, and dead rows cannot be cleaned up.", "Find it in pg_stat_activity.")
	}
	if len(r.Findings) == 0 {
		r.find(Fine, "The log takes no more space than its settings say.", "", "")
	}
	r.Tables = append(r.Tables, table)
	r.Limits = append(r.Limits, "This is one moment. Whether the log grows shows only in a second scan, or in monitoring.")
	if w.level != "logical" {
		r.Limits = append(r.Limits, "wal_level is "+w.level+". To follow changes of rows it has to be logical, which needs a restart of the server.")
	}
}
