package personal

import (
	"fmt"
	"math/rand/v2"
	"strings"
	"testing"
	"time"
)

func kinds(text string) string {
	var out []string
	for _, s := range Find(text) {
		out = append(out, s.Kind+":"+text[s.Start:s.End])
	}
	return strings.Join(out, "|")
}

// Every value here is made up, or published as an example by the body that gives out such numbers.
func TestFind(t *testing.T) {
	for text, want := range map[string]string{
		"pay with 4111 1111 1111 1111 now":             "card:4111 1111 1111 1111",
		"4111-1111-1111-1111":                          "card:4111-1111-1111-1111",
		"4111111111111111 123":                         "card:4111111111111111",
		"378282246310005":                              "card:378282246310005",
		"3782 822463 10005":                            "card:3782 822463 10005",
		"5555555555554444, 6011111111111117":           "card:5555555555554444|card:6011111111111117",
		"30569309025904":                               "card:30569309025904",
		"4111111111111112":                             "", // the check digit is wrong
		"14111111111111111":                            "", // a piece of a longer number
		"0000000000000000":                             "",
		"4444444444444444":                             "",
		"order 1234567890123452":                       "", // no card starts like this
		"DE89 3704 0044 0532 0130 00 please":           "iban:DE89 3704 0044 0532 0130 00",
		"BE68 5390 0754 7034 from Ana":                 "iban:BE68 5390 0754 7034",
		"gb29nwbk60161331926819":                       "iban:gb29nwbk60161331926819",
		"IBAN:FR1420041010050500013M02606.":            "iban:FR1420041010050500013M02606",
		"DE88370400440532013000":                       "", // the check digits are wrong
		"DE89370400440532013000123":                    "",
		"219-09-9999":                                  "ssn:219-09-9999",
		"SSN: 219099999":                               "ssn:219099999",
		"219099999":                                    "", // could be anything
		"000-12-3456 666-12-3456 900-12-3456":          "",
		"123-00-4567 123-45-0000 111-11-1111":          "",
		"5219-09-9999":                                 "",
		"QQ 12 34 56 C":                                "", // the official example is not a valid number
		"AB123456C and jk 12 34 56 d":                  "nino:AB123456C|nino:jk 12 34 56 d",
		"GB123456A TN123456B AB123456E":                "",
		"Passport No. K1234567 expires":                "passport:K1234567",
		"passport number is 123456789":                 "passport:123456789",
		"passport control 2024":                        "",
		"K1234567":                                     "",
		"P<UTOERIKSSON<<ANNA<MARIA<<<<<<<<<<<<<<<<<<<": "passport:P<UTOERIKSSON<<ANNA<MARIA<<<<<<<<<<<<<<<<<<<",
		"DOB: 1990-04-12":                              "birth_date:1990-04-12",
		"born on 12 April 1990 in Pune":                "birth_date:12 April 1990",
		"Date of birth 12/04/1990":                     "birth_date:12/04/1990",
		"born April 12, 1990":                          "birth_date:April 12, 1990",
		"born in 1990, shipped 2024-01-02":             "",
		"created 1990-04-12":                           "",
		"ana.b@example.com and ABCPE1234F":             "email:ana.b@example.com|pan:ABCPE1234F",
		"2024-01-02T10:11:12Z 192.168.10.20 v1.2.3.4":  "",
		"550e8400-e29b-41d4-a716-446655440000":         "",
		"\xff\xfe4111111111111111\xff":                 "card:4111111111111111",
		"é4111111111111111":                            "",
	} {
		if got := kinds(text); got != want {
			t.Errorf("%q: %q, want %q", text, got, want)
		}
	}
}

func TestByName(t *testing.T) {
	for column, want := range map[string]string{
		"card_number": Card, "CreditCardNo": Card, "cc_num": Card, "card_type": "", "pan": PAN, "pan_card": PAN, "discard_number": "",
		"iban": IBAN, "customerIban": IBAN, "ssn": SSN, "social_security_number": SSN, "session": "", "assn_id": "",
		"nino": NINO, "nino_2": NINO, "passport_no": Passport, "passport": Passport, "passport_country": "",
		"dob": Birth, "dateOfBirth": Birth, "birth_year": Birth, "born_on": Birth, "airborn_only": "", "account_no": "",
	} {
		if got, _ := ByName(column); got != want {
			t.Errorf("%s: %q, want %q", column, got, want)
		}
	}
}

func column(name string, n int, value func(r *rand.Rand) string) Guess {
	r := rand.New(rand.NewPCG(7, 7))
	c := Column{Name: name}
	for range n {
		c.Add(value(r))
	}
	return c.Guess(true)
}

func withCheckDigit(r *rand.Rand) string {
	d := fmt.Sprintf("4%014d", r.Int64N(1e14))
	for i := range 10 {
		if luhn(d + fmt.Sprint(i)) {
			return d + fmt.Sprint(i)
		}
	}
	return ""
}

func TestColumnsOfOrdinaryNumbersAreNotPersonal(t *testing.T) {
	day := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for name, value := range map[string]func(r *rand.Rand) string{
		"16 digits":        func(r *rand.Rand) string { return fmt.Sprintf("%016d", r.Int64N(1e16)) },
		"16 digits from 4": func(r *rand.Rand) string { return fmt.Sprintf("4%015d", r.Int64N(1e15)) },
		"9 digits":         func(r *rand.Rand) string { return fmt.Sprintf("%09d", r.Int64N(1e9)) },
		"19 digits":        func(r *rand.Rand) string { return fmt.Sprint(1e18 + r.Int64N(8e18)) },
		"milliseconds":     func(r *rand.Rand) string { return fmt.Sprint(day.UnixMilli() + r.Int64N(1e10)) },
		"microseconds":     func(r *rand.Rand) string { return fmt.Sprint(day.UnixMicro() + r.Int64N(1e13)) },
		"timestamps":       func(r *rand.Rand) string { return day.Add(time.Duration(r.Int64N(1e16))).Format(time.RFC3339Nano) },
		"dates":            func(r *rand.Rand) string { return day.AddDate(0, 0, -r.IntN(20000)).Format("2006-01-02") },
		"uuids": func(r *rand.Rand) string {
			return fmt.Sprintf("%08x-%04x-%04x-%04x-%012x", r.Uint32(), r.IntN(65536), r.IntN(65536), r.IntN(65536), r.Int64N(1<<48))
		},
		"product codes": func(r *rand.Rand) string {
			return fmt.Sprintf("%c%c-%06d", 'A'+r.IntN(26), 'A'+r.IntN(26), r.IntN(1e6))
		},
		"letter and 7 digits": func(r *rand.Rand) string { return fmt.Sprintf("%c%07d", 'A'+r.IntN(26), r.IntN(1e7)) },
		"amounts":             func(r *rand.Rand) string { return fmt.Sprintf("%.2f", r.Float64()*1e6) },
		"hashes":              func(r *rand.Rand) string { return fmt.Sprintf("%016x%016x", r.Uint64(), r.Uint64()) },
	} {
		if g := column("value", 5000, value); g.Tag != "none" {
			t.Errorf("%s: %+v", name, g)
		}
	}
	if g := column("value", 500, withCheckDigit); g.Tag != "personal" || g.Kind != Card {
		t.Errorf("cards: %+v", g)
	}
	few := column("note", 5000, func(r *rand.Rand) string {
		if r.IntN(500) == 0 {
			return "customer paid with " + withCheckDigit(r) + " today"
		}
		return "nothing to say"
	})
	if few.Tag != "personal" || few.Kind != Card {
		t.Errorf("a few cards in a text: %+v", few)
	}
}

func FuzzFind(f *testing.F) {
	f.Add("DE89 3704 0044 0532 0130 00 4111 1111 1111 1111 é\xff")
	f.Fuzz(func(t *testing.T, text string) {
		last := 0
		for _, s := range Find(text) {
			if s.Start < last || s.End <= s.Start || s.End > len(text) {
				t.Fatalf("%q: %+v", text, s)
			}
			last = s.End
		}
	})
}
