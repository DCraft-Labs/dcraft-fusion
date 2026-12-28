package oracle

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"dcraft/platform/internal/connect"
)

// Check tests the settings of the database, every right, and LogMiner itself.
func (s *source) Check(ctx context.Context) error {
	if err := s.settings(ctx); err != nil {
		return err
	}
	if err := s.probe(ctx); err != nil {
		return err
	}
	tables, err := s.tables(ctx, "", "")
	if err != nil {
		return err
	}
	var why string
	for _, t := range tables {
		err := t.usable(s)
		if err == nil {
			return nil // a table that is not ready says so when it is chosen
		}
		if why == "" {
			why = " For example: " + err.Error()
		}
	}
	if why == "" {
		return connect.Fatal(fmt.Errorf("the login sees no tables. Run for each that should be copied: GRANT SELECT ON <schema>.<table> TO %s", s.grantee()))
	}
	return connect.Fatal(errors.New("no table is ready to be copied." + why))
}

// settings tells which settings of the database and which rights are missing.
func (s *source) settings(ctx context.Context) error {
	var views []string
	for _, v := range []string{"V$LOG", "V$LOGFILE", "V$ARCHIVED_LOG", "V$THREAD"} {
		if ok, err := may(ctx, s, v, false); err != nil {
			return err
		} else if !ok {
			views = append(views, v)
		}
	}
	if ok, err := may(ctx, s, "V$TRANSACTION", true); err != nil {
		return err
	} else if !ok {
		views = append(views, "V$TRANSACTION")
	}
	if len(views) > 0 {
		return s.refused(views)
	}
	if s.mode != "READ WRITE" {
		return connect.Fatal(fmt.Errorf("the database is open as %s. Changes can only be read from the primary database", s.mode))
	}
	var threads int
	if err := s.mine.QueryRowContext(ctx, "SELECT COUNT(*) FROM V$THREAD WHERE ENABLED <> 'DISABLED'").Scan(&threads); err != nil {
		return explain(err)
	}
	if threads != 1 {
		return connect.Fatal(fmt.Errorf("the database has %d redo threads. Real Application Clusters with more than one instance is not supported", threads))
	}
	var missing []string
	if !s.archives {
		missing = append(missing, "SHUTDOWN IMMEDIATE; STARTUP MOUNT; ALTER DATABASE ARCHIVELOG; ALTER DATABASE OPEN (keeps the log, and restarts the database)")
	}
	if !s.minimal {
		missing = append(missing, "ALTER DATABASE ADD SUPPLEMENTAL LOG DATA (adds what LogMiner needs to the log)")
	}
	if len(missing) > 0 {
		return connect.Fatal(fmt.Errorf("the database is not ready. As SYSDBA run: %s", strings.Join(missing, "; then ")))
	}
	return nil
}

func may(ctx context.Context, s *source, view string, inside bool) (bool, error) {
	db := s.mine
	if inside {
		db = s.data
	}
	var n int
	err := db.QueryRowContext(ctx, "SELECT COUNT(*) FROM "+view+" WHERE ROWNUM = 1").Scan(&n)
	if c := code(err); c == 942 || c == 1031 {
		return false, nil
	}
	return true, explain(err)
}

// probe reads a little of the present log.
func (s *source) probe(ctx context.Context) error {
	m := &miner{source: s}
	defer m.close()
	now, err := s.written(ctx)
	if err != nil {
		return err
	}
	files, to, err := s.logs(ctx, now, now)
	if err != nil {
		return err
	}
	return m.read(ctx, files, now, to, "OPERATION_CODE = 5", func([]line) error { return nil })
}
