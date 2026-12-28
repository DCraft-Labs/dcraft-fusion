package oracle

import (
	"errors"
	"fmt"
)

// measure is the SQL that tells an empty large object from NULL: the driver gives nil for both.
func (c column) measure(at string) string {
	switch c.kind {
	case "CLOB", "NCLOB", "BLOB":
		return "DBMS_LOB.GETLENGTH(" + at + ")"
	case "XMLTYPE":
		return "CASE WHEN " + at + " IS NOT NULL THEN 1 END"
	}
	return ""
}

// readsOf lists what to select for these columns: the value, and the length of a large object.
func readsOf(cols []column) (out []string) {
	for _, c := range cols {
		at := "t." + quote(c.name)
		out = append(out, c.read(at))
		if size := c.measure(at); size != "" {
			out = append(out, size)
		}
	}
	return out
}

// spot is the place of a column in the result of readsOf.
func spot(cols []column, name string) int {
	i := 0
	for _, c := range cols {
		if c.name == name {
			return i
		}
		if i++; c.measure("") != "" {
			i++
		}
	}
	return -1
}

func rowOf(cols []column, raw []any) (map[string]any, error) {
	row, i := make(map[string]any, len(cols)), 0
	for _, c := range cols {
		v, err := c.value(raw[i])
		if err != nil {
			return nil, fmt.Errorf("column %s: %w", c.name, err)
		}
		if i++; c.measure("") != "" {
			if v == nil && raw[i] != nil {
				if n := fmt.Sprint(raw[i]); n != "0" {
					return nil, fmt.Errorf("column %s: %w", c.name, errors.New("a large object has a length but came without its content"))
				}
				v = ""
			}
			i++
		}
		row[c.name] = v
	}
	return row, nil
}
