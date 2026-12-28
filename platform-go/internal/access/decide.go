package access

import (
	"strings"

	"dcraft/platform/internal/contract"
)

// Decide is the engine's Decide, or its Check when nothing should be recorded.
type Decide func(q contract.Question, modules ...string) contract.Answer

// DecideAll asks once for every caller and keeps the strictest answer. Without a caller it
// refuses.
func DecideAll(decide Decide, q contract.Question, callers []Caller, modules ...string) contract.Answer {
	if len(callers) == 0 {
		return contract.Answer{Decision: contract.Deny.String(), Reason: "the token does not say who is calling"}
	}
	var out contract.Answer
	for i, c := range callers {
		q.Who, q.OnBehalfOf = c.Who, c.OnBehalfOf
		a := decide(q, modules...)
		if i == 0 {
			out = a
			continue
		}
		masks, filters := append(out.Masks, a.Masks...), append(out.Filters, a.Filters...)
		watched := append(out.Watched, a.Watched...)
		if effects[a.Decision] > effects[out.Decision] {
			out = a
		}
		out.Masks, out.Filters, out.Watched = masks, filters, watched
	}
	if out.Decision == contract.Deny.String() {
		out.Masks, out.Filters = nil, nil
	}
	out.Masks = StrictestMasks(out.Masks)
	return out
}

var maskStrength = map[string]int{
	"SHOW_LAST_4": 1, "SHOW_FIRST_4": 1, "DATE_SHOW_YEAR": 2, "HASH": 3, "REDACT": 4, "NULL": 5,
}

// StrictestMasks keeps one mask per column. Two different partial masks together could show
// more than either alone, so they become REDACT.
func StrictestMasks(masks []contract.ColumnMask) []contract.ColumnMask {
	at := map[string]int{}
	var out []contract.ColumnMask
	for _, m := range masks {
		key := strings.ToLower(m.Table + "\x00" + m.Column)
		i, ok := at[key]
		if !ok {
			at[key] = len(out)
			out = append(out, m)
			continue
		}
		have, got := maskStrength[out[i].Type], maskStrength[m.Type]
		switch {
		case out[i].Type == m.Type:
		case got == 0 || have == got:
			out[i].Type = "REDACT"
		case got > have:
			out[i].Type = m.Type
		}
	}
	return out
}
