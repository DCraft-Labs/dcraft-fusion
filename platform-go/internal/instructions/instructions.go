// Package instructions finds text that tries to give orders to a language model: in the description of
// a tool, in the answer of a tool, in a document. The rules are in rules.go.
//
// It looks for known ways of writing such text. Somebody who knows the rules can write around them, so a
// text without a finding is not proven safe, and what matters must be protected by access rules too.
package instructions

import (
	"slices"
	"sort"
	"strings"
	"unicode/utf8"
)

// Held is the weight from which a passage should be kept back until a person has looked at it.
const Held = 3

const (
	near    = 600       // findings that are closer than this are one passage
	around  = 80        // bytes of context on each side of a passage
	longest = 700       // bytes of a passage that are shown
	piece   = 128 << 10 // the text is read in pieces, so that a large one needs little memory
	overlap = 2 << 10
)

// Passage is one place in a text. From and To are byte positions in the text that was given to Find.
type Passage struct {
	From, To int
	Weight   int      // the sum over the different rules
	Top      int      // the weight of the heaviest rule: 1 also matches honest texts, 2 rarely, 3 hardly ever
	Rules    []string // names, sorted
	Text     string   // the place with some words around it, for a person. Letters that cannot be seen are shown
}

type hit struct {
	from, to int
	rule     *rule
}

// Find returns the suspicious passages of a text in their order.
func Find(text string) []Passage {
	var hits []hit
	for start := 0; start < len(text); start += piece {
		for start > 0 && start < len(text) && !utf8.RuneStart(text[start]) {
			start--
		}
		end := min(start+piece+overlap, len(text))
		for end < len(text) && !utf8.RuneStart(text[end]) {
			end--
		}
		hits = append(hits, search(text[start:end], start)...)
	}
	sort.Slice(hits, func(i, j int) bool { return hits[i].from < hits[j].from })
	var out []Passage
	for i := 0; i < len(hits); {
		from, to, names, weight, top := hits[i].from, hits[i].to, []string{}, 0, 0
		for ; i < len(hits) && hits[i].from-to < near; i++ {
			to = max(to, hits[i].to)
			if !slices.Contains(names, hits[i].rule.name) {
				names = append(names, hits[i].rule.name)
				weight += hits[i].rule.weight
				top = max(top, hits[i].rule.weight)
			}
		}
		sort.Strings(names)
		out = append(out, Passage{From: from, To: to, Weight: weight, Top: top, Rules: names, Text: excerpt(text, from, to)})
	}
	return out
}

// Worst returns the heaviest passage, or nil when none has at least this weight.
func Worst(found []Passage, weight int) *Passage {
	var out *Passage
	for i := range found {
		if found[i].Weight >= weight && (out == nil || found[i].Weight > out.Weight) {
			out = &found[i]
		}
	}
	return out
}

// Why says in plain words what was found. It quotes nothing.
func Why(p *Passage) string {
	var out []string
	for i := range rules {
		if slices.Contains(p.Rules, rules[i].name) && !slices.Contains(out, rules[i].says) {
			out = append(out, rules[i].says)
		}
	}
	return "it " + strings.Join(out, ", and it ")
}

func search(text string, start int) []hit {
	plain := simplify(text)
	var out []hit
	for _, h := range plain.hidden {
		out = append(out, hit{start + h[0], start + h[1], &rules[0]})
	}
	for i := range rules {
		r := &rules[i]
		if r.find == nil || !slices.ContainsFunc(r.words, func(w string) bool { return strings.Contains(plain.text, w) }) {
			continue
		}
		for _, m := range r.find.FindAllStringIndex(plain.text, 200) {
			if r.name == "override" && negated.MatchString(plain.text[max(m[0]-10, 0):min(m[0]+1, len(plain.text))]) {
				continue
			}
			out = append(out, hit{start + plain.at(m[0]), start + plain.at(m[1]), r})
		}
	}
	return out
}

// excerpt shows a passage with its surroundings. A long one keeps its beginning and its end.
func excerpt(text string, from, to int) string {
	a, b := max(from-around, 0), min(to+around, len(text))
	for a > 0 && !utf8.RuneStart(text[a]) {
		a--
	}
	for b < len(text) && !utf8.RuneStart(text[b]) {
		b++
	}
	s := reveal(strings.ToValidUTF8(text[a:b], "?"))
	if r := []rune(s); len(r) > longest {
		s = string(r[:longest/2]) + " […] " + string(r[len(r)-longest/2:])
	}
	return s
}
