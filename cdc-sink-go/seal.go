package main

// Stores the columns of a person encrypted with a key of that person (package keys). The control plane says which
// columns, together with the do-not-load list, so rows are never written from an older decision. A table without this
// option costs nothing here.

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/arrow-go/v18/arrow/memory"

	"cdcsink/keys"
)

type sealing struct {
	keys      *keys.Keys
	personKey []byte
}

func newSealing(cp *controlPlane, conn string, personKey []byte) *sealing {
	return &sealing{personKey: personKey, keys: keys.New(func(ctx context.Context, people []string) (*keys.Answer, error) {
		out := &keys.Answer{}
		_, err := cp.do(ctx, http.MethodPost, "/keys/people", map[string]any{"connection_id": conn, "people": people}, out)
		return out, err
	})}
}

func samePlan(a, b *keys.Plan) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.Person == b.Person && slices.Equal(a.Columns, b.Columns) && slices.Equal(a.Hashed, b.Hashed)
}

// apply seals the rows of a table after its transform steps. It takes over res.
func (s *sealing) apply(ctx context.Context, tb *TableBatch, res *TransformResult) (*TransformResult, error) {
	if tb.Seal == nil {
		return res, nil
	}
	fail := func(err error) (*TransformResult, error) {
		res.Release()
		return nil, err
	}
	if s == nil || len(s.personKey) < minPersonKeyBytes {
		return fail(fmt.Errorf("columns of %s are stored encrypted, but PERSON_HASH_KEY is not set to at least %d characters", tb.name(), minPersonKeyBytes))
	}
	if len(res.Children) > 0 {
		return fail(fmt.Errorf("columns of %s are stored encrypted, but a step makes a child table from it, which would hold the same values in clear. Remove the step json_flatten_child", tb.name()))
	}
	find := func(name string) int {
		return slices.IndexFunc(res.Schema.Fields(), func(f arrow.Field) bool { return strings.EqualFold(f.Name, name) })
	}
	for _, key := range tb.PrimaryKeys {
		if slices.ContainsFunc(tb.Seal.Columns, func(c string) bool { return strings.EqualFold(c, key) }) {
			return fail(fmt.Errorf("the key column %s of %s cannot be stored encrypted, because its rows could not be found again", key, tb.name()))
		}
	}
	person := find(tb.Seal.Person)
	fields := slices.Clone(res.Schema.Fields())
	var hashed []int
	for _, name := range tb.Seal.Columns {
		if i := find(name); i >= 0 { // a column that these rows do not have has no value to protect
			fields[i].Type, fields[i].Nullable = arrow.BinaryTypes.String, true
		}
	}
	for _, name := range tb.Seal.Hashed {
		if i := find(name); i >= 0 {
			if find(keys.HashColumn(fields[i].Name)) >= 0 {
				return fail(fmt.Errorf("%s has a column %s of its own, so the hash of %s has no place", tb.name(), keys.HashColumn(fields[i].Name), name))
			}
			hashed = append(hashed, i)
			fields = append(fields, arrow.Field{Name: keys.HashColumn(fields[i].Name), Type: arrow.BinaryTypes.String, Nullable: true})
		}
	}
	out := &TransformResult{Schema: arrow.NewSchema(fields, nil)}
	for _, rec := range res.Recs {
		one, err := s.record(ctx, tb.Seal, rec, out.Schema, person, hashed)
		if err != nil {
			releaseAll(out.Recs)
			return fail(err)
		}
		out.Recs = append(out.Recs, one)
	}
	releaseAll(res.Recs)
	return out, nil
}

func (s *sealing) record(ctx context.Context, plan *keys.Plan, rec arrow.RecordBatch, sc *arrow.Schema, person int, hashed []int) (arrow.RecordBatch, error) {
	rows := int(rec.NumRows())
	people := make([]string, rows)
	for i := range people {
		people[i] = keys.Nobody
	}
	if person >= 0 {
		s.hashes(rec.Column(person), people)
	}
	with, err := s.keys.For(ctx, people)
	if err != nil {
		return nil, err
	}
	cols := make([]arrow.Array, sc.NumFields())
	defer func() {
		for _, c := range cols {
			if c != nil {
				c.Release()
			}
		}
	}()
	build := func(at int, each func(i int) (string, error)) error {
		b := array.NewStringBuilder(memory.DefaultAllocator)
		defer b.Release()
		b.Reserve(rows)
		for i := range rows {
			if text, err := each(i); errors.Is(err, errNull) {
				b.AppendNull()
			} else if err != nil {
				return err
			} else {
				b.Append(text)
			}
		}
		cols[at] = b.NewArray()
		return nil
	}
	for i := range int(rec.NumCols()) {
		col := rec.Column(i)
		if !slices.ContainsFunc(plan.Columns, func(c string) bool { return strings.EqualFold(c, rec.ColumnName(i)) }) {
			col.Retain()
			cols[i] = col
			continue
		}
		text := textOf(col)
		if err := build(i, func(row int) (string, error) {
			if col.IsNull(row) {
				return "", errNull
			}
			return with[row].Seal(text(row)), nil
		}); err != nil {
			return nil, err
		}
	}
	values := make([]string, rows)
	for n, i := range hashed {
		clear(values)
		s.hashes(rec.Column(i), values)
		if err := build(int(rec.NumCols())+n, func(row int) (string, error) {
			if values[row] == "" {
				return "", errNull
			}
			return s.keys.Hash(values[row])
		}); err != nil {
			return nil, err
		}
	}
	return array.NewRecordBatch(sc, cols, int64(rows)), nil
}

var errNull = errors.New("no value")

// textOf gives the stored values as text. Texts stay as they are.
func textOf(col arrow.Array) func(int) string {
	if s, ok := col.(array.StringLike); ok {
		return s.Value
	}
	return col.ValueStr
}

// hashes puts the keyed hash of each value, as the control plane makes it for a person, into out. NULLs are left out.
func (s *sealing) hashes(col arrow.Array, out []string) {
	mac := hmac.New(sha256.New, s.personKey)
	text := textOf(col)
	spell := textSpellings
	switch c := col.(type) {
	case *array.Binary, *array.LargeBinary, *array.FixedSizeBinary:
		raw := c.(interface{ Value(int) []byte })
		text = func(i int) string { return string(raw.Value(i)) }
		spell = func(v string) []string { return byteSpellings([]byte(v)) }
	default:
		if id := col.DataType().ID(); arrow.IsInteger(id) || arrow.IsFloating(id) || arrow.IsDecimal(id) {
			spell = numberSpellings
		}
	}
	hash := func(v string) string {
		mac.Reset()
		mac.Write([]byte(v))
		return hex.EncodeToString(mac.Sum(nil))
	}
	var last, lastHash string
	for i := range out {
		if col.IsNull(i) {
			continue
		}
		v := text(i)
		if v != last || lastHash == "" {
			names := spell(v)
			if len(names) == 0 {
				continue
			}
			last, lastHash = v, hash(names[0])
		}
		out[i] = lastHash
	}
}
