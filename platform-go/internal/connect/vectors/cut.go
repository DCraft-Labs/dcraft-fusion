package vectors

import (
	"strings"
	"unicode"
)

// Cut splits text into pieces of at most size characters. Two neighbours share about lap
// characters. The same text always gives the same pieces. A cut is made at the end of a
// paragraph, a sentence or a word if there is one in the last part of a piece.
func Cut(text string, size, lap int) []string {
	text = strings.ReplaceAll(strings.ReplaceAll(text, "\r\n", "\n"), "\x00", "")
	r := []rune(strings.TrimSpace(text))
	var out []string
	for from := 0; from < len(r); {
		to := min(from+size, len(r))
		if to < len(r) {
			to = goodEnd(r, from+size-size/4, to)
		}
		if p := strings.TrimSpace(string(r[from:to])); p != "" {
			out = append(out, p)
		}
		if to == len(r) {
			break
		}
		next := max(to-lap, from+1)
		for i := next; i < to; i++ { // begin at a word
			if unicode.IsSpace(r[i]) {
				next = i + 1
				break
			}
		}
		from = next
	}
	return out
}

// goodEnd returns the best place to stop between least and most.
func goodEnd(r []rune, least, most int) int {
	sentence, word := 0, 0
	for i := most; i > least; i-- {
		switch before := r[i-1]; {
		case before == '\n' && i >= 2 && r[i-2] == '\n':
			return i
		case sentence == 0 && (before == '\n' || strings.ContainsRune("。！？", before) ||
			unicode.IsSpace(before) && i >= 2 && strings.ContainsRune(".!?", r[i-2])):
			sentence = i
		case word == 0 && unicode.IsSpace(before):
			word = i
		}
	}
	if sentence > 0 {
		return sentence
	}
	if word > 0 {
		return word
	}
	return most
}
