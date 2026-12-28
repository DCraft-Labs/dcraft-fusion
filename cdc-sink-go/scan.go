package main

// Zero-allocation JSON scanner. The sink never builds a tree of the documents: it finds the byte span of every
// event's "after" document, compacts by primary key on spans, and streams only the surviving documents straight
// into Arrow builders (convert.go). No pointers are created per document, so the garbage collector has nothing to scan.

import (
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"unsafe"
)

var errJSON = errors.New("malformed json")

type scanner struct {
	s   string
	i   int
	err error
}

func (c *scanner) fail(msg string) {
	if c.err == nil {
		c.err = fmt.Errorf("%w: %s at offset %d", errJSON, msg, c.i)
	}
}

func (c *scanner) ws() {
	for c.i < len(c.s) {
		switch c.s[c.i] {
		case ' ', '\n', '\r', '\t':
			c.i++
		default:
			return
		}
	}
}

func (c *scanner) peek() byte {
	c.ws()
	if c.i >= len(c.s) {
		c.fail("unexpected end")
		return 0
	}
	return c.s[c.i]
}

// str reads a JSON string at c.i (the opening quote) and returns its raw content and whether it holds escapes.
func (c *scanner) str() (string, bool) {
	if c.i >= len(c.s) || c.s[c.i] != '"' {
		c.fail("expected string")
		return "", false
	}
	c.i++
	start := c.i
	j := strings.IndexByte(c.s[start:], '"')
	if j < 0 {
		c.fail("unterminated string")
		return "", false
	}
	if strings.IndexByte(c.s[start:start+j], '\\') < 0 { // fast path: no escapes
		c.i = start + j + 1
		return c.s[start : start+j], false
	}
	for c.i < len(c.s) { // slow path
		switch c.s[c.i] {
		case '\\':
			c.i += 2
		case '"':
			r := c.s[start:c.i]
			c.i++
			return r, true
		default:
			c.i++
		}
	}
	c.fail("unterminated string")
	return "", false
}

// text returns a string's decoded content.
func (c *scanner) text() string {
	s, esc := c.str()
	if esc {
		return unescape(s)
	}
	return s
}

func unescape(raw string) string {
	var out string
	if err := json.Unmarshal([]byte(`"`+raw+`"`), &out); err != nil {
		return raw
	}
	return out
}

// token returns a bare literal (number/true/false/null) and advances past it.
func (c *scanner) token() string {
	start := c.i
	for c.i < len(c.s) {
		switch c.s[c.i] {
		case ',', '}', ']', ' ', '\n', '\r', '\t':
			return c.s[start:c.i]
		}
		c.i++
	}
	return c.s[start:c.i]
}

// skip advances past one JSON value.
func (c *scanner) skip() {
	switch c.peek() {
	case '"':
		c.str()
	case '{', '[':
		depth := 0
		for c.i < len(c.s) {
			switch c.s[c.i] {
			case '"':
				c.str()
				if c.err != nil {
					return
				}
				continue
			case '{', '[':
				depth++
			case '}', ']':
				depth--
				if depth == 0 {
					c.i++
					return
				}
			}
			c.i++
		}
		c.fail("unterminated container")
	default:
		c.token()
	}
}

func (c *scanner) expect(b byte) {
	c.ws()
	if c.i >= len(c.s) || c.s[c.i] != b {
		c.fail(fmt.Sprintf("expected %q", b))
		return
	}
	c.i++
}

// uint reads a whole number that is not negative.
func (c *scanner) uint() uint64 {
	c.ws()
	n, err := strconv.ParseUint(c.token(), 10, 64)
	if err != nil {
		c.fail("expected a whole number")
	}
	return n
}

// pos reads a position, [a, b, c].
func (c *scanner) pos() (p Pos) {
	c.expect('[')
	for i := range p {
		if i > 0 {
			c.expect(',')
		}
		if c.err != nil {
			return p
		}
		p[i] = c.uint()
	}
	c.expect(']')
	return p
}

// strings reads a list of strings.
func (c *scanner) strings() []string {
	var out []string
	c.expect('[')
	for c.err == nil {
		if c.peek() == ']' {
			c.i++
			break
		}
		out = append(out, c.text())
		if c.peek() == ',' {
			c.i++
		}
	}
	return out
}

// findKey scans the object at c.i and returns the span of the value of the given key; the scanner ends after the object.
func (c *scanner) findKey(name string) (int, int) {
	off, end := -1, -1
	c.expect('{')
	for c.err == nil {
		if c.peek() == '}' {
			c.i++
			break
		}
		key, _ := c.str()
		c.expect(':')
		c.ws()
		if key == name {
			off = c.i
			c.skip()
			end = c.i
		} else {
			c.skip()
		}
		if c.peek() == ',' {
			c.i++
		}
	}
	return off, end
}

// findKeys does the same for several names. The span of names[i] goes to spans[2*i] and spans[2*i+1]; a name that
// is not there keeps its old span.
func (c *scanner) findKeys(names []string, spans []int32) {
	c.expect('{')
	for c.err == nil {
		if c.peek() == '}' {
			c.i++
			break
		}
		key, _ := c.str()
		c.expect(':')
		c.ws()
		off := c.i
		c.skip()
		for i, n := range names {
			if n == key {
				spans[2*i], spans[2*i+1] = int32(off), int32(c.i)
				break
			}
		}
		if c.peek() == ',' {
			c.i++
		}
	}
}

func unsafeString(b []byte) string { return unsafe.String(unsafe.SliceData(b), len(b)) }
