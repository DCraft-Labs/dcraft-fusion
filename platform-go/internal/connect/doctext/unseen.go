package doctext

import (
	"regexp"
	"strings"

	"golang.org/x/net/html/atom"
)

// element is an open element of an HTML page.
type element struct {
	name           string
	hidden, secret bool // not text at all; text that a reader does not see
}

// elements are the open ones. People leave out end tags, so some starts and ends close others too.
type elements struct {
	list   []element
	hidden int
}

const mostOpen = 1000

func (e *elements) open(tag element, a atom.Atom) {
	switch a {
	case atom.Area, atom.Base, atom.Br, atom.Col, atom.Embed, atom.Hr, atom.Img, atom.Input, atom.Link, atom.Meta, atom.Param, atom.Source,
		atom.Track, atom.Wbr:
		return // they have no content
	case atom.P, atom.Li, atom.Td, atom.Th, atom.Tr, atom.Dt, atom.Dd, atom.Option:
		if n := len(e.list); n > 0 && (e.list[n-1].name == tag.name || cellOf(e.list[n-1].name) && cellOf(tag.name)) {
			e.cut(n - 1)
		}
	}
	if n := len(e.list); n > 0 && e.list[n-1].name == "p" && blocks[a] {
		e.cut(n - 1)
	}
	if len(e.list) >= mostOpen {
		return
	}
	if e.list = append(e.list, tag); tag.hidden {
		e.hidden++
	}
}

func cellOf(name string) bool { return name == "td" || name == "th" }

var blocks = map[atom.Atom]bool{atom.Address: true, atom.Article: true, atom.Aside: true, atom.Blockquote: true, atom.Div: true, atom.Dl: true,
	atom.Fieldset: true, atom.Footer: true, atom.Form: true, atom.H1: true, atom.H2: true, atom.H3: true, atom.H4: true, atom.H5: true,
	atom.H6: true, atom.Header: true, atom.Main: true, atom.Nav: true, atom.Ol: true, atom.P: true, atom.Pre: true, atom.Section: true,
	atom.Table: true, atom.Ul: true}

func (e *elements) close(name string) {
	for i := len(e.list) - 1; i >= 0; i-- {
		if e.list[i].name == name {
			e.cut(i)
			return
		}
	}
}

func (e *elements) cut(n int) {
	for _, tag := range e.list[n:] {
		if tag.hidden {
			e.hidden--
		}
	}
	e.list = e.list[:n]
}

// secret says whether the text here would be text if it were not hidden.
func (e *elements) secret() bool {
	secret := false
	for _, tag := range e.list {
		if tag.hidden && !tag.secret {
			return false
		}
		secret = secret || tag.secret
	}
	return secret
}

var noSize = regexp.MustCompile(`(^|;)(font-size|opacity):0*\.?0+([a-z%]*)(!important)?(;|$)`)

// unshown says whether an attribute hides an element. Style sheets are not looked at, and neither
// are colours: white letters can stand on a dark ground.
func unshown(key, value string) bool {
	value = strings.ToLower(strings.Join(strings.Fields(value), ""))
	switch strings.ToLower(key) {
	case "hidden":
		return value != "until-found"
	case "style":
		return strings.Contains(value, "display:none") || strings.Contains(value, "visibility:hidden") || noSize.MatchString(value)
	}
	return false
}
