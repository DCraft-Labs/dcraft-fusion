package cost

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"
)

// shapeOf writes a query without comments, and with every literal replaced by "?", because
// literals can be personal data. Lists of literals become one "?", so queries that differ
// only in their values share one shape and one fingerprint.
func shapeOf(tokens []token) (shape, fingerprint string) {
	var b strings.Builder
	var last token
	put := func(t token, s string) {
		if b.Len() > 0 && spaced(last, t) {
			b.WriteByte(' ')
		}
		b.WriteString(s)
		last = t
	}
	for i := 0; i < len(tokens); i++ {
		t := tokens[i]
		switch t.kind {
		case text, number, param:
			put(t, "?")
			for i+2 < len(tokens) && tokens[i+1].is(",") && isValue(tokens[i+2]) {
				i += 2
			}
		case quoted:
			put(t, `"`+strings.ReplaceAll(t.text, `"`, `""`)+`"`)
		default:
			put(t, t.text)
		}
	}
	shape = strings.TrimRight(b.String(), "; ")
	sum := sha256.Sum256([]byte(shape))
	return shape, hex.EncodeToString(sum[:])
}

func isValue(t token) bool { return t.kind == text || t.kind == number || t.kind == param }

func spaced(a, b token) bool {
	return !a.is("(", ".", "::", "[") && !b.is(")", ",", ".", "::", "[", "]", ";") &&
		!(b.is("(") && a.kind == word && !reserved[a.text])
}

// exactPrint is the same for two queries only when their literals are the same too.
func exactPrint(tokens []token) string {
	h := sha256.New()
	for _, t := range tokens {
		if !t.is(";") {
			h.Write([]byte(t.text))
			h.Write([]byte{0, byte(t.kind)})
		}
	}
	return hex.EncodeToString(h.Sum(nil))
}
