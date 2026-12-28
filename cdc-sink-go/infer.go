package main

// Schema inference for tables that do not exist yet. Mirrors the python rules (iceberg_writer.py _py_val_to_arrow):
// dict -> struct, homogeneous list -> list<T>, empty/mixed containers and type conflicts -> string.
// Existing tables always use their own schema; this only runs on first creation.

import (
	"slices"
	"time"

	"github.com/apache/iceberg-go"
	"github.com/valyala/fastjson"
)

type kind int

const (
	kUnknown kind = iota
	kString
	kInt
	kFloat
	kBool
	kTimestamp
	kStruct
	kList
)

type node struct {
	k      kind
	names  []string         // struct: field order
	fields map[string]*node // struct children
	elem   *node            // list element
}

func isTimestampText(s string) bool {
	if len(s) < 19 || s[4] != '-' || s[10] != 'T' {
		return false
	}
	_, err := time.Parse(time.RFC3339Nano, s)
	return err == nil
}

func (n *node) observe(v *fastjson.Value) {
	if isNull(v) {
		return
	}
	var nk kind
	switch v.Type() {
	case fastjson.TypeString:
		if isTimestampText(string(v.GetStringBytes())) {
			nk = kTimestamp
		} else {
			nk = kString
		}
	case fastjson.TypeNumber:
		if _, err := v.Int64(); err == nil {
			nk = kInt
		} else {
			nk = kFloat
		}
	case fastjson.TypeTrue, fastjson.TypeFalse:
		nk = kBool
	case fastjson.TypeObject:
		nk = kStruct
	case fastjson.TypeArray:
		nk = kList
	}
	switch {
	case n.k == kUnknown:
		n.k = nk
	case n.k == nk:
	case n.k == kInt && nk == kFloat, n.k == kFloat && nk == kInt:
		n.k = kFloat
	default:
		n.k = kString // conflict
		return
	}
	switch n.k {
	case kStruct:
		if n.fields == nil {
			n.fields = map[string]*node{}
		}
		obj, _ := v.Object()
		obj.Visit(func(key []byte, val *fastjson.Value) {
			c, ok := n.fields[string(key)]
			if !ok {
				c = &node{}
				n.fields[string(key)] = c
				n.names = append(n.names, string(key))
			}
			c.observe(val)
		})
	case kList:
		if n.elem == nil {
			n.elem = &node{}
		}
		for _, x := range v.GetArray() {
			n.elem.observe(x)
		}
	}
}

type idGen struct{ next int }

func (g *idGen) id() int { g.next++; return g.next }

func (n *node) toType(g *idGen) iceberg.Type {
	switch n.k {
	case kInt:
		return iceberg.PrimitiveTypes.Int64
	case kFloat:
		return iceberg.PrimitiveTypes.Float64
	case kBool:
		return iceberg.PrimitiveTypes.Bool
	case kTimestamp:
		return iceberg.PrimitiveTypes.Timestamp
	case kStruct:
		if len(n.names) == 0 {
			return iceberg.PrimitiveTypes.String // empty dict -> string, like python
		}
		fs := make([]iceberg.NestedField, 0, len(n.names))
		ids := make([]int, len(n.names))
		for i := range n.names {
			ids[i] = g.id()
		}
		for i, name := range n.names {
			fs = append(fs, iceberg.NestedField{ID: ids[i], Name: name, Type: n.fields[name].toType(g)})
		}
		return &iceberg.StructType{FieldList: fs}
	case kList:
		if n.elem == nil || n.elem.k == kUnknown {
			return iceberg.PrimitiveTypes.String // empty list -> string
		}
		eid := g.id()
		return &iceberg.ListType{ElementID: eid, Element: n.elem.toType(g), ElementRequired: false}
	default:
		return iceberg.PrimitiveTypes.String
	}
}

// InferSchema builds an Iceberg schema from sample documents. The key columns are required and are the identifier
// fields (used by the equality deletes). Columns that are null in every document become strings when keepEmpty is
// set, and are left out otherwise.
func InferSchema(pks []string, docs []*fastjson.Value, keepEmpty bool) *iceberg.Schema {
	root := &node{k: kStruct, fields: map[string]*node{}}
	for _, d := range docs {
		root.observe(d)
	}
	names := slices.Clone(pks) // stable column order: keys first, then first-seen order
	for _, n := range root.names {
		if !slices.Contains(pks, n) && (keepEmpty || root.fields[n].k != kUnknown) {
			names = append(names, n)
		}
	}
	g := &idGen{}
	ids := make([]int, len(names))
	for i := range names {
		ids[i] = g.id()
	}
	fields := make([]iceberg.NestedField, 0, len(names))
	for i, name := range names {
		n := root.fields[name]
		isKey := i < len(pks)
		if n == nil || isKey && n.k == kFloat { // Iceberg does not allow floating point keys
			n = &node{k: kString}
		}
		fields = append(fields, iceberg.NestedField{ID: ids[i], Name: name, Type: n.toType(g), Required: isKey})
	}
	return iceberg.NewSchemaWithIdentifiers(0, ids[:len(pks)], fields...)
}

func isNull(v *fastjson.Value) bool { return v == nil || v.Type() == fastjson.TypeNull }
