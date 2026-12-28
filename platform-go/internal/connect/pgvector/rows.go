package pgvector

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"

	"dcraft/platform/internal/connect/vectors"
)

const page = 500

func (s *store) scan(ctx context.Context, sql string, args ...any) ([]vectors.Record, error) {
	rows, err := s.pool.Query(ctx, sql, args...)
	if err != nil {
		return nil, explain(err)
	}
	out, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (rec vectors.Record, err error) {
		return rec, r.Scan(&rec.ID, &rec.Find, &rec.Body)
	})
	if err != nil {
		return nil, explain(err)
	}
	return out, nil
}

func pick(p *vectors.Place) string {
	return "SELECT id::text, " + q(vectors.FieldFind) + ", " + q(vectors.FieldBody) + " FROM " + records(p)
}

func (s *store) Records(ctx context.Context, p *vectors.Place, ids []string) ([]vectors.Record, error) {
	return s.scan(ctx, pick(p)+" WHERE id = ANY($1::text[]::uuid[])", ids)
}

func (s *store) Search(ctx context.Context, p *vectors.Place, find []string, from string) ([]vectors.Record, string, error) {
	sql, args := pick(p)+" WHERE true", []any{}
	if find != nil {
		args = append(args, find)
		sql += " AND " + q(vectors.FieldFind) + " && $1::text[]"
	}
	if from != "" {
		args = append(args, from)
		sql += fmt.Sprintf(" AND id > $%d::text::uuid", len(args))
	}
	recs, err := s.scan(ctx, fmt.Sprintf("%s ORDER BY id LIMIT %d", sql, page), args...)
	if err != nil || len(recs) < page {
		return recs, "", err
	}
	return recs, recs[len(recs)-1].ID, nil
}

// all sends the statements as one transaction.
func (s *store) all(ctx context.Context, fill func(*pgx.Batch)) error {
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		b := &pgx.Batch{}
		fill(b)
		return tx.SendBatch(ctx, b).Close()
	})
	if err != nil {
		return explain(err)
	}
	return nil
}

func (s *store) PutRecords(ctx context.Context, p *vectors.Place, recs []vectors.Record) error {
	find, body := q(vectors.FieldFind), q(vectors.FieldBody)
	sql := fmt.Sprintf("INSERT INTO %s (id, %s, %s) VALUES ($1::text::uuid, $2::text[], $3) ON CONFLICT (id) DO UPDATE SET %s = excluded.%s, %s = excluded.%s",
		records(p), find, body, find, find, body, body)
	return s.all(ctx, func(b *pgx.Batch) {
		for _, r := range recs {
			if r.Find == nil {
				r.Find = []string{}
			}
			b.Queue(sql, r.ID, r.Find, r.Body)
		}
	})
}

func (s *store) DropRecords(ctx context.Context, p *vectors.Place, ids []string) error {
	_, err := s.pool.Exec(ctx, "DELETE FROM "+records(p)+" WHERE id = ANY($1::text[]::uuid[])", ids)
	return wrap(err)
}

func wrap(err error) error {
	if err != nil {
		return explain(err)
	}
	return nil
}

func (s *store) Put(ctx context.Context, p *vectors.Place, list []vectors.Piece) error {
	names := []string{q(vectors.FieldDoc), q(vectors.FieldNo), q(vectors.FieldText), q(vectors.FieldVector), q(vectors.FieldReaders), q(vectors.FieldLimited)}
	marks := []string{"$1::text::uuid", "$2", "$3", "$4::text::" + s.vectorType(), "$5::text[]", "$6::text[]"}
	for _, c := range p.Columns {
		names = append(names, q(c.Name))
		marks = append(marks, fmt.Sprintf("$%d", len(marks)+1))
	}
	sets := make([]string, 0, len(names))
	for _, n := range names[2:] {
		sets = append(sets, n+" = excluded."+n)
	}
	sql := fmt.Sprintf("INSERT INTO %s (%s) VALUES (%s) ON CONFLICT (%s, %s) DO UPDATE SET %s", pieces(p),
		strings.Join(names, ", "), strings.Join(marks, ", "), names[0], names[1], strings.Join(sets, ", "))
	return s.all(ctx, func(b *pgx.Batch) {
		for _, x := range list {
			b.Queue(sql, append([]any{x.Doc, x.No, x.Text, literal(x.Vector), x.Access.Readers, x.Access.Limited}, values(x.Meta)...)...)
		}
	})
}

func literal(v []float32) string {
	out := make([]byte, 0, len(v)*12)
	out = append(out, '[')
	for i, x := range v {
		if i > 0 {
			out = append(out, ',')
		}
		out = strconv.AppendFloat(out, float64(x), 'g', -1, 32)
	}
	return string(append(out, ']'))
}

func values(meta []any) []any {
	out := make([]any, len(meta))
	for i, v := range meta {
		if raw, ok := v.(json.RawMessage); ok {
			v = string(raw)
		}
		out[i] = v
	}
	return out
}

func (s *store) Patch(ctx context.Context, p *vectors.Place, patches []vectors.Patch) error {
	start := "UPDATE " + pieces(p) + " SET " + q(vectors.FieldReaders) + " = $2::text[], " + q(vectors.FieldLimited) + " = $3::text[]"
	end := " WHERE " + q(vectors.FieldDoc) + " = $1::text::uuid"
	sets := ""
	for i, c := range p.Columns {
		sets += fmt.Sprintf(", %s = $%d", q(c.Name), i+4)
	}
	return s.all(ctx, func(b *pgx.Batch) {
		for _, x := range patches {
			if x.Meta == nil {
				b.Queue(start+end, x.Doc, x.Access.Readers, x.Access.Limited)
			} else {
				b.Queue(start+sets+end, append([]any{x.Doc, x.Access.Readers, x.Access.Limited}, values(x.Meta)...)...)
			}
		}
	})
}

func (s *store) Drop(ctx context.Context, p *vectors.Place, drops []vectors.Drop) error {
	sql := fmt.Sprintf("DELETE FROM %s WHERE %s = $1::text::uuid AND %s >= $2 AND %s < $3", pieces(p), q(vectors.FieldDoc), q(vectors.FieldNo), q(vectors.FieldNo))
	return s.all(ctx, func(b *pgx.Batch) {
		for _, x := range drops {
			b.Queue(sql, x.Doc, x.From, x.To)
		}
	})
}

func (s *store) Left(ctx context.Context, p *vectors.Place, docs []string) (n int64, err error) {
	err = s.pool.QueryRow(ctx, "SELECT count(*) FROM "+pieces(p)+" WHERE "+q(vectors.FieldDoc)+" = ANY($1::text[]::uuid[])", docs).Scan(&n)
	return n, wrap(err)
}

func (s *store) Empty(ctx context.Context, p *vectors.Place) error {
	names := records(p)
	if !p.RecordsOnly {
		names += ", " + pieces(p)
	}
	_, err := s.pool.Exec(ctx, "TRUNCATE "+names)
	return wrap(err)
}

// Purge removes deleted rows from the files of the tables and from the vector index. Rows that a
// transaction still sees stay until the next vacuum. The write-ahead log and backups keep them too.
func (s *store) Purge(ctx context.Context, p *vectors.Place) error {
	names := []string{records(p)}
	if !p.RecordsOnly {
		names = append(names, pieces(p))
	}
	for _, n := range names {
		if _, err := s.pool.Exec(ctx, "VACUUM (INDEX_CLEANUP ON) "+n); err != nil {
			return explain(err)
		}
	}
	return nil
}
