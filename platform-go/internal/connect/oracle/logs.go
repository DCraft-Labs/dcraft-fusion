package oracle

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"time"

	"dcraft/platform/internal/connect"
)

const windowBytes = 1 << 30 // log that is read at once

// file is one log file: an archived one, or an online one that has not been archived yet.
type file struct {
	seq         uint64
	first, next uint64 // SCNs from first up to, but without, next
	bytes       uint64
	path        string
	online      bool
}

func scn(text string) (uint64, error) {
	n, err := strconv.ParseUint(text, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("Oracle gave an SCN that is not a number")
	}
	return n, nil
}

// now returns the present SCN. The log up to it may not be on disk yet: see written.
func (s *source) now(ctx context.Context) (uint64, error) {
	var text string
	if err := s.mine.QueryRowContext(ctx, "SELECT TO_CHAR(CURRENT_SCN) FROM V$DATABASE").Scan(&text); err != nil {
		return 0, explain(err)
	}
	return scn(text)
}

// written returns the SCN of the last write to the log. More with the same SCN can still follow,
// so only what is older is complete.
func (s *source) written(ctx context.Context) (uint64, error) {
	var text string
	if err := s.mine.QueryRowContext(ctx, "SELECT TO_CHAR(MAX(LAST_REDO_CHANGE#)) FROM V$THREAD WHERE ENABLED <> 'DISABLED'").Scan(&text); err != nil {
		return 0, explain(err)
	}
	return scn(text)
}

func (s *source) files(ctx context.Context, query string, online bool, args ...any) ([]file, error) {
	rows, err := s.mine.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, explain(err)
	}
	defer rows.Close()
	var out []file
	for rows.Next() {
		var n [4]string
		f := file{online: online}
		if err := rows.Scan(&n[0], &n[1], &n[2], &n[3], &f.path); err != nil {
			return nil, explain(err)
		}
		for i, to := range []*uint64{&f.seq, &f.first, &f.next, &f.bytes} {
			if *to, err = scn(n[i]); err != nil {
				return nil, err
			}
		}
		out = append(out, f)
	}
	return out, explain(rows.Err())
}

func (s *source) online(ctx context.Context) ([]file, error) {
	return s.files(ctx, `SELECT TO_CHAR(l.SEQUENCE#), TO_CHAR(l.FIRST_CHANGE#), TO_CHAR(l.NEXT_CHANGE#), TO_CHAR(l.BYTES), MIN(f.MEMBER)
FROM V$LOG l JOIN V$LOGFILE f ON f.GROUP# = l.GROUP# WHERE l.STATUS <> 'UNUSED' AND f.TYPE = 'ONLINE' AND f.STATUS IS NULL
GROUP BY l.SEQUENCE#, l.FIRST_CHANGE#, l.NEXT_CHANGE#, l.BYTES`, true)
}

// logs finds the files that hold the log of both SCNs and everything between. It may choose an
// earlier end, so that one step does not take too long.
func (s *source) logs(ctx context.Context, from, to uint64) ([]file, uint64, error) {
	for try := 0; ; try++ {
		online, err := s.online(ctx) // first: a file that is archived meanwhile is then in both
		if err != nil {
			return nil, 0, err
		}
		archived, err := s.files(ctx, `SELECT TO_CHAR(SEQUENCE#), TO_CHAR(FIRST_CHANGE#), TO_CHAR(NEXT_CHANGE#), TO_CHAR(BLOCKS * BLOCK_SIZE), MAX(NAME)
FROM V$ARCHIVED_LOG WHERE NAME IS NOT NULL AND DELETED = 'NO' AND STATUS = 'A' AND STANDBY_DEST = 'NO' AND RESETLOGS_CHANGE# = TO_NUMBER(:1) AND NEXT_CHANGE# > TO_NUMBER(:2)
GROUP BY SEQUENCE#, FIRST_CHANGE#, NEXT_CHANGE#, BLOCKS * BLOCK_SIZE`, false, s.resetlogs, strconv.FormatUint(from, 10))
		if err != nil {
			return nil, 0, err
		}
		files, end, ok := cover(archived, online, from, to)
		if ok {
			return files, end, nil
		}
		if try == 5 { // it was not just a file on its way from one list to the other
			return nil, 0, connect.Lost(fmt.Errorf("the archived logs from SCN %d on are gone. They are needed because reading stopped for too long, or because a transaction is open since then. "+
				"Keep archived logs longer, end very old transactions, and load this source again", from))
		}
		select {
		case <-ctx.Done():
			return nil, 0, ctx.Err()
		case <-time.After(2 * time.Second):
		}
	}
}

// cover puts the files in order without a hole. ok is false when something is missing.
func cover(archived, online []file, from, to uint64) (files []file, end uint64, ok bool) {
	all := map[uint64]file{}
	for _, f := range online {
		all[f.seq] = f
	}
	for _, f := range archived {
		all[f.seq] = f // these cannot be overwritten while they are read
	}
	var list []file
	for _, f := range all {
		list = append(list, f)
	}
	slices.SortFunc(list, func(a, b file) int {
		if a.seq < b.seq {
			return -1
		}
		return 1
	})
	var size uint64
	for _, f := range list {
		if f.next <= from {
			continue
		}
		if len(files) == 0 && f.first > from || len(files) > 0 && f.seq != files[len(files)-1].seq+1 {
			return nil, 0, false
		}
		files, size = append(files, f), size+f.bytes
		if f.next > to {
			return files, to, true
		}
		if size >= windowBytes {
			return files, f.next - 1, true
		}
	}
	return nil, 0, false
}

// kept tells whether none of the online files was overwritten since they were chosen.
func (s *source) kept(ctx context.Context, files []file) error {
	var now []file
	for _, f := range files {
		if !f.online {
			continue
		}
		if now == nil {
			var err error
			if now, err = s.online(ctx); err != nil {
				return err
			}
		}
		if !slices.ContainsFunc(now, func(g file) bool { return g.seq == f.seq && g.path == f.path }) {
			return errOverwritten
		}
	}
	return nil
}
