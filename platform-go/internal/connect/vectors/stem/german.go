package stem

import (
	"slices"
	"strings"
)

func germanVowel(r rune) bool { return strings.ContainsRune("aeiouyäöü", r) }

// ends tells whether w ends in one of these, and returns where the longest one begins.
func ends(w []rune, list ...string) (at int, which string) {
	at = -1
	for _, e := range list {
		if n := len(w) - len([]rune(e)); n >= 0 && string(w[n:]) == e && (at < 0 || n < at) {
			at, which = n, e
		}
	}
	return at, which
}

func before(w []rune, at int, letters string) bool {
	return at > 0 && strings.ContainsRune(letters, w[at-1])
}

// German returns the stem of a word in small letters. "ä" and "ae", "ß" and "ss" become the same.
func German(word string) string {
	w := []rune(strings.ReplaceAll(word, "ß", "ss"))
	// "u" and "y" between vowels are consonants, written as capitals until the end.
	for i := 1; i+1 < len(w); i++ {
		if germanVowel(w[i-1]) && germanVowel(w[i+1]) {
			switch w[i] {
			case 'u':
				w[i] = 'U'
			case 'y':
				w[i] = 'Y'
			}
		}
	}
	for i := 0; i+1 < len(w); i++ {
		if w[i] == 'q' && w[i+1] == 'u' {
			i++
			continue
		}
		if at := strings.IndexRune("aou", w[i]); at >= 0 && w[i+1] == 'e' {
			w[i] = []rune("äöü")[at]
			w = slices.Delete(w, i+1, i+2)
		}
	}
	region := func(from int) int {
		for i := from + 1; i < len(w); i++ {
			if germanVowel(w[i-1]) && !germanVowel(w[i]) {
				return i + 1
			}
		}
		return len(w)
	}
	r1 := region(0)
	r2 := region(r1)
	r1 = max(r1, 3)

	if at, e := ends(w, "ern", "em", "er", "erinnen", "erin", "lns", "ln", "e", "en", "es", "s"); at >= r1 {
		switch e {
		case "erinnen", "erin":
			w = w[:at+2]
		case "lns", "ln":
			w = w[:at+1]
		case "s":
			if before(w, at, "bdfghklmnrt") {
				w = w[:at]
			}
		case "em":
			if n, _ := ends(w[:at], "syst"); n < 0 {
				w = w[:at]
			}
		default:
			w = w[:at]
			if n, _ := ends(w, "niss"); n >= 0 && e[0] == 'e' && e != "er" && e != "ern" {
				w = w[:len(w)-1]
			}
		}
	}
	if at, e := ends(w, "en", "er", "est", "st"); at >= r1 && (e != "st" || at >= 4 && before(w, at, "bdfghklmnt")) {
		w = w[:at]
	}
	if at, e := ends(w, "end", "ung", "ig", "ik", "isch", "lich", "heit", "keit"); at >= r2 {
		switch e {
		case "end", "ung":
			w = w[:at]
			if n, _ := ends(w, "ig"); n >= r2 && !before(w, n, "e") {
				w = w[:n]
			}
		case "ig", "ik", "isch":
			if !before(w, at, "e") {
				w = w[:at]
			}
		case "lich", "heit":
			w = w[:at]
			if n, _ := ends(w, "er", "en"); n >= r1 {
				w = w[:n]
			}
		case "keit":
			w = w[:at]
			if n, _ := ends(w, "lich", "ig"); n >= r2 {
				w = w[:n]
			}
		}
	}
	return strings.NewReplacer("U", "u", "Y", "y", "ä", "a", "ö", "o", "ü", "u").Replace(string(w))
}
