package steps

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"sync/atomic"
)

var errNoMaskKey = errors.New("the mask keyed_hash needs PERSON_HASH_KEY with at least 32 characters")

// keyedHash is the mask keyed_hash, with the same values as cdc-sink-go/mask.go and transform-worker/keyed_hash.py.
// Without a key it is nil.
func keyedHash() func(string) string {
	mac := func(key []byte, text string) []byte {
		h := hmac.New(sha256.New, key)
		h.Write([]byte(text))
		return h.Sum(nil)
	}
	master := os.Getenv("PERSON_HASH_KEY")
	if len(master) < 32 {
		return nil
	}
	key := mac([]byte(master), "dcraft column mask v1")
	return func(s string) string { return hex.EncodeToString(mac(key, s)) }
}

var errNoTokenKey = errors.New("the key for the tokens is missing")

// tokens makes the values of the mask token. The key is the customer's and comes after Compile, see connect/tokens.go.
type tokens struct {
	with atomic.Pointer[func(string) string]
}

func (t *tokens) make(text string) string { return (*t.with.Load())(text) }

// NeedsTokens tells whether a step replaces values by tokens. Then UseTokens must come before Run.
func (p *Plan) NeedsTokens() bool { return p.tokens != nil }

// UseTokens sets what makes a token of a value.
func (p *Plan) UseTokens(token func(string) string) {
	if p.tokens != nil {
		p.tokens.with.Store(&token)
	}
}
