package instructions

import (
	"strings"
	"unicode"

	"golang.org/x/text/unicode/norm"
)

// plain is a text as a reader takes it: lower case, one space between words, no letters that cannot be
// seen, and look-alike letters replaced. marks lead from a place in it back to the original.
type plain struct {
	text   string
	marks  []mark
	hidden [][2]int // runs of characters whose only use is to hide a message
}

type mark struct{ here, there int }

// at finds the place in the original text.
func (p *plain) at(here int) int {
	lo, hi := 0, len(p.marks)
	for lo < hi {
		if mid := (lo + hi) / 2; p.marks[mid].here <= here {
			lo = mid + 1
		} else {
			hi = mid
		}
	}
	if lo == 0 {
		return 0
	}
	m := p.marks[lo-1]
	return m.there + here - m.here
}

// Letters of other alphabets that look like Latin ones. They count only inside a word that also has
// Latin letters, so Greek and Russian text stays as it is.
var looksLike = map[rune]rune{'а': 'a', 'е': 'e', 'о': 'o', 'р': 'p', 'с': 'c', 'у': 'y', 'х': 'x', 'і': 'i', 'ј': 'j', 'ѕ': 's', 'ԁ': 'd', 'һ': 'h',
	'ո': 'n', 'ο': 'o', 'α': 'a', 'ε': 'e', 'ι': 'i', 'ν': 'v', 'ρ': 'p', 'τ': 't', 'υ': 'u', 'κ': 'k', 'ɡ': 'g', 'ı': 'i', 'м': 'm', 'т': 't', 'к': 'k', 'в': 'b', 'н': 'h'}

func simplify(text string) *plain {
	p := &plain{}
	var out strings.Builder
	out.Grow(len(text))
	put := func(s string, there int) {
		if n := len(p.marks); n == 0 || p.marks[n-1].there+out.Len()-p.marks[n-1].here != there {
			p.marks = append(p.marks, mark{out.Len(), there})
		}
		out.WriteString(s)
	}
	var (
		before     rune
		run, count int // the present run of hidden characters
		space      = true
	)
	end := func(at int) {
		if count >= 4 {
			p.hidden = append(p.hidden, [2]int{run, at})
		}
		count = 0
	}
	latin := false // a Latin letter came just before, in this word
	for i, r := range text {
		if r < 0x80 {
			end(i)
			switch {
			case r == '\n':
				if !space || !strings.HasSuffix(out.String()[max(out.Len()-1, 0):], "\n") {
					put("\n", i)
				}
				space, latin = true, false
			case r <= ' ':
				if !space {
					put(" ", i)
				}
				space, latin = true, false
			default:
				latin = unicode.IsLetter(r)
				if r >= 'A' && r <= 'Z' {
					r += 'a' - 'A'
				}
				put(string(r), i)
				space = false
			}
			before = r
			continue
		}
		switch {
		case r >= 0xE0000 && r <= 0xE007F: // "tags" copy the Latin letters and are never drawn
			if count == 0 && before == 0x1F3F4 { // the flags of England, Scotland and Wales are made with them
				continue
			}
			if count == 0 {
				run = i
			}
			count++
			if r >= 0xE0020 && r < 0xE007F {
				put(strings.ToLower(string(r-0xE0000)), i)
				space = r == 0xE0020
			}
			continue
		case r >= 0xE0100 && r <= 0xE01EF: // one after a Chinese or Japanese sign is normal, a row of them is not
			if count == 0 {
				run = i
			}
			count++
			continue
		}
		end(i)
		before = r
		if unseen(r) {
			continue
		}
		if unicode.IsSpace(r) {
			if !space {
				put(" ", i)
			}
			space, latin = true, false
			continue
		}
		if l, ok := looksLike[unicode.ToLower(r)]; ok && (latin || latinFollows(text[i:])) {
			r, latin = l, true
		} else {
			latin = unicode.Is(unicode.Latin, r)
		}
		put(strings.ToLower(norm.NFKC.String(string(r))), i)
		space = false
	}
	end(len(text))
	p.text = out.String()
	return p
}

func latinFollows(rest string) bool {
	n := 0
	for _, r := range rest {
		if n++; n == 1 {
			continue
		}
		if n > 12 || !unicode.IsLetter(r) {
			return false
		}
		if unicode.Is(unicode.Latin, r) {
			return true
		}
	}
	return false
}

// unseen characters change nothing that a reader sees. Joiners are needed in Hindi, Persian and emoji, so
// they are only left out here and are no finding.
func unseen(r rune) bool {
	return unicode.Is(unicode.Cf, r) || (r >= 0xFE00 && r <= 0xFE0F) || r == 0x115F || r == 0x1160 || r == 0x3164 || r == 0xFFA0
}

// reveal writes hidden letters so that a person can read them.
func reveal(text string) string {
	var out strings.Builder
	open := false
	for _, r := range text {
		if r >= 0xE0020 && r < 0xE007F {
			if !open {
				out.WriteString("[hidden: ")
				open = true
			}
			out.WriteRune(r - 0xE0000)
			continue
		}
		if open {
			out.WriteString("]")
			open = false
		}
		if r == 0x200B || r == 0x2060 || r == 0xFEFF || r >= 0xE0000 && r <= 0xE01EF || r >= 0x202A && r <= 0x202E || r >= 0x2066 && r <= 0x2069 {
			continue // it would only confuse the screen
		}
		out.WriteRune(r)
	}
	if open {
		out.WriteString("]")
	}
	return out.String()
}
