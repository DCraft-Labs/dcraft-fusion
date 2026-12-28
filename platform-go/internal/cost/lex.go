package cost

import (
	"strings"
	"unicode"
	"unicode/utf8"
)

type kind uint8

const (
	word   kind = iota // unquoted name or keyword, lower case
	quoted             // quoted name, as written without the quotes
	text               // string literal
	number
	param // ?, :name, $1
	symbol
)

type token struct {
	kind       kind
	text       string
	start, end int
}

func (t token) is(words ...string) bool {
	if t.kind != word && t.kind != symbol {
		return false
	}
	for _, w := range words {
		if t.text == w {
			return true
		}
	}
	return false
}

func (t token) isName() bool { return t.kind == word || t.kind == quoted }

// syntax is what differs between engines in how text is written.
type syntax struct {
	backslash   bool // 'it\'s'
	doubleText  bool // "text" is a string, not a name
	slashSlash  bool // a comment
	hashComment bool
}

func syntaxOf(engine string) syntax {
	switch engine {
	case "databricks", "spark":
		return syntax{backslash: true, doubleText: true}
	case "snowflake":
		return syntax{backslash: true, slashSlash: true}
	case "bigquery":
		return syntax{backslash: true, doubleText: true, hashComment: true}
	case "mysql", "starrocks", "singlestore":
		return syntax{backslash: true, doubleText: true, hashComment: true}
	case "clickhouse", "redshift", "redshift_serverless":
		return syntax{backslash: true}
	}
	return syntax{} // trino, athena, duckdb, postgres
}

// tokenize splits SQL into tokens and drops comments. ok is false when a quote or comment
// is never closed: the rest of the text then becomes one string literal, so that nothing
// in it can be mistaken for a name.
func tokenize(sql string, sx syntax) (out []token, ok bool) {
	ok = true
	add := func(k kind, text string, from, to int) { out = append(out, token{k, text, from, to}) }
	for i := 0; i < len(sql); {
		c := sql[i]
		rest := sql[i:]
		switch {
		case c <= ' ':
			i++
		case strings.HasPrefix(rest, "--") || (sx.slashSlash && strings.HasPrefix(rest, "//")) || (sx.hashComment && c == '#'):
			n := strings.IndexByte(rest, '\n')
			if n < 0 {
				return out, ok
			}
			i += n + 1
		case strings.HasPrefix(rest, "/*"):
			n := strings.Index(rest[2:], "*/")
			if n < 0 {
				return out, false
			}
			i += n + 4
		case c == '\'' || (c == '"' && sx.doubleText):
			end, closed := closing(sql, i, sx.backslash)
			add(text, sql[i:end], i, end)
			i, ok = end, ok && closed
		case c == '"' || c == '`':
			end, closed := closing(sql, i, false)
			if !closed {
				add(text, rest, i, len(sql))
				return out, false
			}
			q := string(c)
			add(quoted, strings.ReplaceAll(sql[i+1:end-1], q+q, q), i, end)
			i = end
		case c == '$':
			if end, isText, closed := dollar(sql, i); isText {
				add(text, sql[i:end], i, end)
				i, ok = end, ok && closed
				continue
			}
			end := i + 1
			for end < len(sql) && isWordByte(sql[end]) {
				end++
			}
			add(param, sql[i:end], i, end)
			i = end
		case c == '?':
			add(param, "?", i, i+1)
			i++
		case c >= '0' && c <= '9' || (c == '.' && i+1 < len(sql) && isDigit(sql[i+1]) && !afterName(out, i)):
			end := numberEnd(sql, i)
			add(number, sql[i:end], i, end)
			i = end
		case isWordStart(rest):
			end := i
			for end < len(sql) {
				r, n := utf8.DecodeRuneInString(sql[end:])
				if r != '_' && r != '$' && !unicode.IsLetter(r) && !unicode.IsDigit(r) {
					break
				}
				end += n
			}
			// Prefixed strings: r'..' (raw), b'..', x'..', n'..', u&'..'
			if from, raw, is := prefixed(sql, i, end, sx); is {
				stop, closed := closing(sql, from, sx.backslash && !raw)
				add(text, sql[i:stop], i, stop)
				i, ok = stop, ok && closed
				continue
			}
			add(word, strings.ToLower(sql[i:end]), i, end)
			i = end
		default:
			n := 1
			for _, op := range []string{"::", "=>", "->", "<=", ">=", "<>", "!=", "||", ":="} {
				if strings.HasPrefix(rest, op) {
					n = 2
					break
				}
			}
			if n == 1 {
				_, n = utf8.DecodeRuneInString(rest)
			}
			add(symbol, sql[i:i+n], i, i+n)
			i += n
		}
	}
	return out, ok
}

// closing finds the end of a quoted text. A doubled quote stands for the quote itself.
func closing(sql string, start int, backslash bool) (end int, closed bool) {
	q := sql[start]
	for i := start + 1; i < len(sql); i++ {
		switch {
		case sql[i] == '\\' && backslash:
			i++
		case sql[i] == q && i+1 < len(sql) && sql[i+1] == q:
			i++
		case sql[i] == q:
			return i + 1, true
		}
	}
	return len(sql), false
}

// dollar reads $$text$$ and $tag$text$tag$.
func dollar(sql string, start int) (end int, isText, closed bool) {
	n := start + 1
	for n < len(sql) && isWordByte(sql[n]) {
		n++
	}
	if n >= len(sql) || sql[n] != '$' || (n > start+1 && isDigit(sql[start+1])) {
		return 0, false, false
	}
	tag := sql[start : n+1]
	if at := strings.Index(sql[n+1:], tag); at >= 0 {
		return n + 1 + at + len(tag), true, true
	}
	return len(sql), true, false
}

func prefixed(sql string, start, end int, sx syntax) (from int, raw, is bool) {
	if end >= len(sql) {
		return 0, false, false
	}
	p, next := strings.ToLower(sql[start:end]), sql[end]
	if p == "u" && next == '&' && end+1 < len(sql) && sql[end+1] == '\'' {
		return end + 1, true, true
	}
	if next != '\'' && !(next == '"' && sx.doubleText) {
		return 0, false, false
	}
	switch p {
	case "r", "x", "b", "n", "e":
		return end, p == "r" || p == "x", true
	}
	return 0, false, false
}

func numberEnd(sql string, i int) int {
	start := i
	for i < len(sql) {
		c := sql[i]
		sign := (c == '+' || c == '-') && i > start && (sql[i-1] == 'e' || sql[i-1] == 'E')
		if !sign && c != '.' && !isWordByte(c) {
			break
		}
		i++
	}
	return i
}

func afterName(out []token, at int) bool {
	return len(out) > 0 && out[len(out)-1].end == at && (out[len(out)-1].isName() || out[len(out)-1].is(")", "]"))
}

func isDigit(c byte) bool { return c >= '0' && c <= '9' }

func isWordByte(c byte) bool {
	return c == '_' || isDigit(c) || (c|0x20 >= 'a' && c|0x20 <= 'z')
}

func isWordStart(s string) bool {
	r, _ := utf8.DecodeRuneInString(s)
	return r == '_' || unicode.IsLetter(r)
}
