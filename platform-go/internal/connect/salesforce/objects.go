package salesforce

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"math"
	"math/big"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"dcraft/platform/internal/connect"
)

// object is a kind of record with the fields that can be read.
type object struct {
	name   string
	fields []field
	types  map[string]field
	master string // the field that leads to the record that controls this one
	above  string // the object of that record
	shares bool   // it has a table of shares
}

type field struct {
	Name, Type        string
	Precision, Scale  int
	ReferenceTo       []string
	RelationshipOrder *int
	CascadeDelete     bool
}

// record holds the values of a row as text. "" is no value: Salesforce stores no empty text.
type record map[string]string

func isID(s string) bool {
	if len(s) != 15 && len(s) != 18 {
		return false
	}
	for _, r := range s {
		if (r < '0' || r > '9') && (r < 'a' || r > 'z') && (r < 'A' || r > 'Z') {
			return false
		}
	}
	return true
}

func (g *source) describe(ctx context.Context, name string) (*object, error) {
	var out struct{ Fields []field }
	if err := g.get(ctx, "/sobjects/"+url.PathEscape(name)+"/describe", &out); err != nil {
		return nil, fmt.Errorf("the fields of %s: %w", name, err)
	}
	return layout(name, out.Fields)
}

func layout(name string, fields []field) (*object, error) {
	o := &object{name: name, types: map[string]field{}}
	for _, f := range fields {
		switch f.Type {
		case "address", "location", "base64", "complexvalue": // the parts of addresses are fields of their own
			continue
		}
		o.fields = append(o.fields, f)
		o.types[f.Name] = f
		if f.CascadeDelete && f.RelationshipOrder != nil && *f.RelationshipOrder == 0 && len(f.ReferenceTo) == 1 && strings.HasSuffix(name, "__c") {
			o.master, o.above = f.Name, f.ReferenceTo[0]
		}
	}
	switch name {
	case "Contact":
		o.master, o.above = "AccountId", "Account"
	case "OpportunityLineItem":
		o.master, o.above = "OpportunityId", "Opportunity"
	case "CaseComment":
		o.master, o.above = "ParentId", "Case"
	}
	for _, need := range []string{"Id", "SystemModstamp"} {
		if o.types[need].Name == "" {
			return nil, connect.Fatal(fmt.Errorf("%s has no field %s, so its changes cannot be followed", name, need))
		}
	}
	return o, nil
}

func (o *object) names() []string {
	out := make([]string, len(o.fields))
	for i, f := range o.fields {
		out[i] = f.Name
	}
	return out
}

// mark changes when fields are added, removed or get another type.
func (o *object) mark() string {
	h := fnv.New64a()
	for _, f := range o.fields {
		fmt.Fprintln(h, f.Name, f.Type, f.Precision, f.Scale)
	}
	return fmt.Sprintf("%x", h.Sum64())
}

func (o *object) table() connect.Table {
	t := connect.Table{Schema: schema, Name: o.name, Keys: []string{"Id"}}
	for _, f := range o.fields {
		c := connect.Column{Name: f.Name, Nullable: f.Name != "Id", Type: connect.String}
		switch f.Type {
		case "boolean":
			c.Type = connect.Boolean
		case "int", "long":
			c.Type = connect.Long
		case "double":
			c.Type = connect.Double
		case "currency", "percent":
			if f.Precision > 0 && f.Precision <= 38 {
				c.Type, c.Precision, c.Scale = connect.Decimal, &f.Precision, &f.Scale
			} else {
				c.Type = connect.Double
			}
		case "date":
			c.Type = connect.Date
		case "datetime":
			c.Type = connect.Timestamptz
		}
		t.Columns = append(t.Columns, c)
	}
	return t
}

func (o *object) row(r record) map[string]any {
	out := make(map[string]any, len(o.fields))
	for _, f := range o.fields {
		out[f.Name] = value(f, r[f.Name])
	}
	return out
}

// value writes a value as the contract wants it. What does not fit stays as it came, and the
// base keeps it aside.
func value(f field, text string) any {
	if text == "" {
		return nil
	}
	switch f.Type {
	case "boolean":
		if text == "true" || text == "false" {
			return text == "true"
		}
	case "int", "long":
		if n, err := strconv.ParseInt(strings.TrimSuffix(text, ".0"), 10, 64); err == nil {
			return n
		}
	case "double":
		if n, err := strconv.ParseFloat(text, 64); err == nil && !math.IsInf(n, 0) && !math.IsNaN(n) {
			return n
		}
	case "currency", "percent":
		if n, ok := new(big.Rat).SetString(text); ok && len(text) < 64 { // it may come as 1.0E7
			return n.FloatString(f.Scale)
		}
	case "datetime":
		if t, ok := stamp(text); ok {
			return t.UTC().Format("2006-01-02T15:04:05.000Z")
		}
	}
	return text
}

func stamp(text string) (time.Time, bool) {
	for _, form := range []string{time.RFC3339Nano, "2006-01-02T15:04:05.999-0700"} {
		if t, err := time.Parse(form, text); err == nil {
			return t, true
		}
	}
	return time.Time{}, false
}

// textOf flattens a JSON record. Records of related objects are left out.
func textOf(m map[string]any) record {
	out := make(record, len(m))
	for k, v := range m {
		switch v := v.(type) {
		case string:
			out[k] = v
		case json.Number:
			out[k] = v.String()
		case bool:
			out[k] = fmt.Sprint(v)
		}
	}
	return out
}

// fetch reads whole records. Those that no longer exist are missing in the answer.
func (g *source) fetch(ctx context.Context, object string, ids, fields []string) ([]record, error) {
	var out []record
	for part := range slices.Chunk(ids, 500) {
		var got []map[string]any
		res, err := g.c.JSON(ctx, http.MethodPost, g.base+version+"/composite/sobjects/"+url.PathEscape(object),
			map[string]any{"ids": part, "fields": fields}, &got)
		if res != nil {
			g.budget.heard(res.Header)
		}
		if err != nil {
			return nil, err
		}
		if len(got) != len(part) {
			return nil, errors.New("Salesforce answered with another number of records than asked for")
		}
		for _, r := range got {
			if r != nil {
				out = append(out, textOf(r))
			}
		}
	}
	return out, nil
}

// in writes a list of IDs for SOQL. Anything that is not an ID is left out, so nothing can be
// smuggled into the query.
func in(ids []string) string {
	var good []string
	for _, id := range ids {
		if isID(id) {
			good = append(good, "'"+id+"'")
		}
	}
	return " IN (" + strings.Join(good, ",") + ")"
}
