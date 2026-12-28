package personal

import (
	"regexp"
	"strings"
	"unicode"
)

type nameRule struct {
	kind       string
	confidence float64
	re         *regexp.Regexp
}

// Matched against the column name in snake_case, where "_" separates words.
var nameRules = []nameRule{
	{Email, 0.95, regexp.MustCompile(`(^|_)(e_?mail|email_?(id|address)?)(_|$)`)},
	{Aadhaar, 0.95, regexp.MustCompile(`(^|_)(aadhaa?r|adhaa?r|uidai)(_|$)`)},
	{PAN, 0.9, regexp.MustCompile(`(^|_)pan(_?(no|num|number|card|id))?$|(^|_)pan_`)},
	{Phone, 0.9, regexp.MustCompile(`(^|_)(phone|mobile|msisdn|cell_?phone|telephone|whatsapp|contact_?(no|num|number))(_|$)|(^|_)(phone|mobile|tel)(no|num|number)?$`)},
	{Card, 0.95, regexp.MustCompile(`(^|_)(credit_?|debit_?|payment_?)?(card|cc)_?(no|num|number|pan)(_|$)|(^|_)(ccn|primary_account_number)(_|$)`)},
	{IBAN, 0.95, regexp.MustCompile(`(^|_)iban(_|$)`)},
	{SSN, 0.95, regexp.MustCompile(`(^|_)(ssn|social_?security(_?(no|num|number))?)(_|$)`)},
	{NINO, 0.95, regexp.MustCompile(`(^|_)(nino|national_?insurance(_?(no|num|number))?)(_|$)`)},
	{Passport, 0.9, regexp.MustCompile(`(^|_)passport(_?(no|num|number|id))?$`)},
	{Birth, 0.9, regexp.MustCompile(`(^|_)(dob|birth_?(date|day|year)|(date|year)_of_birth|born_on)(_|$)`)},
	{Name, 0.9, regexp.MustCompile(`(^|_)(first|last|middle|full|given|family|father|mother|spouse|nominee|maiden|customer|cust|employee|emp|person|patient|holder|cardholder|contact|beneficiary)_?name(_|$)|(^|_)surname(_|$)`)},
	{Name, 0.45, regexp.MustCompile(`^(user_?)?name$`)}, // could be a product or a login
	{Address, 0.9, regexp.MustCompile(`(^|_)(home|billing|shipping|delivery|postal|residential|permanent|street|mailing)_?addr(ess)?(_|$)|(^|_)address_?(line)?_?[0-9]$|^addr(ess)?$`)},
	{Address, 0.6, regexp.MustCompile(`(^|_)(street|house_?no|pin_?code|zip_?code|postal_?code)(_|$)`)},
}

// ByName guesses what a column holds from its name. confidence is 0 when the name says nothing.
func ByName(column string) (kind string, confidence float64) {
	name := snake(column)
	for _, r := range nameRules {
		if r.confidence > confidence && r.re.MatchString(name) {
			kind, confidence = r.kind, r.confidence
		}
	}
	if kind == Address && strings.Contains(name, "ip_addr") {
		return "", 0
	}
	return kind, confidence
}

func snake(s string) string {
	var b strings.Builder
	prev := '_'
	for _, r := range s {
		switch {
		case !unicode.IsLetter(r) && !unicode.IsDigit(r):
			r = '_'
		case unicode.IsUpper(r):
			if unicode.IsLower(prev) || unicode.IsDigit(prev) {
				b.WriteByte('_')
			}
		}
		prev = r
		b.WriteRune(unicode.ToLower(r))
	}
	return strings.Trim(b.String(), "_")
}

// Column counts what a sample of one column looks like. It keeps no values.
type Column struct {
	Name   string
	Nested []string // names of the fields inside it, for structs
	Values int
	hits   map[string]int // values that contain this kind
	whole  map[string]int // values that are only this kind
}

const maxValue = 64 << 10 // longer values are checked only up to here

// AddPlain counts a value whose type cannot hold personal text, such as a date or an amount.
func (c *Column) AddPlain() { c.Values++ }

// Add looks at one value and forgets it.
func (c *Column) Add(value string) {
	value = strings.TrimSpace(value)
	if value == "" {
		return
	}
	if c.hits == nil {
		c.hits, c.whole = map[string]int{}, map[string]int{}
	}
	c.Values++
	if len(value) > maxValue {
		value = value[:maxValue]
	}
	seen := map[string]bool{}
	for _, s := range Find(value) {
		if !seen[s.Kind] {
			seen[s.Kind] = true
			c.hits[s.Kind]++
		}
		if s.Start == 0 && s.End == len(value) {
			c.whole[s.Kind]++
		}
	}
	if len(seen) > 0 {
		return
	}
	if looksLikeAddress(value) {
		c.hits[Address]++
	} else if looksLikeName(value) {
		c.hits[Name]++
	}
}

// Guess is what a scan thinks of one column.
type Guess struct {
	Column     string  `json:"column"`
	Tag        string  `json:"tag"` // personal, none, or empty when a person has to decide
	Kind       string  `json:"kind,omitempty"`
	Confidence float64 `json:"confidence"`
	Values     int     `json:"values"`
	Hits       int     `json:"hits"`
}

const (
	sure       = 0.5 // from here on we suggest "personal"
	suspicious = 0.15
	enough     = 200 // values needed before "nothing found" means much
)

// Guess joins what the name and the values say. complete means every row was read, so a few
// values are enough to say that nothing was found.
func (c *Column) Guess(complete bool) Guess {
	kind, score := ByName(c.Name)
	for _, n := range c.Nested {
		if k, s := ByName(n); s > score {
			kind, score = k, s
		}
	}
	g := Guess{Column: strings.ToLower(c.Name), Values: c.Values}
	best := 0.0
	for k, n := range c.hits {
		s := valueScore(k, n, c.whole[k], c.Values)
		if s > best || (s == best && k < g.Kind) {
			best, g.Kind, g.Hits = s, k, n
		}
	}
	if score > best || g.Kind == "" {
		g.Kind, g.Hits = kind, c.hits[kind]
	}
	g.Confidence = round(1 - (1-score)*(1-best))
	switch {
	case g.Confidence >= sure:
		g.Tag = "personal"
	case g.Confidence >= suspicious || c.Values == 0 || (c.Values < enough && !complete):
		// Not enough to say either way: the column stays unchecked, and unchecked is not safe.
	default:
		g.Tag, g.Kind, g.Hits = "none", "", 0
		g.Confidence = round(1 - g.Confidence)
	}
	return g
}

// valueScore weighs hits by how often ordinary data looks the same by chance.
func valueScore(kind string, hits, whole, values int) float64 {
	if values == 0 || hits == 0 {
		return 0
	}
	share, full := float64(hits)/float64(values), float64(whole)/float64(values)
	switch kind {
	case Email, PAN, IBAN, SSN, NINO, Passport, Birth: // hardly ever a coincidence: a few inside free text already count
		return min(0.6+share*0.39, 0.99)
	case Aadhaar, Card: // up to 10 in 100 random numbers of this length pass
		if full < 0.2 && share == full {
			return share
		}
		return min(0.55+share*0.44, 0.99)
	case Phone: // about 40 in 100 random 10-digit numbers look like one
		if full > 0 && full < 0.6 {
			return full * 0.5
		}
		return min(0.5+share*0.45, 0.95)
	case Address:
		return min(share, 0.9)
	case Name: // two capitalised words can also be a city or a product
		return min(share*0.45, 0.45)
	}
	return 0
}

func round(f float64) float64 { return float64(int(f*100+0.5)) / 100 }
