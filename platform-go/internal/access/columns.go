package access

import (
	"fmt"
	"slices"
	"sort"
	"strings"

	"dcraft/platform/internal/contract"
	"dcraft/platform/internal/policy"
)

// Values found in the result of a tool have no table. They are asked about as columns named
// "found:<kind>" of a table named "tool:<server>/<tool>", and always count as personal.
const (
	toolResult = "tool:"
	found      = "found:"
)

// ToolResult names what a tool returned as a table, for rules on tool results.
func ToolResult(tool string, kinds []string) contract.Table {
	t := contract.Table{Ref: toolResult + strings.ToLower(tool), Columns: []string{}}
	for _, k := range kinds {
		t.Columns = append(t.Columns, found+k)
	}
	return t
}

// FoundKind undoes the column naming of ToolResult.
func FoundKind(column string) (kind string, ok bool) { return strings.CutPrefix(column, found) }

func isToolResult(ref string) bool { return strings.HasPrefix(ref, toolResult) }

func tagsOf(s *policy.State, ref, column string) (tags []string, checked bool) {
	if isToolResult(ref) && strings.HasPrefix(column, found) {
		return []string{"personal"}, true
	}
	return s.Tags(ref, column)
}

// Hit lists the columns of one table that a rule is about.
type Hit struct {
	Matched   []string // by name or by tag
	Unchecked []string // nobody looked at them, so they may match: never treated as safe
	Unlisted  bool     // the caller did not name the columns, and we do not know them either
	tags      []string
}

func (h Hit) Empty() bool { return len(h.Matched) == 0 && len(h.Unchecked) == 0 && !h.Unlisted }

func (h Hit) Columns() []string { return slices.Concat(h.Matched, h.Unchecked) }

func (h Hit) Reason() string {
	var parts []string
	if len(h.Matched) > 0 {
		what := "limited by name"
		if len(h.tags) > 0 {
			what = "limited (" + strings.Join(h.tags, ", ") + ")"
		}
		parts = append(parts, names(h.Matched)+" "+what)
	}
	if len(h.Unchecked) > 0 {
		parts = append(parts, names(h.Unchecked)+" never checked for personal data")
	}
	if h.Unlisted {
		parts = append(parts, "its columns are unknown and were never checked")
	}
	return strings.Join(parts, "; ")
}

func names(list []string) string {
	if len(list) > 5 {
		return fmt.Sprintf("%s and %d more", strings.Join(list[:5], ", "), len(list)-5)
	}
	return strings.Join(list, ", ")
}

// Match finds the columns a rule is about. A table without a column list means every column.
func Match(s *policy.State, tags, patterns []string, t contract.Table) Hit {
	h := Hit{tags: tags}
	columns, all := t.Columns, t.Columns == nil
	measured := false
	if len(patterns) > 0 && !IsKnown(s, t.Ref) {
		h.Unlisted = true // a view can give a column another name
	}
	if all {
		columns, measured = KnownColumns(s, t.Ref)
		// Tags of some columns do not say that there are no others.
		h.Unlisted = h.Unlisted || (!measured && (len(tags) > 0 || hasWildcard(patterns)))
	}
	for _, c := range columns {
		c = strings.ToLower(c)
		if matchName(patterns, c) {
			h.Matched = append(h.Matched, c)
			continue
		}
		if len(tags) == 0 {
			continue
		}
		got, checked := tagsOf(s, t.Ref, c)
		switch {
		case !checked:
			h.Unchecked = append(h.Unchecked, c)
		case slices.ContainsFunc(got, func(g string) bool { return slices.Contains(tags, g) }):
			h.Matched = append(h.Matched, c)
		}
	}
	if all && !measured {
		// The list may be incomplete: a column named by the rule counts even if we never saw it.
		for _, p := range patterns {
			p = strings.ToLower(p)
			if !strings.Contains(p, "*") && !slices.Contains(h.Matched, p) {
				h.Matched = append(h.Matched, p)
			}
		}
	}
	return h
}

// MatchCopies is Match by tag for one table that is known under several names. A column is matched
// when it is under any name, and unchecked only when nobody looked at it under any of them.
func MatchCopies(s *policy.State, tags, refs, columns []string) Hit {
	out := Hit{tags: tags}
	if columns == nil {
		seen, complete := map[string]bool{}, false
		for _, ref := range refs {
			known, measured := KnownColumns(s, ref)
			complete = complete || measured
			for _, c := range known {
				seen[c] = true
			}
		}
		for c := range seen {
			columns = append(columns, c)
		}
		sort.Strings(columns)
		out.Unlisted = !complete
	}
	for _, c := range columns {
		c = strings.ToLower(c)
		matched, checked := false, false
		for _, ref := range refs {
			h := Match(s, tags, nil, contract.Table{Ref: ref, Columns: []string{c}})
			matched = matched || len(h.Matched) > 0
			checked = checked || len(h.Unchecked) == 0
		}
		switch {
		case matched:
			out.Matched = append(out.Matched, c)
		case !checked:
			out.Unchecked = append(out.Unchecked, c)
		}
	}
	return out
}

// IsKnown is false for a name that nobody has measured, tagged or described. It can be a view,
// which shows the data of other tables, under other names.
func IsKnown(s *policy.State, ref string) bool {
	ref = strings.ToLower(ref)
	_, known := s.Tables[ref]
	return known || isToolResult(ref) || strings.HasPrefix(ref, "information_schema.")
}

// KnownColumns lists the columns we have seen, from tags and from measuring the table.
// measured is true when the list comes from the table itself.
func KnownColumns(s *policy.State, ref string) (columns []string, measured bool) {
	info := s.Tables[strings.ToLower(ref)]
	seen := map[string]bool{}
	for c := range info.Tags {
		seen[strings.ToLower(c)] = true
	}
	if info.Stats != nil && len(info.Stats.ColumnBytes) > 0 {
		measured = true
		for c := range info.Stats.ColumnBytes {
			seen[strings.ToLower(c)] = true
		}
	}
	for c := range seen {
		columns = append(columns, c)
	}
	sort.Strings(columns)
	return columns, measured
}

func matchName(patterns []string, column string) bool {
	return slices.ContainsFunc(patterns, func(p string) bool { return policy.Match(p, column) })
}

func hasWildcard(patterns []string) bool {
	return slices.ContainsFunc(patterns, func(p string) bool { return strings.Contains(p, "*") })
}
