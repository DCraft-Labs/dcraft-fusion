package main

// Transform step -> DuckDB SQL. A faithful port of transform-worker/engine.py (same step types, same defaults,
// same SQL), so pipelines configured for the Python data plane behave identically here. Differences, all
// deliberate hardening: identifiers are double-quoted (no injection, odd column names work) and string literals
// are escaped.

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
)

type Step struct {
	Type string
	M    map[string]json.RawMessage
}

// ParseSteps decodes the task's transform_steps array. Empty/null/missing -> no steps.
func ParseSteps(raw string) ([]Step, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" || raw == "null" || raw == "[]" {
		return nil, nil
	}
	var arr []map[string]json.RawMessage
	if err := json.Unmarshal([]byte(raw), &arr); err != nil {
		return nil, fmt.Errorf("transform_steps: %w", err)
	}
	out := make([]Step, 0, len(arr))
	for _, m := range arr {
		s := Step{M: m}
		s.Type = s.str("type", "")
		out = append(out, s)
	}
	return out, nil
}

// str returns a step field as text (strings as-is; numbers/bools as their JSON text); def when missing or null.
func (s Step) str(key, def string) string {
	raw, ok := s.M[key]
	if !ok || string(raw) == "null" {
		return def
	}
	var v string
	if json.Unmarshal(raw, &v) == nil {
		return v
	}
	return strings.TrimSpace(string(raw))
}

func (s Step) first(def string, keys ...string) string {
	for _, k := range keys {
		if v := s.str(k, ""); v != "" {
			return v
		}
	}
	return def
}

func (s Step) object(keys ...string) map[string]any {
	for _, k := range keys {
		if raw, ok := s.M[k]; ok {
			var m map[string]any
			if json.Unmarshal(raw, &m) == nil && len(m) > 0 {
				return m
			}
		}
	}
	return map[string]any{}
}

// orderedKeys returns the keys of a JSON object field in document order (Python dicts keep insertion order).
func (s Step) orderedKeys(key string) ([]string, map[string]string) {
	raw, ok := s.M[key]
	if !ok {
		return nil, nil
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	if t, err := dec.Token(); err != nil || t != json.Delim('{') {
		return nil, nil
	}
	var keys []string
	vals := map[string]string{}
	for dec.More() {
		kt, err := dec.Token()
		if err != nil {
			break
		}
		k := kt.(string)
		var v json.RawMessage
		if err := dec.Decode(&v); err != nil {
			break
		}
		var sv string
		if json.Unmarshal(v, &sv) != nil {
			sv = string(v)
		}
		keys = append(keys, k)
		vals[k] = sv
	}
	return keys, vals
}

func intParam(m map[string]any, key string, def int) int {
	switch v := m[key].(type) {
	case float64:
		return int(v)
	case string:
		if n, err := strconv.Atoi(v); err == nil {
			return n
		}
	}
	return def
}

func strParam(m map[string]any, key, def string) string {
	if v, ok := m[key]; ok && v != nil {
		if s, ok := v.(string); ok {
			return s
		}
		return fmt.Sprint(v)
	}
	return def
}

var duckTypes = map[string]string{
	"string": "VARCHAR", "str": "VARCHAR", "text": "VARCHAR", "varchar": "VARCHAR",
	"int": "INTEGER", "integer": "INTEGER", "long": "BIGINT", "bigint": "BIGINT",
	"double": "DOUBLE", "float": "FLOAT", "boolean": "BOOLEAN", "bool": "BOOLEAN",
	"timestamp": "TIMESTAMP", "date": "DATE", "decimal": "DECIMAL(38,18)",
}

func duckType(name string) string {
	if t, ok := duckTypes[strings.ToLower(name)]; ok {
		return t
	}
	return "VARCHAR" // same fallback as the python engine
}

func qi(name string) string { return `"` + strings.ReplaceAll(name, `"`, `""`) + `"` }
func ql(s string) string    { return "'" + strings.ReplaceAll(s, "'", "''") + "'" }

// castTo: a text with an offset, like 10:15:30+02:00, becomes a time in UTC. Since DuckDB 1.1 a plain cast drops the offset.
// The engine runs in UTC, so a text without an offset stays as it is. The python engine does the same.
func castTo(expr, typ string) string {
	if typ == "TIMESTAMP" {
		expr = "CAST(" + expr + " AS TIMESTAMPTZ)"
	}
	return "CAST(" + expr + " AS " + typ + ")"
}

// Op is one column assignment of a step, applied as a lazy projection layer (no UPDATE/ALTER: nothing is rewritten).
//
//	Col      target column (added when missing, replaced when present)
//	Expr     SQL expression (written by a customer for expression/math_op: see checkSteps)
//	NewType  type given to a NEW column; an existing column keeps its type unless Force
//	Force    the python "ALTER COLUMN TYPE" case (cast in place): the column takes NewType
//	InPlace  the python "UPDATE staging SET col = ..." case: the column must already exist
type Op struct {
	Col, Expr, NewType string
	Force, InPlace     bool
}

// ChildSpec describes a json_flatten_child step: the child rows come from a query over the step's input layer.
type ChildSpec struct {
	Table string
	PKCol string
	SQL   string // contains {{cur}} where the parent layer goes
}

// StepOps returns the column assignments of a step (applied in order), or a child-table query.
func StepOps(s Step) (ops []Op, child *ChildSpec, err error) {
	assign := func(col, out, expr, typ string) Op {
		return Op{Col: out, Expr: expr, NewType: typ, InPlace: out == col}
	}
	switch s.Type {
	case "cast":
		col := s.str("column", "")
		to := duckType(s.str("to_type", "string"))
		out := s.str("output_column", col)
		o := assign(col, out, castTo(qi(col), to), to)
		o.Force = out == col
		return []Op{o}, nil, nil

	case "string_op":
		col := s.str("column", "")
		op := s.first("trim", "op", "operation")
		out := s.str("output_column", col)
		extra := s.object("params", "extra")
		c := qi(col)
		var expr string
		switch op {
		case "upper":
			expr = "upper(" + c + ")"
		case "lower":
			expr = "lower(" + c + ")"
		case "trim":
			expr = "trim(" + c + ")"
		case "ltrim":
			expr = "ltrim(" + c + ")"
		case "rtrim":
			expr = "rtrim(" + c + ")"
		case "substring":
			expr = fmt.Sprintf("substring(%s, %d, %d)", c, max(intParam(extra, "start", 1), 0), max(intParam(extra, "length", 255), 0))
		case "replace":
			expr = fmt.Sprintf("replace(%s, %s, %s)", c, ql(strParam(extra, "from", "")), ql(strParam(extra, "to", "")))
		case "reverse":
			expr = "reverse(" + c + ")"
		case "concat":
			expr = fmt.Sprintf("concat(%s, %s)", c, ql(strParam(extra, "suffix", "")))
		case "lpad":
			expr = fmt.Sprintf("lpad(%s, %d, %s)", c, max(intParam(extra, "length", 10), 0), ql(strParam(extra, "pad", " ")))
		case "rpad":
			expr = fmt.Sprintf("rpad(%s, %d, %s)", c, max(intParam(extra, "length", 10), 0), ql(strParam(extra, "pad", " ")))
		default:
			expr = "trim(" + c + ")"
		}
		return []Op{assign(col, out, expr, "VARCHAR")}, nil, nil

	case "math_op", "math":
		col := s.str("column", "")
		expression := s.str("expression", qi(col))
		out := s.str("output_column", col)
		return []Op{assign(col, out, bracketed(expression), duckType(s.str("output_type", "double")))}, nil, nil

	case "date_op":
		col := s.str("column", "")
		op := s.str("operation", "year")
		out := s.str("output_column", col+"_"+op)
		extra := s.object("extra")
		ts := castTo(qi(col), "TIMESTAMP")
		var expr string
		switch op {
		case "year":
			expr = "year(" + ts + ")"
		case "month":
			expr = "month(" + ts + ")"
		case "day":
			expr = "dayofmonth(" + ts + ")"
		case "hour":
			expr = "hour(" + ts + ")"
		case "minute":
			expr = "minute(" + ts + ")"
		case "epoch":
			expr = "epoch(" + ts + ")"
		case "date_format":
			expr = fmt.Sprintf("strftime(%s, %s)", ql(strParam(extra, "format", "%Y-%m-%d")), ts)
		case "date_add":
			unit := strings.ToUpper(strParam(extra, "unit", "DAY"))
			if !isIdent(unit) {
				return nil, nil, fmt.Errorf("date_add: invalid unit %q", unit)
			}
			expr = fmt.Sprintf("%s + INTERVAL %s %s", ts, ql(strParam(extra, "value", "1")), unit)
		case "date_diff":
			expr = fmt.Sprintf("datediff(%s, %s, %s)", ql(strParam(extra, "unit", "day")), castTo(qi(strParam(extra, "other", col)), "TIMESTAMP"), ts)
		default:
			expr = "year(" + ts + ")"
		}
		return []Op{{Col: out, Expr: "CAST(" + expr + " AS VARCHAR)", NewType: "VARCHAR"}}, nil, nil

	case "json_extract":
		col := s.str("column", "")
		path := s.first("$.value", "json_path", "path")
		out := s.str("output_column", col+"_extracted")
		dt := duckType(s.str("output_type", "string"))
		expr := fmt.Sprintf("json_extract_string(%s, %s)", qi(col), ql(path))
		if dt != "VARCHAR" {
			expr = castTo(fmt.Sprintf("json_extract(%s, %s)", qi(col), ql(path)), dt)
		}
		return []Op{{Col: out, Expr: expr, NewType: dt}}, nil, nil

	case "json_flatten_inline", "flatten_inline":
		col := s.str("column", "")
		keys, types := s.orderedKeys("json_schema")
		_, renames := s.orderedKeys("output_columns")
		for _, f := range keys {
			out := col + "_" + f
			if r, ok := renames[f]; ok {
				out = r
			}
			dt := duckType(types[f])
			expr := fmt.Sprintf("json_extract_string(%s, %s)", qi(col), ql("$."+f))
			if dt != "VARCHAR" {
				expr = castTo(fmt.Sprintf("json_extract(%s, %s)", qi(col), ql("$."+f)), dt)
			}
			ops = append(ops, Op{Col: out, Expr: expr, NewType: dt})
		}
		return ops, nil, nil

	case "json_flatten_child", "flatten_child_table":
		col := s.str("column", "")
		cn := s.str("child_table", col+"_items")
		pk := s.str("parent_pk", "id")
		unnest := fmt.Sprintf("unnest(CAST(json_extract(parent.%s, '$') AS JSON[]))", qi(col))
		q := fmt.Sprintf(`SELECT parent.%s AS %s, CASE WHEN json_type(%s) = 'VARCHAR' THEN json_extract_string(%s, '$') ELSE CAST(%s AS VARCHAR) END AS item
FROM {{cur}} AS parent WHERE parent.%s IS NOT NULL AND parent.%s != 'null'`,
			qi(pk), qi("parent_"+pk), unnest, unnest, unnest, qi(col), qi(col))
		return nil, &ChildSpec{Table: cn, PKCol: "parent_" + pk, SQL: q}, nil

	case "mask":
		col := s.str("column", "")
		strategy := s.str("strategy", "last4")
		out := s.str("output_column", col)
		c := qi(col)
		var expr string
		switch strategy {
		case "last4":
			expr = fmt.Sprintf("CASE WHEN length(%s) > 4 THEN repeat('*', length(%s) - 4) || right(%s, 4) ELSE %s END", c, c, c, c)
		case "hash":
			expr = fmt.Sprintf("sha256(%s::VARCHAR)::VARCHAR", c)
		case "keyed_hash":
			if maskKey() == nil {
				return nil, nil, errNoMaskKey
			}
			expr = fmt.Sprintf("%s(%s::VARCHAR)", keyedHashName, c)
		case "token":
			expr = fmt.Sprintf("%s(%s::VARCHAR)", tokenName, c) // see tokens.go
		case "null":
			expr = "NULL"
		case "first4":
			expr = fmt.Sprintf("CASE WHEN length(%s) > 4 THEN left(%s, 4) || repeat('*', length(%s) - 4) ELSE %s END", c, c, c, c)
		case "email":
			expr = fmt.Sprintf("CASE WHEN %s LIKE '%%@%%' THEN substring(%s, 1, 1) || '***' || substring(%s, strpos(%s, '@')) ELSE repeat('*', length(%s)) END", c, c, c, c, c)
		default:
			expr = "NULL"
		}
		return []Op{assign(col, out, expr, "VARCHAR")}, nil, nil

	case "expression":
		expr := s.str("expression", "")
		if expr == "" {
			return nil, nil, fmt.Errorf("expression step without expression")
		}
		out := s.str("output_column", "expr_result")
		newType := ""
		if rawType := s.str("output_type", ""); rawType != "" {
			newType = duckType(rawType)
		}
		return []Op{{Col: out, Expr: bracketed(expr), NewType: newType}}, nil, nil

	case "udf":
		return nil, nil, fmt.Errorf("udf transform step %q is not supported by cdc-sink-go yet", s.str("function", ""))
	}
	return nil, nil, fmt.Errorf("unknown transform step type %q", s.Type)
}

func isIdent(s string) bool {
	if s == "" {
		return false
	}
	for i, r := range s {
		if !(r == '_' || (r >= 'A' && r <= 'Z') || (r >= 'a' && r <= 'z') || (i > 0 && r >= '0' && r <= '9')) {
			return false
		}
	}
	return true
}
