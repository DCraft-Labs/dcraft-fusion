package access

import (
	"dcraft/platform/internal/access/personal"
	"dcraft/platform/internal/contract"
)

// TextCleaner hides personal values in texts for one caller, as the rules say. It asks the rules
// once per kind. Use one per request, not from several goroutines.
type TextCleaner struct {
	decide  Decide
	q       contract.Question
	callers []Caller
	modules []string
	masks   map[string]string
}

// NewTextCleaner prepares cleaning for the callers of one request. q names the engine and the
// tool, such as "search/<collection>"; its tables are ignored.
func NewTextCleaner(decide Decide, q contract.Question, callers []Caller) *TextCleaner {
	return &TextCleaner{decide: decide, q: q, callers: callers, masks: map[string]string{},
		modules: []string{contract.ModuleAccess, contract.ModuleResidency}}
}

// Clean returns the text as the callers may see it, and how many values it hid per kind.
func (t *TextCleaner) Clean(text string) (cleaned string, hidden map[string]int) {
	return personal.Clean(text, t.Mask)
}

// Mask says how one kind of personal value is hidden from these callers; "" means it is shown.
func (t *TextCleaner) Mask(kind string) string {
	mask, asked := t.masks[kind]
	if !asked {
		q := t.q
		q.Tables = []contract.Table{ToolResult(q.Tool, []string{kind})}
		mask = MaskFor(DecideAll(t.decide, q, t.callers, t.modules...))
		t.masks[kind] = mask
	}
	return mask
}

// MaskFor turns the answer about one column into the way to hide it; "" means it is shown.
func MaskFor(a contract.Answer) string {
	switch {
	case a.Decision == contract.Allow.String():
		return ""
	case len(a.Masks) > 0 && len(a.Filters) == 0:
		return a.Masks[0].Type
	}
	return "NULL"
}
