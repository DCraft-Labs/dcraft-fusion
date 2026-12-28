package main

// Keeps erased people out of dead letters.

import (
	"crypto/hmac"
	"crypto/sha256"
	"errors"
	"fmt"
	"maps"
	"strings"
	"time"
)

// scrub takes the rows of erased people out of letters before they are stored. The Suppressor has filtered the events
// of the batch, but a letter holds the message as it came. It waits until the list is available, as the Suppressor does.
// The control plane does the same for letters that exist already (app/services/platform/privacy_letters.py).
func scrub(sup *Suppressor, alerts *alerts, letters []deadLetter) []deadLetter {
	if sup.off || len(letters) == 0 {
		return letters
	}
	list := waitFor(sup, func() (*peopleList, error) { return sup.current(sup.step) })
	out := make([]deadLetter, 0, len(letters))
	for _, l := range letters {
		people := list.tables[strings.ToLower(l.table)]
		if l.table == "" {
			people = everyone(list)
		}
		switch {
		case people == nil:
		case len(sup.key) < minPersonKeyBytes:
			l.unchecked = true
		default:
			how := ofAny
			if h, err := parseHeader(l.message); err == nil && people.field != "" {
				how = waitFor(sup, func() (valueKind, error) { return sup.kindOf(h.schemaID, people.field, ofAny) })
			}
			m := &letterSearch{personMatcher: &personMatcher{mac: hmac.New(sha256.New, sup.key), people: people.people, path: strings.Split(people.field, "."), whole: people.field, kind: how}}
			msg, left, err := withoutPeople(m, l.message)
			if err != nil {
				l.unchecked = true
				break
			}
			if m.guessed {
				alerts.raise("sink_dead_letter", "critical", strings.TrimSpace("Changes left out "+l.table),
					"A message that cannot be used holds a value that belongs to an erased person, but not in a column known to be the person's. Its rows were deleted. They may belong to somebody else: load the affected table again.", 1)
			}
			if l.message = msg; left == 0 {
				continue
			}
		}
		out = append(out, l)
	}
	return out
}

func waitFor[T any](sup *Suppressor, ask func() (T, error)) T {
	for {
		got, err := ask()
		if err == nil {
			return got
		}
		sup.onError(fmt.Errorf("writing stopped to keep erased people out: %w", err))
		time.Sleep(suppressRetry)
	}
}

// everyone is the list for a letter whose table is not known: all people of all tables, in no particular column.
func everyone(list *peopleList) *tablePeople {
	if len(list.tables) == 0 {
		return nil
	}
	all := &tablePeople{people: map[personHash]struct{}{}}
	for _, t := range list.tables {
		maps.Copy(all.people, t.people)
	}
	return all
}

// anywhere looks for an erased person in every value at c, for when their column is not known.
func (m *personMatcher) anywhere(c *scanner) {
	switch c.peek() {
	case '{':
		c.i++
		for c.err == nil && c.peek() != '}' {
			c.str()
			c.expect(':')
			m.anywhere(c)
			if c.peek() == ',' {
				c.i++
			}
		}
		c.i++
	case '[':
		m.list(c, func() { m.anywhere(c) })
	default:
		m.leaf(c)
	}
}

// letterSearch looks for erased people in the events of one letter.
type letterSearch struct {
	*personMatcher
	guessed bool // a value matched, but it is not known that its column is the person's
}

// inMember reports whether a member of an event, whose value is at off, names an erased person.
func (m *letterSearch) inMember(key, raw string, off int) bool {
	object := raw[off] == '{'
	if !object && key != "after" && key != "before" && key != "pk" { // a position or a time could equal a short ID
		return false
	}
	if object && m.whole != "" {
		return m.match(raw, off) != ""
	}
	m.found = ""
	m.anywhere(&scanner{s: raw, i: off})
	m.guessed = m.guessed || m.found != ""
	return m.found != ""
}

// withoutPeople returns the message without the events of erased people, and how many events are left. When only the
// old version of a row names the person, the row belongs to somebody else now: just that version goes.
func withoutPeople(m *letterSearch, raw string) (string, int, error) {
	h, err := parseHeader(raw)
	if err != nil {
		return "", 0, err
	}
	if h.evStart < 0 {
		return "", 0, errors.New("message without events")
	}
	var keep []string
	all, changed := 0, false
	c := &scanner{s: raw[:h.evEnd], i: h.evStart}
	for c.expect('['); c.err == nil && c.peek() == '{'; all++ {
		start, found, old, oldEnd := c.i, false, 0, 0
		c.i++
		for c.err == nil && c.peek() != '}' {
			key, _ := c.str()
			c.expect(':')
			if c.peek(); c.err != nil {
				break
			}
			at, hit := c.i, m.inMember(key, raw[:h.evEnd], c.i)
			c.skip()
			if hit && key == "before" {
				old, oldEnd = at, c.i
			}
			found = found || hit && key != "before"
			if c.peek() == ',' {
				c.i++
			}
		}
		c.i++
		changed = changed || found || old > 0
		switch {
		case found || c.err != nil:
		case old > 0:
			keep = append(keep, raw[start:old]+"null"+raw[oldEnd:c.i])
		default:
			keep = append(keep, raw[start:c.i])
		}
		if c.peek() == ',' {
			c.i++
		}
	}
	if c.expect(']'); c.err != nil {
		return "", 0, c.err
	}
	if !changed {
		return raw, max(all, 1), nil
	}
	return raw[:h.evStart] + "[" + strings.Join(keep, ",") + "]" + raw[h.evEnd:], len(keep), nil
}
