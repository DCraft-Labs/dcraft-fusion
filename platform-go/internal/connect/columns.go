package connect

import (
	"fmt"
	"slices"
	"strings"
)

// choice says which columns of a table a connection copies, and under which names. A column that
// is left out must not leave this process: rows and column lists for a connection go through here.
type choice struct {
	Columns []string          `json:"columns"` // names at the source; nil: all, also ones added later
	Renames map[string]string `json:"renames"`
	Emptied []Column          `json:"emptied"` // copied earlier, now sent as null so that a reload empties them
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

// columns is the column list the connection is told about.
func (c *choice) columns(t Table, keys []string) ([]Column, error) {
	if c == nil {
		return t.Columns, nil
	}
	for _, k := range keys {
		if !c.copies(k) || c.nameOf(k) != k {
			return nil, Fatal(fmt.Errorf("%s.%s: the key column %s must be copied under its own name", t.Schema, t.Name, k))
		}
	}
	taken, out := map[string]bool{}, []Column{}
	for _, col := range t.Columns {
		if !c.copies(col.Name) {
			continue
		}
		col.Name = c.nameOf(col.Name)
		if low := strings.ToLower(col.Name); taken[low] && len(c.Renames) > 0 {
			return nil, Fatal(fmt.Errorf("%s.%s: two columns would both be called %s at the destination. Choose another name for one of them", t.Schema, t.Name, col.Name))
		} else {
			taken[low] = true
		}
		out = append(out, col)
	}
	for _, col := range c.Emptied {
		if low := strings.ToLower(col.Name); !taken[low] {
			taken[low], col.Nullable = true, true
			out = append(out, col)
		}
	}
	return out, nil
}

// row is a copy of a row with only what the connection may see.
func (c *choice) row(row map[string]any) map[string]any {
	if c == nil || row == nil {
		return row
	}
	out, taken := make(map[string]any, len(row)), map[string]bool{}
	for name, v := range row {
		if c.copies(name) {
			name = c.nameOf(name)
			out[name], taken[strings.ToLower(name)] = v, true
		}
	}
	for _, col := range c.Emptied {
		if !taken[strings.ToLower(col.Name)] {
			out[col.Name] = nil
		}
	}
	return out
}
