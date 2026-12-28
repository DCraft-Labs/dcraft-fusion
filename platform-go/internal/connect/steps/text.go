package steps

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

// The letters whose other case DuckDB knows differently from Go. TestEveryLetter checks them.
var upperToo, lowerToo = caseDifferences()

func upper(s string) string { return mapCase(s, upperToo, unicode.ToUpper) }
func lower(s string) string { return mapCase(s, lowerToo, unicode.ToLower) }

func mapCase(s string, special map[rune]rune, usual func(rune) rune) string {
	return strings.Map(func(r rune) rune {
		if to, ok := special[r]; ok {
			return to
		}
		return usual(r)
	}, s)
}

func isSpace(r rune) bool { return unicode.Is(unicode.Zs, r) }

// piece is substring(s, start, length): places count from 1, and place 0 uses up one of the length.
func piece(s string, start, length int) string {
	r := []rune(s)
	from, to := start-1, start-1+length
	from, to = max(from, 0), min(to, len(r))
	if from >= to {
		return ""
	}
	return string(r[from:to])
}

func pad(s string, length int, with string, left bool) (string, error) {
	r := []rune(s)
	if len(r) >= length {
		return string(r[:length]), nil
	}
	if with == "" {
		return "", errors.New("the text to fill up with is empty")
	}
	fill := []rune(strings.Repeat(with, (length-len(r))/utf8.RuneCountInString(with)+1))[:length-len(r)]
	if left {
		return string(fill) + s, nil
	}
	return s + string(fill), nil
}

func hashText(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

// integer reads a whole number the way Python's int() does; negative ones become 0.
func (s step) integer(key string, otherwise int) (int, error) {
	if raw, ok := s.fields[key]; ok {
		n, err := strconv.Atoi(strings.TrimSpace(strings.Trim(string(raw), `"`)))
		if err != nil {
			return 0, fmt.Errorf("%s must be a whole number", key)
		}
		otherwise = n
	}
	return min(max(otherwise, 0), 1<<20), nil
}

// written reads text that a person may also have entered as a whole number.
func (s step) written(key, otherwise string) (string, error) {
	raw, ok := s.fields[key]
	if !ok {
		return otherwise, nil
	}
	var text string
	if json.Unmarshal(raw, &text) == nil && string(raw) != "null" {
		return text, nil
	}
	if _, err := strconv.Atoi(string(raw)); err == nil {
		return string(raw), nil
	}
	return "", fmt.Errorf("%s must be text", key)
}

func textStep(t *table, s step) ([]func([]any) error, error) {
	col, op, old := "", "", "trim"
	if err := s.texts(map[string]*string{"column": &col, "op": &op, "operation": &old}); err != nil {
		return nil, err
	}
	if op == "" {
		op = old
	}
	out, err := s.text("output_column", col)
	if err != nil {
		return nil, err
	}
	at, err := t.find(col)
	if err != nil {
		return nil, err
	}
	params, err := s.params("params", "extra")
	if err != nil {
		return nil, err
	}
	if from := t.types[at]; op == "concat" {
		conv, err := caster(from, kind{id: text})
		if err != nil {
			return nil, err
		}
		suffix, err := params.written("suffix", "")
		if err != nil {
			return nil, err
		}
		return one(t.assign(out, kind{id: text}, kind{id: text}, func(row []any) (any, error) {
			if row[at] == nil {
				return suffix, nil // DuckDB's concat leaves out NULL
			}
			v, err := conv(row[at])
			if err != nil {
				return nil, err
			}
			return v.(string) + suffix, nil
		}))
	} else if !from.isText() {
		return nil, fmt.Errorf("it needs text, and the column is %s. Cast it to string first", from)
	}
	do, err := textOp(op, params)
	if err != nil {
		return nil, err
	}
	return one(t.assign(out, kind{id: text}, kind{id: text}, func(row []any) (any, error) {
		if row[at] == nil {
			return nil, nil
		}
		return do(row[at].(string))
	}))
}

func textOp(op string, params step) (func(string) (any, error), error) {
	plain := func(f func(string) string) (func(string) (any, error), error) {
		return func(s string) (any, error) { return f(s), nil }, nil
	}
	switch op {
	case "upper":
		return plain(upper)
	case "lower":
		return plain(lower)
	case "trim":
		return plain(func(s string) string { return strings.TrimFunc(s, isSpace) })
	case "ltrim":
		return plain(func(s string) string { return strings.TrimLeftFunc(s, isSpace) })
	case "rtrim":
		return plain(func(s string) string { return strings.TrimRightFunc(s, isSpace) })
	case "substring":
		start, err := params.integer("start", 1)
		if err != nil {
			return nil, err
		}
		length, err := params.integer("length", 255)
		if err != nil {
			return nil, err
		}
		return plain(func(s string) string { return piece(s, start, length) })
	case "replace":
		from, err := params.written("from", "")
		if err != nil {
			return nil, err
		}
		to, err := params.written("to", "")
		if err != nil {
			return nil, err
		}
		return plain(func(s string) string { return replaceAll(s, from, to) })
	case "lpad", "rpad":
		length, err := params.integer("length", 10)
		if err != nil {
			return nil, err
		}
		with, err := params.written("pad", " ")
		if err != nil {
			return nil, err
		}
		return func(s string) (any, error) { return pad(s, length, with, op == "lpad") }, nil
	}
	return nil, fmt.Errorf("the text operation %q is not known", op)
}

func replaceAll(s, from, to string) string {
	if from == "" {
		return s
	}
	return strings.ReplaceAll(s, from, to)
}

func maskStep(t *table, s step) ([]func([]any) error, error) {
	col, strategy := "", "last4"
	if err := s.texts(map[string]*string{"column": &col, "strategy": &strategy}); err != nil {
		return nil, err
	}
	out, err := s.text("output_column", col)
	if err != nil {
		return nil, err
	}
	at, err := t.find(col)
	if err != nil {
		return nil, err
	}
	from := t.types[at]
	var mask func(string) string
	switch strategy {
	case "hash", "keyed_hash", "token":
		hashed := hashText
		if strategy == "token" {
			if t.tokens == nil {
				t.tokens = &tokens{}
			}
			hashed = t.tokens.make
		}
		if strategy == "keyed_hash" {
			if hashed = keyedHash(); hashed == nil {
				return nil, errNoMaskKey
			}
		}
		conv, err := caster(from, kind{id: text})
		if err != nil {
			return nil, err
		}
		if out == col && !from.isText() {
			return nil, fmt.Errorf("a hash or token is text, and the column is %s. Cast it to string first", from)
		}
		return one(t.assign(out, kind{id: text}, kind{id: text}, func(row []any) (any, error) {
			if row[at] == nil {
				return nil, nil
			}
			v, err := conv(row[at])
			if err != nil {
				return nil, err
			}
			if strategy == "token" && t.tokens.with.Load() == nil {
				return nil, errNoTokenKey
			}
			return hashed(v.(string)), nil
		}))
	case "last4":
		mask = func(s string) string {
			if r := []rune(s); len(r) > 4 {
				return strings.Repeat("*", len(r)-4) + string(r[len(r)-4:])
			}
			return s
		}
	case "first4":
		mask = func(s string) string {
			if r := []rune(s); len(r) > 4 {
				return string(r[:4]) + strings.Repeat("*", len(r)-4)
			}
			return s
		}
	case "email":
		mask = func(s string) string {
			if i := strings.IndexByte(s, '@'); i >= 0 {
				return piece(s, 1, 1) + "***" + s[i:]
			}
			return strings.Repeat("*", utf8.RuneCountInString(s))
		}
	default: // "null", and like in Python every strategy that is not known
		return one(t.assign(out, kind{id: text}, kind{id: null}, func([]any) (any, error) { return nil, nil }))
	}
	if !from.isText() {
		return nil, fmt.Errorf("this mask needs text, and the column is %s. Cast it to string first", from)
	}
	return one(t.assign(out, kind{id: text}, kind{id: text}, func(row []any) (any, error) {
		if row[at] == nil {
			return nil, nil
		}
		return mask(row[at].(string)), nil
	}))
}
