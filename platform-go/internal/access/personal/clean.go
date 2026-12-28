package personal

import "strings"

// Removed stands where a personal value was.
const Removed = "[removed]"

// Clean hides the personal values inside a text. mask says how to hide one kind ("REDACT",
// "SHOW_LAST_4", ...), or "" when that kind may be seen. hidden counts what was hidden per kind.
// Names and addresses have no fixed form, so they stay.
func Clean(text string, mask func(kind string) string) (cleaned string, hidden map[string]int) {
	var b strings.Builder
	at := 0
	for _, s := range Find(text) {
		m := mask(s.Kind)
		if m == "" {
			continue
		}
		if hidden == nil {
			hidden = map[string]int{}
		}
		hidden[s.Kind]++
		b.WriteString(text[at:s.Start])
		b.WriteString(Hide(m, text[s.Start:s.End]))
		at = s.End
	}
	if at == 0 {
		return text, hidden
	}
	b.WriteString(text[at:])
	return b.String(), hidden
}

// Hide shows what a mask leaves visible of one value. HASH hides everything: a plain hash of a
// phone number can be guessed. An unknown mask hides everything too.
func Hide(mask, value string) string {
	r := []rune(value)
	switch {
	case mask == "SHOW_LAST_4" && len(r) > 4:
		return "****" + string(r[len(r)-4:])
	case mask == "SHOW_FIRST_4" && len(r) > 4:
		return string(r[:4]) + "****"
	case mask == "DATE_SHOW_YEAR" && len(r) >= 10 && r[4] == '-':
		return string(r[:4])
	}
	return Removed
}
