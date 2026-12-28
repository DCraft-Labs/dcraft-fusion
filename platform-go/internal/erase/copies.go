package erase

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"dcraft/platform/internal/contract"
	"dcraft/platform/internal/lake"
)

// A table that is kept with every version of its rows has two companions in the lake: <table>_changes and <table>_history
// (upkeep/versions.go). They hold the same people in the same columns, so a job on the table does them as well. The changes
// come first: what is gone there cannot reach the history any more. The history job never runs at the same time, because
// the jobs of all three share one lock.
func (e *eraser) copies(ctx context.Context, job *contract.Job) ([]*contract.Job, error) {
	if job.DestinationID == nil || job.TableRef == nil {
		return nil, nil
	}
	var out []*contract.Job
	for _, suffix := range []string{lake.ChangesSuffix, lake.HistorySuffix} {
		ref := *job.TableRef + suffix
		t, err := e.lake.Table(ctx, *job.DestinationID, ref)
		if errors.Is(err, lake.ErrNoTable) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("%s: %w", ref, err)
		}
		if t.IsCopy() { // or a table of the customer that only has such a name
			own := *job
			own.TableRef = &ref
			out = append(out, &own)
		}
	}
	return out, nil
}

// withCopies adds the results of the companions to the one of the table, and keeps each of them under its own name.
func withCopies(result any, copies map[string]any) (any, error) {
	if len(copies) == 0 {
		return result, nil
	}
	total, err := plain(result)
	if err != nil {
		return nil, err
	}
	for ref, r := range copies {
		part, err := plain(r)
		if err != nil {
			return nil, err
		}
		add(total, part)
		copies[ref] = part
	}
	total["copies"] = copies
	return total, nil
}

func plain(v any) (map[string]any, error) {
	raw, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	out := map[string]any{}
	d := json.NewDecoder(strings.NewReader(string(raw)))
	d.UseNumber()
	return out, d.Decode(&out)
}

// add sums counts. That a folder was listed only holds when all of them were, and a missing table has no part in it.
func add(total, part map[string]any) {
	missing := total["table_missing"] == true
	for name, v := range part {
		switch v := v.(type) {
		case json.Number:
			have, _ := total[name].(json.Number)
			a, _ := have.Int64()
			b, _ := v.Int64()
			total[name] = json.Number(fmt.Sprint(a + b))
		case map[string]any:
			if name != "requests" {
				continue
			}
			have, _ := total[name].(map[string]any)
			if have == nil {
				have = map[string]any{}
			}
			add(have, v)
			total[name] = have
		case bool:
			if name == "folder_listed" {
				total[name] = v && (missing || total[name] == true)
			}
		}
	}
}
