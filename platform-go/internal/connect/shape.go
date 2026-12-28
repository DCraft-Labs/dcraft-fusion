package connect

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"slices"

	"dcraft/platform/internal/connect/steps"
	"dcraft/platform/internal/keys"
)

// table is a table as its rows arrive, and as they are stored after the transform steps.
type table struct {
	*Target
	out   *Target
	steps []json.RawMessage
	plan  *steps.Plan // nil without steps
	seal  *keys.Plan  // columns to store encrypted, or nil; see sealing.go
	how   *sealed
}

func sameSteps(a, b []json.RawMessage) bool {
	return slices.EqualFunc(a, b, func(x, y json.RawMessage) bool { return bytes.Equal(x, y) })
}

// compile makes the plan of the steps and the stored table. before is the same table until now, or nil.
func (t *table) compile(before *table) error {
	t.out = &Target{Schema: t.Schema, Name: t.Name, Keys: t.Keys, Columns: t.Columns}
	if len(t.steps) > 0 {
		in := make([]steps.Column, len(t.Columns))
		for i, c := range t.Columns {
			in[i] = steps.Column(c)
		}
		var err error
		if t.plan, err = steps.Compile(t.steps, in, t.Keys, Misfits); err != nil {
			return err
		}
		t.out.Columns = nil
		for _, c := range t.plan.Columns() {
			t.out.Columns = append(t.out.Columns, Column(c))
		}
	}
	if t.seal != nil {
		how, columns, err := sealShape(t.seal, t.ref(), t.Keys, t.out.Columns)
		if err != nil {
			return err
		}
		t.how, t.out.Columns = how, columns
	}
	if before == nil {
		return nil
	}
	for _, old := range before.out.Columns { // stored columns never go away
		at := slices.IndexFunc(t.out.Columns, func(c Column) bool { return c.Name == old.Name })
		if at < 0 {
			t.out.Columns = append(slices.Clip(t.out.Columns), old)
		} else if now := t.out.Columns[at].Type; now != old.Type {
			return fmt.Errorf("the changed transform steps or encryption give the column %s the type %s, but it is stored as %s", old.Name, now, old.Type)
		}
	}
	return nil
}

// transform runs the steps. A row they do not work on is set aside: storing it without them could
// show a value that must be masked.
func (d *delivery) transform(ctx context.Context, t *table, rows []Row) ([]Row, error) {
	if err := d.withTokens(ctx, t); err != nil {
		return nil, err
	}
	out := make([]Row, 0, len(rows))
	for _, r := range rows {
		if !r.Delete && t.plan != nil {
			values, err := t.plan.Run(r.Values)
			if err != nil {
				if err := d.rowAside(ctx, t.Target, r.Key, err); err != nil {
					return nil, err
				}
				continue
			}
			r.Values = values
		}
		if !r.Delete && len(r.Values) < len(t.out.Columns) {
			r.Values = append(slices.Clip(r.Values), make([]any, len(t.out.Columns)-len(r.Values))...)
		}
		out = append(out, r)
	}
	if t.how != nil {
		if err := t.how.seal(ctx, d.keys, d.w.Key, out); err != nil {
			return nil, err
		}
	}
	return out, nil
}
