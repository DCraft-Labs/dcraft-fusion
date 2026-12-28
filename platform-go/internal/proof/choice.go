package proof

import (
	"slices"
	"strings"
)

// leftOut is the reason for columns that a connection does not copy.
const leftOut = "it is left out on purpose: the connection does not copy it"

// choice says which source columns the connection copies, and under which names.
type choice struct {
	Columns []string          `json:"columns"` // nil: all
	Renames map[string]string `json:"renames"`
}

func (c *choice) copies(column string) bool {
	return c == nil || c.Columns == nil || slices.Contains(c.Columns, column)
}

func (c *choice) nameOf(column string) string {
	if c != nil && c.Renames[column] != "" {
		return c.Renames[column]
	}
	return column
}

// sourceOf is the source column behind a column of the copy, where named writes the names. It is
// false when nothing is copied to it any more. src is empty for documents.
func (c *choice) sourceOf(copied string, named func(string) string, src []sourceColumn) (string, bool) {
	same := func(name string) bool { return strings.EqualFold(named(name), copied) }
	if c != nil {
		for from, to := range c.Renames {
			if same(to) {
				return from, c.copies(from)
			}
		}
		for from := range c.Renames {
			if same(from) {
				return "", false
			}
		}
		if at := slices.IndexFunc(c.Columns, same); at >= 0 {
			return c.Columns[at], true
		}
		if c.Columns != nil {
			return "", false
		}
	}
	if at := slices.IndexFunc(src, func(s sourceColumn) bool { return same(s.name) }); at >= 0 {
		return src[at].name, true
	}
	return copied, true
}
