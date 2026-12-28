package copies

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"dcraft/platform/internal/connect"
)

// table is a destination that knows only the columns it was given.
type table struct {
	lister
	columns []string
	asked   []string
}

func (c *table) Prepare(_ context.Context, t *connect.Target) error {
	for _, col := range t.Columns {
		if !slices.Contains(c.columns, col.Name) {
			c.columns = append(c.columns, col.Name)
		}
	}
	return nil
}

func (c *table) Erase(ctx context.Context, t *connect.Target, column string, values []string) (int64, error) {
	c.asked = append(c.asked, column)
	if !slices.ContainsFunc(c.columns, func(name string) bool { return strings.EqualFold(name, column) }) {
		return 0, errors.New("no such column")
	}
	return c.lister.Erase(ctx, t, column, values)
}

func TestEraseByTheHashColumn(t *testing.T) {
	stored := strings.Repeat("ab", 32)
	c := &table{lister: lister{&fake{left: []string{stored, strings.Repeat("cd", 32)}}}, columns: []string{"id", "mail"}}
	p, r, job := setup(t, c)
	p.who, p.column, p.optional = stored, "mail_hash", true
	p.place["sealed"] = map[string]any{"person": "mail", "columns": []string{"mail"}, "hashed": []string{"mail"}}
	out, err := r.guarded(r.erase)(context.Background(), job)
	if err != nil || out.(*result).RowsRemoved != 1 || !slices.Equal(c.asked, []string{"mail_hash"}) {
		t.Fatalf("%+v %v %v", out, err, c.asked)
	}
	if out, err = r.guarded(r.verify)(context.Background(), job); err != nil || *out.(*result).Found != 0 || out.(*result).ValuesRead != 1 {
		t.Fatalf("%+v %v", out, err)
	}
	// Without the option a missing column stays an error: somebody has to look at the table rule.
	p.optional, c.columns = false, []string{"id", "mail"}
	if _, err = r.guarded(r.erase)(context.Background(), job); err == nil {
		t.Fatal("a missing column was taken for an empty one")
	}
}
