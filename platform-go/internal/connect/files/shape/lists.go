package shape

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"dcraft/platform/internal/connect"
)

// Lines reads a setting with one entry per line: "name: rest". Empty lines and # are ignored.
func Lines(setting, text, separator string) (names []string, rest map[string]string, err error) {
	rest = map[string]string{}
	for i, line := range strings.Split(text, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		name, value, ok := strings.Cut(line, separator)
		name, value = strings.TrimSpace(name), strings.TrimSpace(value)
		if !ok || name == "" || value == "" {
			return nil, nil, fmt.Errorf("line %d of %q must look like: name%s value", i+1, setting, separator)
		}
		if _, twice := rest[name]; twice {
			return nil, nil, fmt.Errorf("%q names %s twice", setting, name)
		}
		names, rest[name] = append(names, name), value
	}
	return names, rest, nil
}

// Names splits "a, b, c".
func Names(text string) (out []string) {
	for _, one := range strings.Split(text, ",") {
		if one = strings.TrimSpace(one); one != "" {
			out = append(out, one)
		}
	}
	return out
}

// Keys reads the setting that names key fields per table: "orders: order_id, line_no".
func Keys(setting, text string) (map[string][]string, error) {
	names, rest, err := Lines(setting, text, ":")
	if err != nil {
		return nil, err
	}
	out := map[string][]string{}
	for _, name := range names {
		if out[name] = Names(rest[name]); len(out[name]) == 0 {
			return nil, fmt.Errorf("%q names no field for %s", setting, name)
		}
	}
	return out, nil
}

var decimalType = regexp.MustCompile(`^(?i:decimal)\s*\(\s*(\d+)\s*,\s*(\d+)\s*\)$`)

// Types reads the setting that gives types per table: "orders: amount decimal(12,2), day date".
func Types(setting, text string) (map[string]map[string]connect.Column, error) {
	names, rest, err := Lines(setting, text, ":")
	if err != nil {
		return nil, err
	}
	plain := map[string]bool{connect.Boolean: true, connect.Int: true, connect.Long: true, connect.Float: true, connect.Double: true,
		connect.Date: true, connect.Time: true, connect.Timestamp: true, connect.Timestamptz: true, connect.String: true}
	out := map[string]map[string]connect.Column{}
	for _, table := range names {
		out[table] = map[string]connect.Column{}
		for _, one := range splitOutside(rest[table]) {
			at := strings.IndexAny(one, " \t")
			if at < 0 {
				return nil, fmt.Errorf("%q: %q of %s has no type", setting, one, table)
			}
			name, kind := one[:at], strings.TrimSpace(one[at:])
			col := connect.Column{Type: strings.ToLower(kind)}
			if m := decimalType.FindStringSubmatch(kind); m != nil {
				p, _ := strconv.Atoi(m[1])
				s, _ := strconv.Atoi(m[2])
				if p < 1 || p > 38 || s > p {
					return nil, fmt.Errorf("%q: %s of %s must have 1 to 38 digits", setting, name, table)
				}
				col = DecimalColumn(p, s)
			} else if !plain[col.Type] {
				return nil, fmt.Errorf("%q: %s of %s has the unknown type %q", setting, name, table, kind)
			}
			col.Name, col.Nullable = name, true
			out[table][name] = col
		}
	}
	return out, nil
}

// splitOutside splits at commas that are not inside brackets.
func splitOutside(text string) (out []string) {
	depth, start := 0, 0
	add := func(s string) {
		if s = strings.TrimSpace(s); s != "" {
			out = append(out, s)
		}
	}
	for i, r := range text {
		switch {
		case r == '(':
			depth++
		case r == ')':
			depth--
		case r == ',' && depth == 0:
			add(text[start:i])
			start = i + 1
		}
	}
	add(text[start:])
	return out
}

// Pattern turns a pattern with *, ** and ? into an expression. * and ? stop at a slash.
func Pattern(text string) *regexp.Regexp {
	var b strings.Builder
	b.WriteString(`(?s)^`)
	for i := 0; i < len(text); i++ {
		switch {
		case strings.HasPrefix(text[i:], "**/"):
			b.WriteString(`(?:.*/)?`)
			i += 2
		case strings.HasPrefix(text[i:], "**"):
			b.WriteString(`.*`)
			i++
		case text[i] == '*':
			b.WriteString(`[^/]*`)
		case text[i] == '?':
			b.WriteString(`[^/]`)
		default:
			end := i + 1
			for end < len(text) && text[end] != '*' && text[end] != '?' {
				end++
			}
			b.WriteString(regexp.QuoteMeta(text[i:end]))
			i = end - 1
		}
	}
	b.WriteString(`$`)
	return regexp.MustCompile(b.String())
}

// Prefix is the part of a pattern before its first * or ?.
func Prefix(text string) string {
	if i := strings.IndexAny(text, "*?"); i >= 0 {
		return text[:i]
	}
	return text
}
