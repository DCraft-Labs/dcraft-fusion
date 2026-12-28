package snowflake

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	"dcraft/platform/internal/connect"
	"dcraft/platform/internal/connect/warehouse"
)

func (d *destination) Apply(ctx context.Context, t *connect.Target, rows []connect.Row) error {
	if len(rows) == 0 {
		return nil
	}
	rows, err := limits.Fit(t, rows)
	if err != nil {
		return err
	}
	// The stage is made before the transaction, which a CREATE would end.
	if err := d.makeStage(ctx, t); err != nil {
		return err
	}
	file, err := lines(t, rows)
	if err != nil {
		return err
	}
	noting, err := d.notes(ctx, t)
	if err != nil {
		return err
	}
	d.files++
	name := fmt.Sprintf("batch-%d.json.gz", d.files)
	if err := d.upload(ctx, name, file); err != nil {
		return err
	}
	err = d.transaction(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, d.merge(t, name)); err != nil || !noting {
			return refused(err)
		}
		_, err := tx.ExecContext(ctx, d.note(t, name))
		return refused(err)
	})
	if err == nil || ctx.Err() == nil {
		// Only to save space: the files go with the session.
		if e := d.exec(ctx, "REMOVE "+d.at(name)); e != nil {
			slog.Warn("a file stays on the temporary Snowflake stage until the session ends")
		}
	}
	return err
}

func (d *destination) at(name string) string { return "@" + d.stage + "/" + name }

func (d *destination) upload(ctx context.Context, name string, file []byte) error {
	c, err := d.session(ctx)
	if err != nil {
		return err
	}
	err = c.Raw(func(raw any) error {
		up, ok := raw.(interface {
			UploadStream(ctx context.Context, stage, name string, src io.Reader) error
		})
		if !ok {
			return errors.New("this Snowflake driver cannot upload")
		}
		return up.UploadStream(ctx, d.stage, name, bytes.NewReader(file))
	})
	if err != nil {
		return fmt.Errorf("the batch could not be uploaded: %w", refused(err))
	}
	return nil
}

// lines writes one JSON object per row: k0, k1 for the keys, c0, c1 for the columns, d for a delete.
// Every value is text, so that no number loses digits. NULL is left out.
func lines(t *connect.Target, rows []connect.Row) ([]byte, error) {
	var out bytes.Buffer
	enc := json.NewEncoder(&out)
	enc.SetEscapeHTML(false)
	for _, r := range rows {
		line := make(map[string]string, len(t.Keys)+len(r.Values)+1)
		for i, v := range r.Key {
			line["k"+strconv.Itoa(i)] = text(typeIn(t, t.Keys[i]), v)
		}
		if r.Delete {
			line["d"] = "true"
		}
		for i, v := range r.Values {
			if v != nil {
				line["c"+strconv.Itoa(i)] = text(t.Columns[i].Type, v)
			}
		}
		if err := enc.Encode(line); err != nil {
			return nil, connect.BadRow(errors.New("a row cannot be written as JSON"))
		}
	}
	return out.Bytes(), nil
}

func typeIn(t *connect.Target, name string) string {
	return columnOf(t, name).Type
}

func columnOf(t *connect.Target, name string) connect.Column {
	return t.Columns[slices.IndexFunc(t.Columns, func(c connect.Column) bool { return c.Name == name })]
}

func text(kind string, v any) string {
	switch x := v.(type) {
	case string:
		if kind == connect.Time {
			if n, err := warehouse.Clock(x); err == nil {
				return time.UnixMicro(n).UTC().Format("15:04:05.000000")
			}
		}
		return x
	case float64:
		switch {
		case math.IsNaN(x):
			return "NaN"
		case math.IsInf(x, 1):
			return "inf"
		case math.IsInf(x, -1):
			return "-inf"
		}
		bits := 64
		if kind == connect.Float {
			bits = 32
		}
		return strconv.FormatFloat(x, 'g', -1, bits)
	case time.Time:
		switch kind {
		case connect.Date:
			return x.Format("2006-01-02")
		case connect.Timestamptz:
			return x.UTC().Format("2006-01-02T15:04:05.000000") + "+00:00"
		}
		return x.Format("2006-01-02T15:04:05.000000")
	case []byte:
		return base64.StdEncoding.EncodeToString(x)
	case json.RawMessage:
		return string(x)
	}
	return fmt.Sprint(v)
}

func (d *destination) merge(t *connect.Target, file string) string {
	var from, on, set, names, values []string
	for i, k := range t.Keys {
		c := columnOf(t, k)
		from = append(from, fmt.Sprintf(typeOf(c).read, fmt.Sprintf("$1:k%d::VARCHAR", i))+fmt.Sprintf(" AS k%d", i))
		on = append(on, fmt.Sprintf("t.%s = s.k%d", quote(d.name(k)), i))
	}
	for i, c := range t.Columns {
		from = append(from, fmt.Sprintf(typeOf(c).read, fmt.Sprintf("$1:c%d::VARCHAR", i))+fmt.Sprintf(" AS c%d", i))
		names, values = append(names, quote(d.name(c.Name))), append(values, fmt.Sprintf("s.c%d", i))
		if !slices.Contains(t.Keys, c.Name) {
			set = append(set, fmt.Sprintf("t.%s = s.c%d", quote(d.name(c.Name)), i))
		}
	}
	return "MERGE INTO " + d.table(t) + " t USING (SELECT " + strings.Join(from, ", ") + ", $1:d::VARCHAR IS NOT NULL AS d FROM " + d.at(file) + ") s ON " +
		strings.Join(on, " AND ") + " WHEN MATCHED AND s.d THEN DELETE WHEN MATCHED THEN UPDATE SET " + strings.Join(set, ", ") +
		" WHEN NOT MATCHED AND NOT s.d THEN INSERT (" + strings.Join(names, ", ") + ") VALUES (" + strings.Join(values, ", ") + ")"
}

// Truncate deletes in a transaction, for the same reason as Apply: see the top of the package.
func (d *destination) Truncate(ctx context.Context, t *connect.Target) error {
	return d.transaction(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, "DELETE FROM "+d.table(t))
		return explain(err)
	})
}

// Erase deletes the rows of the people. Snowflake keeps deleted rows for the days of Time Travel
// that the table has, and after that seven days in Fail-safe unless the table is transient. No
// statement can shorten Fail-safe.
func (d *destination) Erase(ctx context.Context, t *connect.Target, column string, values []string) (int64, error) {
	hashes := warehouse.Hashes(values)
	if len(hashes) == 0 {
		return 0, nil
	}
	col, err := warehouse.Column(t, column)
	if err != nil {
		return 0, err
	}
	noted := false // a reload keeps the keys that arrived in a table of its own
	if slices.Contains(t.Keys, col.Name) {
		have, err := d.columns(ctx, written(t))
		if err != nil {
			return 0, err
		}
		noted = len(have) > 0
	}
	var gone int64
	err = d.transaction(ctx, func(tx *sql.Tx) error {
		where := " WHERE SHA2(LOWER(TRIM(TO_VARCHAR(" + quote(d.name(col.Name)) +
			"), ' \\t\\n\\r\\f')), 256) IN ('" + strings.Join(hashes, "', '") + "')"
		if noted {
			if _, err := tx.ExecContext(ctx, "DELETE FROM "+d.table(written(t))+where); err != nil {
				return explain(err)
			}
		}
		res, err := tx.ExecContext(ctx, "DELETE FROM "+d.table(t)+where)
		if err != nil {
			return explain(err)
		}
		gone, err = res.RowsAffected()
		return explain(err)
	})
	if err != nil {
		return 0, err
	}
	return gone, nil
}
