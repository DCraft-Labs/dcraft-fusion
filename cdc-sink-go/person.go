package main

// Finds the rows of a person in the JSON text of a message.

import (
	"encoding/base64"
	"encoding/hex"
	"hash"
	"io"
	"slices"
	"strings"
)

type personMatcher struct {
	mac    hash.Hash
	people map[personHash]struct{}
	path   []string // person_field split at dots, for a field inside a nested document
	whole  string
	kind   valueKind
	found  string // hash of the erased person that matched
}

// valueKind is what a column holds, which decides how a value in JSON text is read.
type valueKind byte

const (
	ofText valueKind = iota // also: not declared
	ofNumbers
	ofBytes // as base64
	ofAny   // it is not known which column this is
)

// match returns the hash of the erased person the document at off belongs to, or "".
func (m *personMatcher) match(doc string, off int) string {
	m.found = ""
	m.object(&scanner{s: doc, i: off}, m.path, true)
	return m.found
}

func (m *personMatcher) object(c *scanner, path []string, top bool) {
	if c.peek() != '{' {
		c.skip()
		return
	}
	c.i++
	for c.err == nil && c.peek() != '}' {
		key, esc := c.str()
		if esc {
			key = unescape(key)
		}
		c.expect(':')
		switch {
		case strings.EqualFold(key, path[0]) && len(path) > 1:
			m.nested(c, path[1:])
		case strings.EqualFold(key, path[0]) || top && strings.EqualFold(key, m.whole):
			m.leaf(c)
		default:
			c.skip()
		}
		if c.peek() == ',' {
			c.i++
		}
	}
	c.i++
}

func (m *personMatcher) nested(c *scanner, path []string) {
	if c.peek() != '[' {
		m.object(c, path, false)
		return
	}
	m.list(c, func() { m.object(c, path, false) })
}

func (m *personMatcher) list(c *scanner, each func()) {
	c.i++
	for c.err == nil && c.peek() != ']' {
		each()
		if c.peek() == ',' {
			c.i++
		}
	}
	c.i++
}

func (m *personMatcher) leaf(c *scanner) {
	switch c.peek() {
	case '"':
		text := c.text()
		switch m.kind {
		case ofNumbers:
			m.check(numberSpellings(text))
		case ofBytes:
			m.check(bytesIn(text))
		case ofAny:
			m.check(slices.Concat(textSpellings(text), numberSpellings(text), bytesIn(text)))
		default:
			m.check(textSpellings(text))
		}
	case '[':
		m.list(c, func() { m.leaf(c) })
	case '{':
		c.skip()
	case 'n':
		c.token()
	default:
		m.check(numberSpellings(c.token()))
	}
}

// bytesIn gives the spellings of a binary value as the sources send it. Anything else is only text.
func bytesIn(text string) []string {
	if b, err := base64.StdEncoding.DecodeString(text); err == nil {
		return byteSpellings(b)
	}
	return textSpellings(text)
}

func (m *personMatcher) check(spellings []string) {
	for _, value := range spellings {
		m.mac.Reset()
		_, _ = io.WriteString(m.mac, value)
		var h personHash
		m.mac.Sum(h[:0])
		if _, hit := m.people[h]; hit {
			m.found = hex.EncodeToString(h[:])
			return
		}
	}
}
