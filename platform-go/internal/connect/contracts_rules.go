package connect

// The rules of a data contract on one row. The same file is in cdc-sink-go and platform-go/internal/connect (they
// are two Go modules), and transform-worker/postgres_contracts.py does the same. All three run the cases in
// transform-worker/tests/contract_cases.json.

import (
	"encoding/json"
	"strconv"
	"strings"
)

// ruleSpec is a rule as the control plane sends it (services/platform/contracts_body.py).
type ruleSpec struct {
	ID     string   `json:"id"`
	Column string   `json:"column"`
	Check  string   `json:"check"`  // required | allowed | forbidden
	Action string   `json:"action"` // warn | aside | hold
	Values []string `json:"values"`
	Number bool     `json:"number"`
}

type columnRules struct {
	required, allowed, forbidden int32 // index of the rule, or -1
	values, banned               map[string]struct{}
	number                       bool
}

// rowRules is what one table has to follow. It is not changed after it was made.
type rowRules struct {
	specs   []ruleSpec
	columns []columnRules
	byName  map[string]int32
}

func newRowRules(specs []ruleSpec) *rowRules {
	r := &rowRules{specs: specs, byName: map[string]int32{}}
	for i, s := range specs {
		at, ok := r.byName[s.Column]
		if !ok {
			at = int32(len(r.columns))
			r.byName[s.Column], r.columns = at, append(r.columns, columnRules{required: -1, allowed: -1, forbidden: -1})
		}
		c := &r.columns[at]
		switch s.Check {
		case "required":
			c.required = int32(i)
		case "allowed":
			c.allowed, c.number, c.values = int32(i), s.Number, set(s.Values)
		case "forbidden":
			c.forbidden, c.number, c.banned = int32(i), s.Number, set(s.Values)
		}
	}
	return r
}

func set(values []string) map[string]struct{} {
	out := make(map[string]struct{}, len(values))
	for _, v := range values {
		out[v] = struct{}{}
	}
	return out
}

// rowChecker looks at rows one after the other. It remembers the order of the columns, which is nearly always the
// same, so most names are compared once and not looked up. Every goroutine needs its own.
type rowChecker struct {
	*rowRules
	names []string
	at    []int32 // for names: the column's rules, or -1
	seen  []uint32
	row   uint32
	out   []int32
}

func (r *rowRules) checker() *rowChecker {
	return &rowChecker{rowRules: r, seen: make([]uint32, len(r.columns))}
}

// broken returns the rules that the JSON object breaks. The slice is used again by the next call.
func (c *rowChecker) broken(doc string) []int32 {
	c.row, c.out = c.row+1, c.out[:0]
	left, i := len(c.columns), blank(doc, 0)
	if i < len(doc) && doc[i] == '{' {
		i++
	}
	for n := 0; left > 0; n++ {
		i = blank(doc, i)
		if i < len(doc) && doc[i] == ',' {
			i = blank(doc, i+1)
		}
		if i >= len(doc) || doc[i] != '"' {
			break
		}
		end := afterValue(doc, i)
		column := c.find(n, doc[i+1:max(i+1, end-1)])
		i = blank(doc, end)
		i = blank(doc, min(i+1, len(doc))) // the colon
		end = afterValue(doc, i)
		if column >= 0 && c.seen[column] != c.row {
			c.seen[column] = c.row
			left--
			c.value(&c.columns[column], doc[i:end])
		}
		i = end
	}
	if left > 0 {
		for at := range c.columns {
			if c.seen[at] != c.row && c.columns[at].required >= 0 { // it was not sent at all
				c.out = append(c.out, c.columns[at].required)
			}
		}
	}
	return c.out
}

func (c *rowChecker) find(n int, name string) int32 {
	if n < len(c.names) && c.names[n] == name {
		return c.at[n]
	}
	plain := name
	if strings.IndexByte(name, '\\') >= 0 {
		plain = decoded(`"` + name + `"`)
	}
	at, ok := c.byName[plain]
	if !ok {
		at = -1
	}
	if n < len(c.names) {
		c.names[n], c.at[n] = strings.Clone(name), at
	} else if n == len(c.names) && n < 4096 {
		c.names, c.at = append(c.names, strings.Clone(name)), append(c.at, at)
	}
	return at
}

func (c *rowChecker) value(r *columnRules, raw string) {
	if raw == "" || raw == "null" {
		if r.required >= 0 {
			c.out = append(c.out, r.required)
		}
		return
	}
	if r.allowed < 0 && r.forbidden < 0 {
		return
	}
	text := raw
	if raw[0] == '"' {
		if text = raw[1 : len(raw)-1]; strings.IndexByte(text, '\\') >= 0 {
			text = decoded(raw)
		}
	}
	if r.number {
		text = plainNumber(text)
	}
	if r.forbidden >= 0 {
		_, bad := r.banned[text]
		if day, ok := midnight(text); ok && !bad {
			_, bad = r.banned[day]
		}
		if bad {
			c.out = append(c.out, r.forbidden)
		}
	}
	if r.allowed >= 0 {
		if _, ok := r.values[text]; !ok {
			c.out = append(c.out, r.allowed)
		}
	}
}

// midnight returns the day of a text that is the very beginning of a day, so that one forbidden day such as
// 1970-01-01 covers every way the start of that day is written.
func midnight(text string) (string, bool) {
	if len(text) < 19 || (text[10] != 'T' && text[10] != ' ') || text[11:19] != "00:00:00" {
		return "", false
	}
	tail := text[19:]
	if strings.HasPrefix(tail, ".") {
		tail = strings.TrimLeft(tail[1:], "0")
	}
	return text[:10], tail == "" || tail == "Z" || tail == "+00:00"
}

func decoded(raw string) string {
	var out string
	if json.Unmarshal([]byte(raw), &out) != nil {
		return raw
	}
	return out
}

func blank(s string, i int) int {
	for i < len(s) && (s[i] == ' ' || s[i] == '\n' || s[i] == '\r' || s[i] == '\t') {
		i++
	}
	return i
}

// afterValue returns where the JSON value at i ends.
func afterValue(s string, i int) int {
	depth := 0
	for i < len(s) {
		switch s[i] {
		case '"':
			i++
			for i < len(s) {
				n := strings.IndexByte(s[i:], '"')
				if n < 0 {
					return len(s)
				}
				slashes := 0
				for j := i + n - 1; j >= i && s[j] == '\\'; j-- {
					slashes++
				}
				i += n + 1
				if slashes%2 == 0 {
					break
				}
			}
			if depth == 0 {
				return i
			}
		case '{', '[':
			depth++
			i++
		case '}', ']':
			if depth == 0 {
				return i
			}
			depth--
			i++
			if depth == 0 {
				return i
			}
		case ',', ' ', '\n', '\r', '\t', ':':
			if depth == 0 {
				return i
			}
			i++
		default:
			i++
		}
	}
	return len(s)
}

// plainNumber writes a number in one way: 7, 7.0 and 7e0 are the same.
func plainNumber(text string) string {
	if strings.ContainsAny(text, "eE") {
		f, err := strconv.ParseFloat(text, 64)
		if err != nil {
			return text
		}
		text = strconv.FormatFloat(f, 'f', -1, 64)
	}
	if strings.IndexByte(text, '.') >= 0 {
		text = strings.TrimRight(strings.TrimRight(text, "0"), ".")
	}
	return text
}
