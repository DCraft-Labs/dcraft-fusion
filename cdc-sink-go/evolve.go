package main

import (
	"context"
	"fmt"
	"log"
	"strings"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/iceberg-go"
	"github.com/apache/iceberg-go/table"
)

// icebergFromArrow converts a (transformed) Arrow schema to an Iceberg schema with fresh field ids. The key columns
// become required identifier fields; every other column is optional.
func icebergFromArrow(sc *arrow.Schema, pks []string) (*iceberg.Schema, error) {
	s, err := table.ArrowSchemaToIcebergWithFreshIDs(sc, false)
	if err != nil {
		return nil, fmt.Errorf("transformed schema cannot be stored in Iceberg: %w", err)
	}
	if len(pks) == 0 {
		return s, nil
	}
	fields := append([]iceberg.NestedField(nil), s.Fields()...)
	var ids []int
	for _, pk := range pks {
		at := -1
		for i := range fields {
			if strings.EqualFold(fields[i].Name, pk) {
				at = i
			}
		}
		if at < 0 {
			return nil, fmt.Errorf("primary key column %q is not in the transformed schema (columns: %s)", pk, strings.Join(fieldNames(s), ", "))
		}
		fields[at].Required = true
		ids = append(ids, fields[at].ID)
	}
	return iceberg.NewSchemaWithIdentifiers(0, ids, fields...), nil
}

func fieldNames(s *iceberg.Schema) []string {
	var n []string
	for _, f := range s.Fields() {
		n = append(n, f.Name)
	}
	return n
}

// colChange is one schema change that keeps old rows readable: a new column, or a wider type for an existing one.
type colChange struct {
	Path  []string
	Type  iceberg.Type
	Widen bool
}

// schemaChanges lists what have needs to hold everything want can hold. A type that cannot be widened stays as it
// is; values that do not fit it then go to the misfits column.
func schemaChanges(have, want []iceberg.NestedField, prefix []string) []colChange {
	idx := map[string]iceberg.NestedField{}
	for _, f := range have {
		idx[strings.ToLower(f.Name)] = f
	}
	var out []colChange
	for _, f := range want {
		h, ok := idx[strings.ToLower(f.Name)]
		if !ok {
			out = append(out, colChange{Path: append(append([]string(nil), prefix...), f.Name), Type: f.Type})
			continue
		}
		path := append(append([]string(nil), prefix...), h.Name)
		switch ht := h.Type.(type) {
		case *iceberg.StructType:
			if wt, ok := f.Type.(*iceberg.StructType); ok {
				out = append(out, schemaChanges(ht.FieldList, wt.FieldList, path)...)
			}
		case iceberg.PrimitiveType:
			if wt, ok := f.Type.(iceberg.PrimitiveType); ok && !ht.Equals(wt) && iceberg.IsPromotionAllowed(ht, wt) {
				out = append(out, colChange{Path: path, Type: wt, Widen: true})
			}
		}
	}
	return out
}

// evolve applies schema changes (new columns / nested fields are added as optional; nothing is dropped) and returns
// the new table.
func (w *Writer) evolve(ctx context.Context, ns, name string, t *table.Table, changes []colChange) (*table.Table, error) {
	if len(changes) == 0 {
		return t, nil
	}
	tx := t.NewTransaction()
	us := tx.UpdateSchema(false, false)
	names := make([]string, len(changes))
	for i, ch := range changes {
		names[i] = strings.Join(ch.Path, ".")
		if ch.Widen {
			names[i] += " (wider)"
			us.UpdateColumn(ch.Path, table.ColumnUpdate{FieldType: iceberg.Optional[iceberg.Type]{Valid: true, Val: ch.Type}})
		} else {
			// UpdateSchema assigns field ids itself; ids from our own schemas would collide, so zero them.
			us.AddColumn(ch.Path, withIDs(ch.Type, func() int { return 0 }), "", false, nil)
		}
	}
	if err := us.Commit(); err != nil {
		w.forget(ns, name)
		return nil, fmt.Errorf("change columns %v: %w", names, err)
	}
	nt, err := tx.Commit(ctx)
	if err != nil {
		w.forget(ns, name)
		return nil, fmt.Errorf("commit schema change: %w", err)
	}
	w.mu.Lock()
	w.tables[ns+"."+name] = nt
	w.mu.Unlock()
	log.Printf("schema drift: %s.%s changed %v", ns, name, names)
	return nt, nil
}

// withIDs returns the type with new ids for its nested fields. They are all optional.
func withIDs(t iceberg.Type, next func() int) iceberg.Type {
	switch x := t.(type) {
	case *iceberg.StructType:
		fs := make([]iceberg.NestedField, len(x.FieldList))
		for i, f := range x.FieldList {
			fs[i] = iceberg.NestedField{ID: next(), Name: f.Name}
		}
		for i, f := range x.FieldList {
			fs[i].Type = withIDs(f.Type, next)
		}
		return &iceberg.StructType{FieldList: fs}
	case *iceberg.ListType:
		id := next()
		return &iceberg.ListType{ElementID: id, Element: withIDs(x.Element, next), ElementRequired: false}
	}
	return t
}
