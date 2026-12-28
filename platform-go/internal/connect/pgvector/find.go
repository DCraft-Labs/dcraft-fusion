package pgvector

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"

	"dcraft/platform/internal/connect"
	"dcraft/platform/internal/connect/vectors"
)

// wordIndex cuts text into words. Without word forms it uses the rules of no language; with
// them, a text has its words in the forms of every language that was chosen.
func (s *store) wordIndex() string {
	if len(s.cfg.Forms) == 0 {
		return "to_tsvector('simple'::regconfig, _cdc_text)"
	}
	return "(" + s.perForm("to_tsvector('%s'::regconfig, _cdc_text)") + ")"
}

func (s *store) perForm(sql string) string {
	forms := s.cfg.Forms
	if len(forms) == 0 {
		forms = []string{"simple"}
	}
	parts := make([]string, len(forms))
	for i, l := range forms { // names from vectors.Languages, never what somebody typed
		parts[i] = fmt.Sprintf(sql, l)
	}
	return strings.Join(parts, " || ")
}

// wordsName is another name for other forms, so that an index with the old rules is not taken for the new.
func (s *store) wordsName(table string) string {
	return index(table, strings.Join(append([]string{"words"}, s.cfg.Forms...), "_"))
}

// Ready looks which version answers.
func (s *store) Ready(ctx context.Context) error {
	var version *string
	if err := s.pool.QueryRow(ctx, "SELECT (SELECT extversion FROM pg_extension WHERE extname = 'vector')").Scan(&version); err != nil {
		return explain(err)
	}
	on := version != nil && atLeast(*version, 0, 8)
	s.on = &on
	return nil
}

func (s *store) Words(ctx context.Context, p *vectors.Place) (there bool, err error) {
	name := s.wordsName(p.Table)
	if p.Schema != "" {
		name = q(p.Schema) + "." + name
	}
	err = s.pool.QueryRow(ctx, "SELECT to_regclass($1) IS NOT NULL", name).Scan(&there)
	return there, wrap(err)
}

func (s *store) Remove(ctx context.Context, p *vectors.Place) error {
	names := records(p)
	if !p.RecordsOnly {
		names += ", " + pieces(p)
	}
	_, err := s.pool.Exec(ctx, "DROP TABLE IF EXISTS "+names)
	return wrap(err)
}

// distances are ordered so that smaller is nearer, as the operators return them.
var distances = map[string]string{"cosine": "<=>", "dot": "<#>", "l2": "<->"}

// Find asks PostgreSQL with the rights in the same query. The vector index goes through the
// nearest pieces and leaves out what may not be seen; when that ends before enough are found,
// for somebody who may see little, the rows are picked by their rights instead and all compared.
func (s *store) Find(ctx context.Context, p *vectors.Place, x vectors.Query) (out []vectors.Hit, err error) {
	if x.Words != "" {
		return s.find(ctx, p, x, "0", false)
	}
	near := q(vectors.FieldVector) + " " + distances[p.Metric] + " $1::text::" + s.vectorType()
	if s.cfg.Dims <= mostHalfvec {
		if out, err = s.find(ctx, p, x, near, true); err != nil || len(out) >= x.Limit {
			return out, err
		}
	}
	return s.find(ctx, p, x, "("+near+") + 0", false) // not the expression of the index
}

func (s *store) find(ctx context.Context, p *vectors.Place, x vectors.Query, near string, byIndex bool) (out []vectors.Hit, err error) {
	args := []any{literal(x.Vector)}
	from, order, where := pieces(p)+" t", near, []string{}
	if x.Words != "" {
		args[0] = x.Words
		// One of the words is enough; the rank says how many there are.
		from += ", (SELECT " + s.perForm("replace(plainto_tsquery('%s', $1)::text, ' & ', ' | ')::tsquery") + " AS asked) w"
		where = append(where, s.wordIndex()+" @@ w.asked")
		order = "-ts_rank_cd(" + s.wordIndex() + ", w.asked, 1)"
	}
	add := func(v any) string { args = append(args, v); return fmt.Sprintf("$%d", len(args)) }
	for _, w := range x.Who {
		where = append(where, q(vectors.FieldReaders)+" && "+add(w.Readers)+"::text[]", q(vectors.FieldLimited)+" && "+add(w.Limited)+"::text[]")
	}
	for _, e := range x.Where {
		kind := sqlType(e.Column.Type)
		if kind == "jsonb" {
			return nil, connect.Fatal(fmt.Errorf("the column %s cannot be a condition, because it is nested", e.Column.Name))
		}
		where = append(where, q(e.Column.Name)+" = "+add(fmt.Sprint(e.Value))+"::text::"+kind)
	}
	sql := fmt.Sprintf("SELECT %s::text, %s, %s, %s, %s, to_jsonb(t) - $%d::text[], (%s)::float8 FROM %s WHERE %s ORDER BY %s LIMIT %d",
		q(vectors.FieldDoc), q(vectors.FieldNo), q(vectors.FieldText), q(vectors.FieldReaders), q(vectors.FieldLimited), len(args)+1,
		order, from, strings.Join(where, " AND "), order, x.Limit)
	args = append(args, []string{vectors.FieldDoc, vectors.FieldNo, vectors.FieldText, vectors.FieldVector, vectors.FieldReaders, vectors.FieldLimited})
	err = pgx.BeginTxFunc(ctx, s.pool, pgx.TxOptions{AccessMode: pgx.ReadOnly}, func(tx pgx.Tx) error {
		if byIndex && s.on != nil && *s.on {
			if _, err := tx.Exec(ctx, "SET LOCAL hnsw.iterative_scan = strict_order"); err != nil {
				return err
			}
		}
		rows, err := tx.Query(ctx, sql, args...)
		if err != nil {
			return err
		}
		out, err = pgx.CollectRows(rows, func(r pgx.CollectableRow) (vectors.Hit, error) {
			var h vectors.Hit
			var raw []byte
			var far float64
			if err := r.Scan(&h.Doc, &h.No, &h.Text, &h.Access.Readers, &h.Access.Limited, &raw, &far); err != nil {
				return h, err
			}
			slices.Sort(h.Access.Readers)
			slices.Sort(h.Access.Limited)
			h.Score = -far
			var all map[string]any
			if err := json.Unmarshal(raw, &all); err != nil {
				return h, err
			}
			h.Columns = map[string]any{}
			for _, c := range p.Columns {
				if v := all[c.Name]; v != nil {
					h.Columns[c.Name] = v
				}
			}
			return h, nil
		})
		return err
	})
	return out, wrap(err)
}

func (s *store) Column(ctx context.Context, p *vectors.Place, c connect.Column, each func(any) error) error {
	rows, err := s.pool.Query(ctx, fmt.Sprintf("SELECT DISTINCT to_jsonb(%s) #>> '{}' FROM %s", q(c.Name), pieces(p)))
	if err != nil {
		return wrap(err)
	}
	defer rows.Close()
	for rows.Next() {
		var v *string
		if err := rows.Scan(&v); err != nil {
			return wrap(err)
		}
		if v != nil {
			if err := each(*v); err != nil {
				return err
			}
		}
	}
	return wrap(rows.Err())
}
