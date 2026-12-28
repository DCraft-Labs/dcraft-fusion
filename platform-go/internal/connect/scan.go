package connect

import (
	"bytes"
	"strconv"
	"unicode/utf8"
)

// fields calls do with every field of a JSON object, without making a map of it. false: the object is written in an
// unusual way, and the caller has to use encoding/json. The text must be valid JSON, as every json.RawMessage that
// came out of json.Unmarshal is; from other text it may take wrong values, but it never reads behind the end.
func fields(raw []byte, do func(name, value []byte)) bool {
	i := skipBlank(raw, 0)
	if i >= len(raw) || raw[i] != '{' {
		return false
	}
	if i = skipBlank(raw, i+1); i < len(raw) && raw[i] == '}' {
		return skipBlank(raw, i+1) == len(raw)
	}
	for {
		if i = skipBlank(raw, i); i >= len(raw) || raw[i] != '"' {
			return false
		}
		end := valueEnd(raw, i)
		if end < 0 || !plain(raw[i+1:end-1]) {
			return false
		}
		name := raw[i+1 : end-1]
		if i = skipBlank(raw, end); i >= len(raw) || raw[i] != ':' {
			return false
		}
		i = skipBlank(raw, i+1)
		if end = valueEnd(raw, i); end < 0 {
			return false
		}
		do(name, raw[i:end])
		if i = skipBlank(raw, end); i >= len(raw) {
			return false
		}
		if raw[i] == '}' {
			return skipBlank(raw, i+1) == len(raw)
		}
		if raw[i] != ',' {
			return false
		}
		i++
	}
}

func skipBlank(raw []byte, i int) int {
	for i < len(raw) && (raw[i] == ' ' || raw[i] == '\t' || raw[i] == '\n' || raw[i] == '\r') {
		i++
	}
	return i
}

// valueEnd is the place behind the value that begins at i, or -1.
func valueEnd(raw []byte, i int) int {
	depth := 0
	for i < len(raw) {
		switch raw[i] {
		case '"':
			for i++; ; i++ {
				at := bytes.IndexByte(raw[i:], '"')
				if at < 0 {
					return -1
				}
				i += at
				back := i - 1
				for raw[back] == '\\' {
					back--
				}
				if (i-back)%2 == 1 { // an even number of backslashes: the quote is not part of the text
					break
				}
			}
			i++
		case '{', '[':
			depth++
			i++
			continue
		case '}', ']':
			depth--
			i++
		case ',', ':', ' ', '\t', '\n', '\r':
			if depth == 0 {
				return -1
			}
			i++
			continue
		default: // a number, true, false or null
			for i < len(raw) && !ends(raw[i]) {
				i++
			}
		}
		if depth < 0 {
			return -1
		}
		if depth == 0 {
			return i
		}
	}
	return -1
}

func ends(c byte) bool {
	switch c {
	case ',', ':', ']', '}', ' ', '\t', '\n', '\r', '"', '{', '[':
		return true
	}
	return false
}

// plain tells whether the inside of a JSON text is the text itself.
func plain(inside []byte) bool { return bytes.IndexByte(inside, '\\') < 0 && utf8.Valid(inside) }

// keyText is the JSON of a key.
func keyText(key []any) string {
	if len(key) == 1 {
		if n, ok := key[0].(int64); ok {
			return "[" + strconv.FormatInt(n, 10) + "]"
		}
	}
	return string(marshal(key))
}
