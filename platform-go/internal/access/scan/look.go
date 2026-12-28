package scan

import (
	"context"

	"github.com/apache/iceberg-go/table"

	"dcraft/platform/internal/access/personal"
)

// Look samples a table and says what its columns seem to hold. Values never leave this package.
func Look(ctx context.Context, t *table.Table) (guesses []personal.Guess, rows int, complete bool, err error) {
	s, err := sample(ctx, t)
	return s.guesses, s.rows, s.complete, err
}
