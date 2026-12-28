package toolguard

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"

	"dcraft/platform/internal/access"
	"dcraft/platform/internal/access/personal"
	"dcraft/platform/internal/contract"
	"dcraft/platform/internal/policy"
)

const removed = personal.Removed

// cleaner removes from one result what the caller may not see.
type cleaner struct {
	guard   *Guard
	state   *policy.State
	callers []access.Caller
	server  string
	engine  string   // as the rules name the place that gets the data
	modules []string // nil = all
	strict  bool     // a rule that refuses stops everything, instead of only hiding the value
	denied  string   // why, when strict
	to      Granted
	known   map[string]bool   // columns of the tables the call named
	columns map[string]string // column name -> mask, for the tables the call named
	kinds   map[string]string // kind of personal value -> mask; "" means it may be seen
	changed bool
	hidden  int // values
}

func (c *cleaner) clean(result []byte) ([]byte, *Refusal) {
	var body any
	if decode(result, &body) != nil {
		return nil, refuse("the result could not be read")
	}
	c.columns = c.hiddenColumns()
	body = c.walk(body)
	if !c.changed {
		return nil, nil
	}
	return encode(body)
}

// hiddenColumns asks, column by column, which columns of the named tables must not be shown.
// The lake servers' columns were already decided by the SQL gateway.
func (c *cleaner) hiddenColumns() map[string]string {
	out := map[string]string{}
	c.known = map[string]bool{}
	for _, ref := range c.to.Tables {
		known, _ := access.KnownColumns(c.state, ref)
		var hidden []string
		for _, col := range known {
			c.known[col] = true
			mask := c.maskFor(c.guard.Engine.Check, contract.Table{Ref: ref, Columns: []string{col}})
			if mask == "" {
				continue
			}
			if have, ok := out[col]; ok && have != mask {
				mask = "REDACT"
			}
			out[col] = mask
			hidden = append(hidden, col)
		}
		if len(hidden) > 0 { // recorded once per table, not once per column
			c.maskFor(c.guard.Engine.Decide, contract.Table{Ref: ref, Columns: hidden})
		}
	}
	return out
}

// maskFor returns how to hide the first column of t, or "" when it may be seen.
func (c *cleaner) maskFor(decide access.Decide, t contract.Table) string {
	ask := c.modules
	if ask == nil {
		ask = modules
	}
	a := access.DecideAll(decide, contract.Question{Action: "tool", Engine: c.engine, Tool: c.to.Tool,
		Tables: []contract.Table{t}}, c.callers, ask...)
	if c.strict && c.denied == "" && a.Decision == contract.Deny.String() {
		c.denied = a.Reason
	}
	return access.MaskFor(a)
}

func (c *cleaner) kindMask(kind string) string {
	mask, asked := c.kinds[kind]
	if !asked {
		mask = c.maskFor(c.guard.Engine.Decide, access.ToolResult(c.to.Tool, []string{kind}))
		c.kinds[kind] = mask
	}
	return mask
}

func (c *cleaner) walk(v any) any {
	switch x := v.(type) {
	case map[string]any:
		if isBinary(x) {
			return c.binary(x)
		}
		c.grid(x)
		out := make(map[string]any, len(x))
		for k, inner := range x {
			if mask := c.columns[strings.ToLower(k)]; mask != "" {
				out[k] = c.hide(mask, inner)
				continue
			}
			if mask := c.byName(k, inner); mask != "" {
				out[k] = c.hide(mask, inner)
				continue
			}
			name := c.values(k) // a key can be an e-mail address too
			for n := 2; ; n++ {
				if _, taken := out[name]; !taken {
					break
				}
				name = fmt.Sprintf("%s %d", removed, n)
			}
			out[name] = c.walk(inner)
		}
		return out
	case []any:
		for i := range x {
			x[i] = c.walk(x[i])
		}
		return x
	case json.Number:
		if spans := personal.Find(x.String()); len(spans) > 0 && c.kindMask(spans[0].Kind) != "" {
			c.changed = true
			c.hidden++
			return nil
		}
		return x
	case string:
		return c.text(x)
	}
	return v
}

// byName says how to hide a value whose key says what it is, such as "date_of_birth": names and
// dates cannot be recognised by their form. Columns of tables we know were decided by their tags,
// and so was everything from a lake server.
func (c *cleaner) byName(key string, v any) string {
	switch v.(type) {
	case string, json.Number:
	default:
		return ""
	}
	kind, confidence := personal.ByName(key)
	if confidence < 0.9 || c.guard.isLake(c.server) || c.known[strings.ToLower(key)] {
		return ""
	}
	return c.kindMask(kind)
}

// text cleans JSON inside a text by its structure, and any other text by its values.
func (c *cleaner) text(s string) string {
	if t := strings.TrimSpace(s); len(t) > 1 && (t[0] == '{' || t[0] == '[') {
		var inner any
		if json.Valid([]byte(t)) && decode([]byte(t), &inner) == nil {
			before := c.changed
			c.changed = false
			inner = c.walk(inner)
			dirty := c.changed
			c.changed = before || dirty
			if !dirty {
				return s
			}
			if raw, no := encode(inner); no == nil {
				return string(raw)
			}
			return removed
		}
	}
	return c.values(s)
}

// values masks the personal values inside one text.
func (c *cleaner) values(s string) string {
	out, hidden := personal.Clean(s, c.kindMask)
	c.changed = c.changed || len(hidden) > 0
	for _, n := range hidden {
		c.hidden += n
	}
	return out
}

// isBinary recognises pictures, sound and files, which cannot be searched.
func isBinary(m map[string]any) bool {
	if _, blob := m["blob"].(string); blob {
		return true
	}
	_, data := m["data"].(string)
	return data && (m["type"] == "image" || m["type"] == "audio")
}

// binary replaces such content when the caller's access to personal data is limited.
func (c *cleaner) binary(m map[string]any) any {
	if c.kindMask("file") == "" {
		return m
	}
	c.changed = true
	c.hidden++
	const note = "[removed: this kind of content cannot be checked for personal data]"
	if _, blob := m["blob"]; blob { // the contents of a resource keep their address
		return map[string]any{"uri": m["uri"], "mimeType": "text/plain", "text": note}
	}
	return map[string]any{"type": "text", "text": note}
}

// grid hides columns of results written as {"columns": [...], "rows": [[...]]}.
func (c *cleaner) grid(m map[string]any) {
	columns, ok := m["columns"].([]any)
	if !ok || len(c.columns) == 0 {
		return
	}
	for i, col := range columns {
		name, _ := col.(string)
		if o, isObject := col.(map[string]any); isObject {
			name, _ = o["name"].(string)
		}
		mask := c.columns[strings.ToLower(name)]
		if mask == "" {
			continue
		}
		for _, key := range []string{"rows", "data"} {
			rows, _ := m[key].([]any)
			for _, r := range rows {
				if cells, ok := r.([]any); ok && i < len(cells) {
					cells[i] = c.hide(mask, cells[i])
				}
			}
		}
	}
}

func (c *cleaner) hide(mask string, v any) any {
	if v == nil {
		return nil
	}
	c.changed = true
	c.hidden++
	if s, ok := v.(string); ok && mask != "NULL" {
		return personal.Hide(mask, s)
	}
	return nil
}

func encode(v any) ([]byte, *Refusal) {
	var b bytes.Buffer
	e := json.NewEncoder(&b)
	e.SetEscapeHTML(false)
	if e.Encode(v) != nil {
		return nil, refuse("the result could not be written")
	}
	return bytes.TrimSpace(b.Bytes()), nil
}
