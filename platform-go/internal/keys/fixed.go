package keys

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"strings"
)

// FixedPrefix begins every token of Fixed.
const FixedPrefix = "tk1."

// Fixed replaces values by tokens that can be turned back: the same value gives the same token, so counts, joins and
// comparisons for equality still work. Who sees two tokens knows whether the values are equal. This is not the key of
// one person: a token stays readable until the customer's key is gone.
//
// The nonce is a keyed hash of the value (as in SIV), so no nonce is used for two values. After opening it is checked again.
type Fixed struct {
	name  []byte
	block cipher.Block
}

// NewFixed takes the 32 bytes of the customer's token key: POST /internal/keys/tokens.
func NewFixed(key []byte) (*Fixed, error) {
	if len(key) != keySize {
		return nil, errors.New("the key of the tokens has the wrong length")
	}
	part := func(use string) []byte {
		h := hmac.New(sha256.New, key)
		h.Write([]byte("dcraft token 1 " + use))
		return h.Sum(nil)
	}
	block, err := aes.NewCipher(part("encrypt"))
	return &Fixed{name: part("name"), block: block}, err
}

func (f *Fixed) nonce(text []byte) []byte {
	h := hmac.New(sha256.New, f.name)
	h.Write(text)
	return h.Sum(nil)[:aes.BlockSize]
}

func (f *Fixed) Token(text string) string {
	raw := append(f.nonce([]byte(text)), text...)
	cipher.NewCTR(f.block, raw[:aes.BlockSize]).XORKeyStream(raw[aes.BlockSize:], raw[aes.BlockSize:])
	return FixedPrefix + base64.RawURLEncoding.EncodeToString(raw)
}

func (f *Fixed) Open(token string) (string, error) {
	body, ok := strings.CutPrefix(token, FixedPrefix)
	raw, err := base64.RawURLEncoding.DecodeString(body)
	if !ok || err != nil || len(raw) < aes.BlockSize {
		return "", errors.New("this is not a token")
	}
	text := make([]byte, len(raw)-aes.BlockSize)
	cipher.NewCTR(f.block, raw[:aes.BlockSize]).XORKeyStream(text, raw[aes.BlockSize:])
	if !hmac.Equal(f.nonce(text), raw[:aes.BlockSize]) {
		return "", errors.New("this token was made with another key, or was changed")
	}
	return string(text), nil
}
