package proof

import (
	"context"
	"slices"
	"strings"

	"dcraft/platform/internal/lake"
)

// beside compares our copy with a table that another tool fills from the same source, such as
// Debezium or Airbyte. The two are never compared with each other: each is compared with the
// source, which is the only one that is right by definition.
type beside struct {
	Name    string     `json:"name"`
	Kind    string     `json:"kind"`
	Reason  string     `json:"reason"` // why the other table could not be compared
	Other   *result    `json:"other"`
	Both    int64      `json:"both_right"`
	Ours    int        `json:"only_ours_wrong"`
	Theirs  int        `json:"only_theirs_wrong"`
	Neither int        `json:"both_wrong"`
	Columns []besideOf `json:"columns"`
}

// besideOf is one column of the source with its types.
type besideOf struct {
	Column     string `json:"column"`
	Source     string `json:"source"`
	Ours       string `json:"ours"`
	Theirs     string `json:"theirs"`
	OursNote   string `json:"ours_note"`
	TheirsNote string `json:"theirs_note"`
	OursWrong  int    `json:"ours_different"`
	TheirWrong int    `json:"theirs_different"`
}

func (c *comparison) beside(ctx context.Context, l *lake.Lake, t *task, _ *people) error {
	b := &beside{Name: t.Other.Name, Kind: t.Other.Kind, Columns: []besideOf{}}
	c.out.Beside = b
	theirs := *t
	theirs.Steps, theirs.Choice = nil, nil // of our connection
	theirs.limited = t.Choice != nil && t.Choice.Columns != nil
	// The other tool knows nothing of the people we erased, nor of our limits of age.
	theirs.Retention, theirs.PersonField, theirs.Suppressed = nil, "", nil
	o, err := openComparison(ctx, c.cp, l, c.job, &theirs, &people{gone: map[string]bool{}}, t.Other, c.stopAt)
	if err == nil {
		defer o.close()
		o.kept = map[string]string{}
		b.Other = o.out
		err = o.compare(ctx)
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err != nil {
		b.Other, b.Reason = nil, err.Error()
		return nil
	}
	b.count(c.kept, o.kept, c.out.SourceRows)
	b.types(c, o)
	c.out.Types, o.out.Types = nil, nil
	return nil
}

// count sorts the rows of the source by who has them right.
func (b *beside) count(ours, theirs map[string]string, rows int64) {
	wrong := int64(0) // rows that the source has
	for key, kind := range ours {
		other, both := theirs[key]
		if both {
			b.Neither++
		} else {
			b.Ours++
		}
		if kind != "extra" || both && other != "extra" {
			wrong++
		}
	}
	for key, kind := range theirs {
		if _, both := ours[key]; both {
			continue
		}
		b.Theirs++
		if kind != "extra" {
			wrong++
		}
	}
	b.Both = max(rows-wrong, 0)
}

func (b *beside) types(ours, theirs *comparison) {
	at := map[string]int{}
	row := func(c *comparison, name string) *besideOf {
		for i := range c.plan.columns { // by the name at the source: each copy can have its own
			if col := &c.plan.columns[i]; col.lake == name && col.src.name != "" {
				name = col.src.name
				break
			}
		}
		low := strings.ToLower(name)
		i, ok := at[low]
		if !ok {
			i = len(b.Columns)
			at[low], b.Columns = i, append(b.Columns, besideOf{Column: name})
		}
		return &b.Columns[i]
	}
	for _, t := range ours.out.Types {
		r := row(ours, t.Column)
		r.Source, r.Ours = t.Source, t.Copy
	}
	for _, t := range theirs.out.Types {
		r := row(theirs, t.Column)
		r.Source, r.Theirs = t.Source, t.Copy
	}
	for _, s := range slices.Concat(ours.out.Rounded, ours.out.Skipped) {
		row(ours, s.Column).OursNote = s.Reason
	}
	for _, s := range slices.Concat(theirs.out.Rounded, theirs.out.Skipped) {
		row(theirs, s.Column).TheirsNote = s.Reason
	}
	for name, n := range ours.out.ByColumn {
		row(ours, name).OursWrong = n
	}
	for name, n := range theirs.out.ByColumn {
		row(theirs, name).TheirWrong = n
	}
}
