package lake

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"strings"
	"time"

	"github.com/apache/iceberg-go/table"
)

// ErrNothingToCommit may be returned by a stage function to end Commit without a commit.
var ErrNothingToCommit = errors.New("nothing to commit")

const (
	commitAttempts = 40
	maxCommitWait  = 5 * time.Second
)

// Commit applies stage to the newest version of the table and commits it. When another
// writer commits first, it reloads the table and calls stage again with a new transaction,
// so stage must do only quick work and must check its assumptions against the table it is
// given: files it wants to replace may be gone, new deletes may have arrived. The table it is
// given reads manifests from memory.
//
// The sink commits about once a second and always wins a race it entered first, which is why
// there are many attempts with short, uneven waits. A commit whose outcome is unknown is not
// retried here: it may have succeeded.
func (t *Table) Commit(ctx context.Context, stage func(ctx context.Context, now *Table, tx *table.Transaction) error) (*Table, error) {
	name := strings.Join(t.Identifier(), ".")
	var last error
	for attempt := range commitAttempts {
		if attempt > 0 {
			wait := min(50*time.Millisecond<<min(attempt, 8), maxCommitWait)
			select {
			case <-ctx.Done():
				return nil, context.Cause(ctx)
			case <-time.After(wait/4 + rand.N(wait)):
			}
		}
		now, err := t.Reload(ctx)
		if err != nil {
			return nil, err
		}
		if err := now.warm(ctx); err != nil {
			return nil, fmt.Errorf("read the manifests of %s: %w", name, err)
		}
		now = now.staging()
		tx := now.NewTransaction()
		if err := stage(ctx, now, tx); err != nil {
			if errors.Is(err, ErrNothingToCommit) {
				return t.after(now.Table), nil
			}
			return nil, err
		}
		done, err := tx.Commit(ctx)
		if done != nil && err != nil {
			// Committed. Only the clean-up after it failed, and orphan removal covers that.
			slog.Warn("clean-up after a commit failed", "table", name, "err", err)
			err = nil
		}
		if err == nil {
			return t.after(done), nil
		}
		if !errors.Is(err, table.ErrCommitFailed) && !errors.Is(err, table.ErrCommitDiverged) {
			return nil, fmt.Errorf("commit to %s: %w", name, err)
		}
		last = err
	}
	return nil, fmt.Errorf("commit to %s: other writers won %d times in a row: %w", name, commitAttempts, last)
}
