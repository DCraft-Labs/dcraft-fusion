// Package personal recognises personal data by column name and by value.
package personal

import (
	"regexp"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Kinds of personal data.
const (
	Email    = "email"
	Phone    = "phone"
	Aadhaar  = "aadhaar"
	PAN      = "pan"
	Card     = "card" // payment cards
	IBAN     = "iban"
	SSN      = "ssn"  // United States
	NINO     = "nino" // United Kingdom
	Passport = "passport"
	Name     = "name"
	Address  = "address"
	Birth    = "birth_date"
)

type pattern struct {
	kind  string
	re    *regexp.Regexp
	valid func(string) int // how many bytes of the match are right, 0 for none; nil = all
}

// Earlier patterns win when two match the same text. A group marks the part that is personal:
// passport numbers and dates look like anything else, so they count only next to a word that says so.
var patterns = []pattern{
	{Email, regexp.MustCompile(`(?i)[a-z0-9._%+\-]+@[a-z0-9\-]+(?:\.[a-z0-9\-]+)*\.[a-z]{2,}`), nil},
	{Passport, regexp.MustCompile(`P[A-Z<][A-Z]{3}[A-Z]+<[A-Z<]{20,40}(?:\s+[A-Z0-9<]{44})?`), nil}, // the lines a machine reads
	{IBAN, regexp.MustCompile(`(?i)[a-z]{2}[0-9]{2}(?: ?[a-z0-9]{4}){2,7}(?: ?[a-z0-9]{1,3})?`), validIBAN},
	{Card, regexp.MustCompile(`[2-8][0-9]{3}(?:[ \-]?[0-9]{4}){3}(?:[ \-]?[0-9]{3})?|3[0-9]{3}[ \-]?[0-9]{6}[ \-]?[0-9]{4,5}`), validCard},
	{SSN, regexp.MustCompile(`[0-8][0-9]{2}-[0-9]{2}-[0-9]{4}`), validSSN},
	{SSN, regexp.MustCompile(`(?i)\b(?:ssn|social security)(?: (?:no|num|number))?\.?[ :#=]{0,3}([0-8][0-9]{2}[ \-]?[0-9]{2}[ \-]?[0-9]{4})`), validSSN},
	{NINO, regexp.MustCompile(`(?i)[a-ceghj-prstw-z][a-ceghj-nprstw-z] ?[0-9]{2} ?[0-9]{2} ?[0-9]{2} ?[a-d]`), validNINO},
	{Passport, regexp.MustCompile(`(?i)\bpassport(?: (?:no|num|number|id))?\.?(?: is)?[ :#=]{1,3}([a-z]{0,2}[0-9]{6,9})`), nil},
	{Birth, regexp.MustCompile(`(?i)\b(?:dob|d\.o\.b|date of birth|birth ?date|birthday|born)\.?(?: is| on)?[ :=]{1,3}` +
		`([0-9]{4}[\-/.][0-9]{1,2}[\-/.][0-9]{1,2}|[0-9]{1,2}[\-/. ](?:[0-9]{1,2}|[a-z]{3,9})[\-/. ,]{1,2}[0-9]{2,4}|[a-z]{3,9} [0-9]{1,2},? [0-9]{4})`), nil},
	{PAN, regexp.MustCompile(`(?i)[a-z]{3}[abcfghjlpt][a-z][0-9]{4}[a-z]`), nil},
	{Aadhaar, regexp.MustCompile(`[2-9][0-9]{3}[ \-]?[0-9]{4}[ \-]?[0-9]{4}`), validAadhaar},
	// Indian mobile numbers, then numbers written with a country code, then (555) 555-0123.
	{Phone, regexp.MustCompile(`(?:\+?91[ \-]?|0)?[6-9][0-9]{4}[ \-]?[0-9]{5}`), nil},
	{Phone, regexp.MustCompile(`\+[1-9][0-9]{0,2}(?:[ \-.()]{0,2}[0-9]){7,12}`), nil},
	{Phone, regexp.MustCompile(`\([2-9][0-9]{2}\) ?[0-9]{3}[ \-.][0-9]{4}|[2-9][0-9]{2}[\-.][0-9]{3}[\-.][0-9]{4}`), nil},
}

// Span is one piece of personal data inside a text.
type Span struct {
	Start, End int
	Kind       string
}

// Find returns the personal data in text, in order and without overlaps. Names and addresses
// have no fixed form, so Find cannot see them.
func Find(text string) []Span {
	var out []Span
	for _, p := range patterns {
		for at := 0; at < len(text); {
			loc := p.re.FindStringSubmatchIndex(text[at:])
			if loc == nil {
				break
			}
			first := at + loc[0]
			start, end := first, at+loc[1]
			if len(loc) > 2 {
				start, end = at+loc[2], at+loc[3]
			}
			if p.valid != nil {
				end = start + p.valid(text[start:end])
			}
			if start == end || !standsAlone(text, start, end) || insideUUID(text, start, end) {
				_, size := utf8.DecodeRuneInString(text[first:])
				at = first + size
				continue
			}
			if !overlaps(out, start, end) {
				out = append(out, Span{start, end, p.kind})
			}
			at = end
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Start < out[j].Start })
	return out
}

// standsAlone is false when the match is a piece of a longer word or number.
func standsAlone(text string, start, end int) bool {
	before, _ := utf8.DecodeLastRuneInString(text[:start])
	after, _ := utf8.DecodeRuneInString(text[end:])
	return !(start > 0 && wordRune(before)) && !(end < len(text) && wordRune(after))
}

var uuid = regexp.MustCompile(`(?i)[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}`)

// insideUUID: some groups of a UUID have only digits and look like a number of a person.
func insideUUID(text string, start, end int) bool {
	from, to := max(0, start-36), min(len(text), end+36)
	if strings.Count(text[from:to], "-") < 4 {
		return false
	}
	for _, loc := range uuid.FindAllStringIndex(text[from:to], -1) {
		if from+loc[0] <= start && end <= from+loc[1] {
			return true
		}
	}
	return false
}

func wordRune(r rune) bool { return unicode.IsLetter(r) || unicode.IsDigit(r) }

func overlaps(spans []Span, start, end int) bool {
	for _, s := range spans {
		if start < s.End && s.Start < end {
			return true
		}
	}
	return false
}

func validAadhaar(s string) int { return whole(s, verhoeff(digitsOf(s))) }

var verhoeffD = [10][10]byte{
	{0, 1, 2, 3, 4, 5, 6, 7, 8, 9}, {1, 2, 3, 4, 0, 6, 7, 8, 9, 5}, {2, 3, 4, 0, 1, 7, 8, 9, 5, 6},
	{3, 4, 0, 1, 2, 8, 9, 5, 6, 7}, {4, 0, 1, 2, 3, 9, 5, 6, 7, 8}, {5, 9, 8, 7, 6, 0, 4, 3, 2, 1},
	{6, 5, 9, 8, 7, 1, 0, 4, 3, 2}, {7, 6, 5, 9, 8, 2, 1, 0, 4, 3}, {8, 7, 6, 5, 9, 3, 2, 1, 0, 4},
	{9, 8, 7, 6, 5, 4, 3, 2, 1, 0},
}

var verhoeffP = [8][10]byte{
	{0, 1, 2, 3, 4, 5, 6, 7, 8, 9}, {1, 5, 7, 6, 2, 8, 3, 0, 9, 4}, {5, 8, 0, 3, 7, 9, 6, 1, 4, 2},
	{8, 9, 1, 6, 0, 4, 3, 5, 2, 7}, {9, 4, 5, 3, 1, 2, 6, 8, 7, 0}, {4, 2, 8, 6, 5, 7, 3, 9, 0, 1},
	{2, 7, 9, 3, 8, 0, 6, 4, 1, 5}, {7, 0, 4, 6, 9, 1, 3, 2, 5, 8},
}

// verhoeff checks the last digit of an Aadhaar number. One random number in ten passes too.
func verhoeff(digits string) bool {
	var c byte
	for i := range len(digits) {
		c = verhoeffD[c][verhoeffP[i%8][digits[len(digits)-1-i]-'0']]
	}
	return c == 0
}

var (
	nameShape    = regexp.MustCompile(`^(?:\p{Lu}[\p{L}'’.\-]*)(?: \p{Lu}[\p{L}'’.\-]*){1,3}$`)
	addressWords = regexp.MustCompile(`(?i)\b(?:street|st|road|rd|avenue|ave|lane|nagar|colony|sector|block|floor|flat|apartment|apt|plot|cross|marg|layout|phase|district|p\.?o\.? box)\b`)
	postCode     = regexp.MustCompile(`\b[1-9][0-9]{2} ?[0-9]{3}\b|\b[0-9]{5}(?:-[0-9]{4})?\b`)
)

func looksLikeName(s string) bool { return len(s) <= 80 && nameShape.MatchString(s) }

func looksLikeAddress(s string) bool {
	return len(s) >= 12 && addressWords.MatchString(s) &&
		(postCode.MatchString(s) || strings.ContainsAny(s, "0123456789") && strings.Contains(s, ","))
}
