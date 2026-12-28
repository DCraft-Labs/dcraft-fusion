package vectors

import (
	"fmt"
	"slices"
	"strconv"
	"strings"

	"dcraft/platform/internal/access/personal"
)

// Replaceable are the kinds of personal values that can be found inside a text. Names and
// addresses have no fixed form.
var Replaceable = []string{personal.Email, personal.Phone, personal.Card, personal.IBAN, personal.Aadhaar, personal.PAN,
	personal.SSN, personal.NINO, personal.Passport, personal.Birth}

// replacePersonal takes values of these kinds out of a text before it is cut, embedded and stored.
func replacePersonal(text string, kinds []string) (clean, taken string) {
	if len(kinds) == 0 {
		return text, ""
	}
	clean, counts := personal.Clean(text, func(kind string) string {
		if slices.Contains(kinds, kind) {
			return "REDACT"
		}
		return ""
	})
	var parts []string
	for _, kind := range Replaceable {
		if n := counts[kind]; n > 0 {
			parts = append(parts, fmt.Sprintf("%s:%d", kind, n))
		}
	}
	return clean, strings.Join(parts, ",")
}

func addTaken(to map[string]int64, taken string) {
	for _, part := range split(taken) {
		kind, count, _ := strings.Cut(part, ":")
		if n, err := strconv.ParseInt(count, 10, 64); err == nil {
			to[kind] += n
		}
	}
}
