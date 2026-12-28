package vectors

import (
	"cmp"
	"hash/fnv"
	"slices"
	"strings"
	"unicode"

	"dcraft/platform/internal/connect/vectors/stem"
)

// Languages are the ones whose word forms are brought together. The words of a collection are
// kept in the forms of all its languages, because one document can use both.
var Languages = []string{"german", "english"}

var stems = map[string]func(string) string{"german": stem.German, "english": stem.English}

// small are words that nearly every text has. They say nothing about what is looked for.
var small = map[string]map[string]bool{
	"german": set(`aber als am an auch auf aus bei bin bis bist da damit dann das dass dem den der des die dies diese diesem diesen dieser dieses
		doch dort du durch ein eine einem einen einer eines er es für hat hatte habe haben hier ich ihr ihre ihrem ihren ihrer im in ist ja
		kann kein keine können man mein meine mit muss nach nicht noch nur ob oder ohne sein seine sich sie sind so soll über um und uns unser unsere
		unter vom von vor war waren warum was weil welche welcher welches wenn wer werden wie wir wird wo wurde zu zum zur`),
	"english": set(`a about after all also am an and any are as at be been before but by can could did do does for from had has have he her here
		him his how i if in into is it its me my no not of on or our she should so some such than that the their them then there these they this
		those to too us was we were what when where which who whom why will with would you your`),
}

func set(words string) map[string]bool {
	out := map[string]bool{}
	for _, w := range strings.Fields(words) {
		out[w] = true
	}
	return out
}

func isSmall(word string, forms []string) bool {
	return slices.ContainsFunc(forms, func(l string) bool { return small[l][word] })
}

// WordsOf cuts a text into the words of a word index: letters and digits, in small letters.
func WordsOf(text string) []string {
	return strings.FieldsFunc(strings.ToLower(text), func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) })
}

// asked takes the small words out of a question, for stores that would find a text by them. The
// rest stays as it was written. A question of only small words is left whole.
func asked(question string, forms []string) string {
	if len(forms) == 0 {
		return question
	}
	left := slices.DeleteFunc(strings.Fields(question), func(w string) bool {
		words := WordsOf(w)
		return !slices.ContainsFunc(words, func(w string) bool { return !isSmall(w, forms) })
	})
	if len(left) == 0 {
		return question
	}
	return strings.Join(left, " ")
}

// Sparse is a text as numbers of words and how much each of them counts.
type Sparse struct {
	Indices []uint32  `json:"indices"`
	Values  []float32 `json:"values"`
}

// Weigh is the part of BM25 that one text decides, for stores that keep words as numbers. How
// rare a word is must come from the store. With forms, a word counts as it is written and once
// more in the form of each language, so the exact word is worth more than another form of it.
func Weigh(text string, forms []string, most int) Sparse {
	const k, b, usual = 1.2, 0.75, 200 // words in a usual piece
	words := WordsOf(text)
	count := numbers(words, forms)
	list := make([]uint32, 0, len(count))
	for n := range count {
		list = append(list, n)
	}
	if most > 0 && len(list) > most { // the words that the text uses most
		slices.SortFunc(list, func(a, b uint32) int { return cmp.Or(cmp.Compare(count[b], count[a]), cmp.Compare(a, b)) })
		list = list[:most]
	}
	slices.Sort(list)
	out := Sparse{Indices: list, Values: make([]float32, len(list))}
	for i, n := range list {
		f := count[n]
		out.Values[i] = float32(f * (k + 1) / (f + k*(1-b+b*float64(len(words))/usual)))
	}
	return out
}

// Asks is Weigh for a question, in which every word counts once.
func Asks(question string, forms []string) Sparse {
	out := Weigh(question, forms, 0)
	for i := range out.Values {
		out.Values[i] = 1
	}
	return out
}

func numbers(words, forms []string) map[uint32]float64 {
	count := map[uint32]float64{}
	for _, w := range words {
		if isSmall(w, forms) {
			continue
		}
		count[number(w)]++
		for _, l := range forms {
			count[number(l+":"+stems[l](w))]++
		}
	}
	return count
}

// number is part of what is stored: never change it.
func number(word string) uint32 {
	h := fnv.New32a()
	_, _ = h.Write([]byte(word))
	return h.Sum32()
}
