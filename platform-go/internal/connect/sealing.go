package connect

// Stores the columns of a person encrypted with a key of that person (package keys), in every destination of this
// package. A destination sees only text columns and does not have to know. Owned by the privacy module.

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"dcraft/platform/internal/cp"
	"dcraft/platform/internal/keys"
)

func newKeys(c *cp.Client, conn string) *keys.Keys {
	return keys.New(func(ctx context.Context, people []string) (*keys.Answer, error) {
		out := &keys.Answer{}
		_, err := c.Do(ctx, http.MethodPost, "/keys/people", nil, map[string]any{"connection_id": conn, "people": people}, out)
		return out, err
	})
}

func samePlan(a, b *keys.Plan) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.Person == b.Person && slices.Equal(a.Columns, b.Columns) && slices.Equal(a.Hashed, b.Hashed)
}

// plan tells which columns of a table are stored encrypted. It comes with the do-not-load list.
func (p *erasedPeople) plan(ctx context.Context, ref string) (*keys.Plan, error) {
	if err := p.refresh(ctx); err != nil {
		return nil, err
	}
	if err := p.meet(ctx, ref); err != nil {
		return nil, err
	}
	return p.sealed[ref], nil
}

// sealed is how the rows of one table are encrypted.
type sealed struct {
	plan   *keys.Plan
	plain  []Column    // the stored columns before
	person int         // -1: the rows do not have it
	hashed map[int]int // column to hash column
}

// sealShape gives the stored columns when some are encrypted.
func sealShape(plan *keys.Plan, name string, keyColumns []string, plain []Column) (*sealed, []Column, error) {
	find := func(all []Column, name string) int {
		return slices.IndexFunc(all, func(c Column) bool { return strings.EqualFold(c.Name, name) })
	}
	s, out := &sealed{plan: plan, plain: plain, person: find(plain, plan.Person), hashed: map[int]int{}}, slices.Clone(plain)
	for _, c := range plan.Columns {
		if slices.ContainsFunc(keyColumns, func(k string) bool { return strings.EqualFold(k, c) }) {
			return nil, nil, fmt.Errorf("the key column %s of %s cannot be stored encrypted, because its rows could not be found again", c, name)
		}
		if i := find(out, c); i >= 0 {
			out[i] = Column{Name: out[i].Name, Type: String, Nullable: true}
		}
	}
	for _, c := range plan.Hashed {
		i := find(plain, c)
		if i < 0 {
			continue
		}
		hash := keys.HashColumn(plain[i].Name)
		if find(plain, hash) >= 0 {
			return nil, nil, fmt.Errorf("%s has a column %s of its own, so the hash of %s has no place", name, hash, c)
		}
		s.hashed[i], out = len(out), append(out, Column{Name: hash, Type: String, Nullable: true})
	}
	return s, out, nil
}

// seal encrypts the rows of one batch. The values must line up with the stored columns already.
func (s *sealed) seal(ctx context.Context, k *keys.Keys, personKey []byte, rows []Row) error {
	if len(personKey) < 32 {
		return Fatal(errors.New("columns are stored encrypted, but PERSON_HASH_KEY is not set to at least 32 characters"))
	}
	hash := func(r Row, i int) string {
		if texts := PersonTexts(s.plain[i].Type, r.Values[i]); len(texts) > 0 {
			return PersonHash(personKey, texts[0])
		}
		return ""
	}
	people := make([]string, len(rows))
	for i, r := range rows {
		people[i] = keys.Nobody
		if !r.Delete && s.person >= 0 {
			if h := hash(r, s.person); h != "" {
				people[i] = h
			}
		}
	}
	with, err := k.For(ctx, people)
	if err != nil {
		return err
	}
	for n, r := range rows {
		if r.Delete {
			continue
		}
		values := slices.Clone(r.Values)
		for from, to := range s.hashed {
			values[to] = nil
			if h := hash(r, from); h != "" {
				if values[to], err = k.Hash(h); err != nil {
					return err
				}
			}
		}
		for i, c := range s.plain {
			if values[i] != nil && slices.ContainsFunc(s.plan.Columns, func(name string) bool { return strings.EqualFold(name, c.Name) }) {
				values[i] = with[n].Seal(plainText(values[i]))
			}
		}
		rows[n].Values = values
	}
	return nil
}

// plainText writes a value as text, as contract/README.md says.
func plainText(v any) string {
	switch x := v.(type) {
	case string:
		return x
	case []byte:
		return base64.StdEncoding.EncodeToString(x)
	case json.RawMessage:
		return string(x)
	case float64:
		return strconv.FormatFloat(x, 'f', -1, 64)
	case time.Time:
		return x.UTC().Format(time.RFC3339Nano)
	}
	return fmt.Sprint(v)
}
