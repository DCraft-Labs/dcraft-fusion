// Package stem brings the forms of a word together: "invoices" and "invoiced" become "invoic",
// "Rechnungen" becomes "rechnung". It follows the published Snowball rules for English and German.
// Stores with rules of their own (PostgreSQL, OpenSearch, Elasticsearch) do not need it.
package stem

import "strings"

const vowels = "aeiouy"

func vowel(c byte) bool { return strings.IndexByte(vowels, c) >= 0 }

func hasVowel(s string) bool { return strings.ContainsAny(s, vowels) }

// after returns the place behind the first consonant that follows a vowel, from at on.
func after(w string, at int) int {
	for i := at + 1; i < len(w); i++ {
		if vowel(w[i-1]) && !vowel(w[i]) {
			return i + 1
		}
	}
	return len(w)
}

var englishWhole = map[string]string{"skis": "ski", "skies": "sky", "idly": "idl", "gently": "gentl", "ugly": "ugli", "early": "earli",
	"only": "onli", "singly": "singl", "sky": "sky", "news": "news", "howe": "howe", "atlas": "atlas", "cosmos": "cosmos", "bias": "bias", "andes": "andes"}

type rule struct{ from, to string }

// The first ending that fits decides, so longer ones come first.
var (
	step2 = []rule{{"ization", "ize"}, {"ational", "ate"}, {"fulness", "ful"}, {"ousness", "ous"}, {"iveness", "ive"}, {"tional", "tion"},
		{"biliti", "ble"}, {"lessli", "less"}, {"entli", "ent"}, {"ation", "ate"}, {"alism", "al"}, {"aliti", "al"}, {"ousli", "ous"},
		{"iviti", "ive"}, {"fulli", "ful"}, {"enci", "ence"}, {"anci", "ance"}, {"abli", "able"}, {"izer", "ize"}, {"ator", "ate"},
		{"alli", "al"}, {"bli", "ble"}, {"ogi", "og"}, {"li", ""}}
	step3 = []rule{{"ational", "ate"}, {"tional", "tion"}, {"alize", "al"}, {"icate", "ic"}, {"iciti", "ic"}, {"ative", ""}, {"ical", "ic"}, {"ness", ""}, {"ful", ""}}
	step4 = []string{"ement", "ance", "ence", "able", "ible", "ment", "ant", "ent", "ism", "ate", "iti", "ous", "ive", "ize", "ion", "al", "er", "ic"}
)

// English returns the stem of a word in small letters. Words with other letters stay as they are.
func English(w string) string {
	for i := range len(w) {
		if w[i] < 'a' || w[i] > 'z' {
			return w
		}
	}
	if len(w) <= 2 {
		return w
	}
	if s, ok := englishWhole[w]; ok {
		return s
	}
	// A "y" that sounds like a consonant is written as "Y" until the end.
	b := []byte(w)
	for i := range b {
		if b[i] == 'y' && (i == 0 || vowel(b[i-1])) {
			b[i] = 'Y'
		}
	}
	w = string(b)
	r1 := after(w, 0)
	for _, p := range []string{"gener", "commun", "arsen", "past", "univers", "later", "emerg", "organ"} {
		if strings.HasPrefix(w, p) {
			r1 = len(p)
		}
	}
	r2 := after(w, r1)

	switch { // plural
	case strings.HasSuffix(w, "sses"):
		w = w[:len(w)-2]
	case strings.HasSuffix(w, "ied"), strings.HasSuffix(w, "ies"):
		if w = w[:len(w)-2]; len(w) == 2 {
			w += "e"
		}
	case strings.HasSuffix(w, "us"), strings.HasSuffix(w, "ss"):
	case strings.HasSuffix(w, "s") && hasVowel(w[:len(w)-2]):
		w = w[:len(w)-1]
	}
	switch w {
	case "inning", "outing", "canning", "herring", "earring", "proceed", "exceed", "succeed":
		return w
	}
	w = past(w, r1)
	if n := len(w); n > 2 && (w[n-1] == 'y' || w[n-1] == 'Y') && !vowel(w[n-2]) {
		w = w[:n-1] + "i"
	}
	for _, r := range step2 {
		if at := len(w) - len(r.from); strings.HasSuffix(w, r.from) {
			if at >= r1 && !(r.from == "ogi" && (at == 0 || w[at-1] != 'l')) && !(r.from == "li" && (at == 0 || !strings.Contains("cdeghkmnrt", w[at-1:at]))) {
				w = w[:at] + r.to
			}
			break
		}
	}
	for _, r := range step3 {
		if at := len(w) - len(r.from); strings.HasSuffix(w, r.from) {
			if at >= r1 && (r.from != "ative" || at >= r2) {
				w = w[:at] + r.to
			}
			break
		}
	}
	for _, end := range step4 {
		if at := len(w) - len(end); strings.HasSuffix(w, end) {
			if at >= r2 && (end != "ion" || at > 0 && (w[at-1] == 's' || w[at-1] == 't')) {
				w = w[:at]
			}
			break
		}
	}
	if n := len(w); n > 0 && w[n-1] == 'e' && (n-1 >= r2 || n-1 >= r1 && !short(w[:n-1])) {
		w = w[:n-1]
	} else if n > 1 && w[n-1] == 'l' && n-1 >= r2 && w[n-2] == 'l' {
		w = w[:n-1]
	}
	return strings.ReplaceAll(w, "Y", "y")
}

// past takes "ed" and "ing" away.
func past(w string, r1 int) string {
	for _, end := range []string{"eedly", "ingly", "edly", "eed", "ing", "ed"} {
		at := len(w) - len(end)
		if !strings.HasSuffix(w, end) {
			continue
		}
		if strings.HasPrefix(end, "eed") {
			if at >= r1 {
				w = w[:at] + "ee"
			}
			return w
		}
		if !hasVowel(w[:at]) {
			return w
		}
		if end == "ing" && at == 2 && w[1] == 'y' { // dying, lying, tying
			return w[:1] + "ie"
		}
		w = w[:at]
		n := len(w)
		switch {
		case strings.HasSuffix(w, "at"), strings.HasSuffix(w, "bl"), strings.HasSuffix(w, "iz"):
			return w + "e"
		case n > 1 && w[n-1] == w[n-2] && strings.IndexByte("bdfgmnprt", w[n-1]) >= 0:
			if n == 3 && strings.IndexByte("aeo", w[0]) >= 0 { // add, egg, off
				return w
			}
			return w[:n-1]
		case n <= r1 && short(w):
			return w + "e"
		}
		return w
	}
	return w
}

// short tells whether a word ends in a short syllable, as in "hop" and "at".
func short(w string) bool {
	n := len(w)
	if n == 2 {
		return vowel(w[0]) && !vowel(w[1])
	}
	return w == "past" || n > 2 && !vowel(w[n-3]) && vowel(w[n-2]) && !vowel(w[n-1]) && strings.IndexByte("wxY", w[n-1]) < 0
}
