// Package scan runs the scan_personal job: it samples a lake table and suggests column tags.
// Values never leave this package. Only column names and counts do.
package scan

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/iceberg-go"
	"github.com/apache/iceberg-go/table"

	"dcraft/platform/internal/access/personal"
	"dcraft/platform/internal/contract"
	"dcraft/platform/internal/lake"
	"dcraft/platform/internal/worker"
)

const (
	sampleRows  = 20000
	sampleFiles = 10
)

// Register adds the job to lakeops.
func Register(w *worker.Worker) {
	l := lake.New(w.CP)
	w.Handle(contract.JobScanPersonal, func(ctx context.Context, job *contract.Job) (any, error) {
		t, err := l.ForJob(ctx, job)
		if err != nil {
			return nil, err
		}
		s, err := sample(ctx, t.Table)
		if err != nil {
			return nil, err
		}
		var saved map[string]any
		code, err := w.CP.Do(ctx, http.MethodPost, "/access/suggestions", nil, map[string]any{
			"job_id": job.ID, "attempt": job.Attempt, "rows": s.rows, "complete": s.complete, "guesses": s.guesses,
		}, &saved)
		if err != nil {
			if code == http.StatusConflict || code == http.StatusUnprocessableEntity {
				err = worker.Permanent(err)
			}
			return nil, fmt.Errorf("store suggestions: %w", err)
		}
		return map[string]any{"rows": s.rows, "files": s.files, "complete": s.complete,
			"columns": s.guesses, "saved": saved}, nil
	})
}

type result struct {
	rows, files int
	complete    bool
	guesses     []personal.Guess
}

// sample reads rows from files spread over the table, not only its first rows.
func sample(ctx context.Context, t *table.Table) (result, error) {
	columns := map[string]*personal.Column{}
	order := make([]string, 0, len(t.Schema().Fields()))
	for _, f := range t.Schema().Fields() {
		columns[f.Name] = &personal.Column{Name: f.Name, Nested: nested(f.Type)}
		order = append(order, f.Name)
	}
	out := result{}
	if t.CurrentSnapshot() != nil {
		scan := t.Scan()
		defer scan.Close()
		tasks, err := scan.PlanFiles(ctx)
		if err != nil {
			return out, fmt.Errorf("list files: %w", err)
		}
		picked := spread(tasks, sampleFiles)
		out.complete = len(picked) == len(tasks)
		for i, task := range picked {
			// Files with few rows leave their share to the ones after them.
			share := (sampleRows - out.rows) / (len(picked) - i)
			n, all, err := readFile(ctx, scan, task, share, columns)
			if err != nil {
				return out, err
			}
			out.rows += n
			out.files++
			out.complete = out.complete && all
		}
	}
	for _, name := range order {
		out.guesses = append(out.guesses, columns[name].Guess(out.complete))
	}
	return out, nil
}

func readFile(ctx context.Context, scan *table.Scan, task table.FileScanTask, limit int,
	columns map[string]*personal.Column) (rows int, all bool, err error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel() // stops readers that are ahead of us once we have enough rows
	// Rows with a deleted key are still in the file, so looking at them is right. To leave them out would mean to hold
	// every deleted key in memory, which can be more than there is.
	task.EqualityDeleteFiles = nil
	_, batches, err := scan.ReadTasks(ctx, []table.FileScanTask{task})
	if err != nil {
		return 0, false, errors.New("a data file could not be read")
	}
	for batch, err := range batches {
		if err != nil {
			// The library's message could quote a value, so it is not passed on.
			return rows, false, fmt.Errorf("a data file could not be read after %d rows", rows)
		}
		n := int(min(batch.NumRows(), int64(limit-rows)))
		for i, field := range batch.Schema().Fields() {
			if c := columns[field.Name]; c != nil {
				look(c, batch.Column(i), n)
			}
		}
		rows += n
		cut := int64(n) < batch.NumRows()
		batch.Release()
		if cut {
			return rows, false, nil
		}
	}
	return rows, true, nil
}

func look(c *personal.Column, values arrow.Array, n int) {
	plain := false
	switch values.DataType().ID() {
	case arrow.BOOL, arrow.FLOAT16, arrow.FLOAT32, arrow.FLOAT64, arrow.DATE32, arrow.DATE64,
		arrow.TIME32, arrow.TIME64, arrow.TIMESTAMP, arrow.DURATION:
		plain = true
	case arrow.BINARY, arrow.LARGE_BINARY, arrow.FIXED_SIZE_BINARY, arrow.BINARY_VIEW:
		return // unreadable to us, so the column stays unchecked
	}
	text, isText := values.(array.StringLike)
	for i := range n {
		switch {
		case values.IsNull(i):
		case plain:
			c.AddPlain()
		case isText:
			c.Add(text.Value(i))
		default:
			c.Add(values.ValueStr(i))
		}
	}
}

func spread(tasks []table.FileScanTask, n int) []table.FileScanTask {
	if len(tasks) <= n {
		return tasks
	}
	out := make([]table.FileScanTask, 0, n)
	for i := range n {
		out = append(out, tasks[i*(len(tasks)-1)/(n-1)])
	}
	return out
}

func nested(t iceberg.Type) []string {
	var out []string
	switch v := t.(type) {
	case *iceberg.StructType:
		for _, f := range v.FieldList {
			out = append(append(out, f.Name), nested(f.Type)...)
		}
	case *iceberg.ListType:
		out = nested(v.Element)
	case *iceberg.MapType:
		out = append(nested(v.KeyType), nested(v.ValueType)...)
	}
	return out
}
