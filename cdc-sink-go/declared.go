package main

// Declared column types: format 2 messages name a schema_id, and the control plane keeps the column list behind it.
// "struct" and "list" are declared without their insides, which are taken from the documents.

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/apache/iceberg-go"
)

func (c SourceColumn) icebergType() (iceberg.Type, error) {
	p := iceberg.PrimitiveTypes
	switch strings.ToLower(c.Type) {
	case "boolean":
		return p.Bool, nil
	case "int":
		return p.Int32, nil
	case "long":
		return p.Int64, nil
	case "float":
		return p.Float32, nil
	case "double":
		return p.Float64, nil
	case "date":
		return p.Date, nil
	case "time":
		return p.Time, nil
	case "timestamp":
		return p.Timestamp, nil
	case "timestamptz":
		return p.TimestampTz, nil
	case "string":
		return p.String, nil
	case "binary":
		return p.Binary, nil
	case "decimal":
		if c.Precision == nil {
			return p.String, nil // a decimal without limits (PostgreSQL numeric) fits no decimal column
		}
		scale := 0
		if c.Scale != nil {
			scale = *c.Scale
		}
		if *c.Precision < 1 || *c.Precision > 38 || scale < 0 || scale > *c.Precision {
			return p.String, nil
		}
		return iceberg.DecimalTypeOf(*c.Precision, scale)
	}
	return nil, fmt.Errorf("column %q has the unknown type %q", c.Name, c.Type)
}

// sourceSchema returns the columns of the source documents: the declared ones, or a guess from the documents when
// the message names no schema. With all set it looks at every document and also returns columns that are in the
// documents but not in the declaration, so that no value is lost.
func (w *Writer) sourceSchema(ctx context.Context, tb *TableBatch, ups []Event, all bool) (*iceberg.Schema, error) {
	max := 500
	if all {
		max = 0
	}
	if tb.SchemaID == 0 {
		return InferSchema(tb.PrimaryKeys, sampleDocs(tb, ups, max), !all), nil
	}
	cols, err := w.schemas.get(ctx, tb.SchemaID)
	if err != nil {
		return nil, err
	}
	var guessed *iceberg.Schema
	guess := func() *iceberg.Schema {
		if guessed == nil {
			guessed = InferSchema(tb.PrimaryKeys, sampleDocs(tb, ups, max), false)
		}
		return guessed
	}
	g := &idGen{}
	var fields []iceberg.NestedField
	var keyIDs []int
	add := func(name string, t iceberg.Type) {
		f := iceberg.NestedField{ID: g.id(), Name: name, Type: withIDs(t, g.id)}
		if slices.Contains(tb.PrimaryKeys, name) {
			f.Required = true
			keyIDs = append(keyIDs, f.ID)
			if t == iceberg.PrimitiveTypes.Float32 || t == iceberg.PrimitiveTypes.Float64 {
				f.Type = iceberg.PrimitiveTypes.String // Iceberg does not allow floating point keys
			}
		}
		fields = append(fields, f)
	}
	for _, c := range cols {
		if kind := strings.ToLower(c.Type); kind == "struct" || kind == "list" {
			// No document has it yet: it is added when one does.
			if f, ok := guess().FindFieldByName(c.Name); ok {
				add(c.Name, f.Type)
			}
			continue
		}
		t, err := c.icebergType()
		if err != nil {
			return nil, &badMessage{task: anyTask, err: err}
		}
		if t == iceberg.PrimitiveTypes.Time && w.settings.onlyVectors() {
			t = iceberg.PrimitiveTypes.String
		}
		add(c.Name, t)
	}
	if len(keyIDs) != len(tb.PrimaryKeys) {
		return nil, &badMessage{task: anyTask, err: fmt.Errorf("its schema does not list all key columns %q", tb.PrimaryKeys)}
	}
	if all {
		for _, f := range guess().Fields() {
			if !slices.ContainsFunc(fields, func(x iceberg.NestedField) bool { return strings.EqualFold(x.Name, f.Name) }) {
				add(f.Name, f.Type)
			}
		}
	}
	return iceberg.NewSchemaWithIdentifiers(0, keyIDs, fields...), nil
}
