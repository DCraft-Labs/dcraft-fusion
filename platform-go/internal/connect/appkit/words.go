package appkit

import (
	"errors"
	"strings"
)

// Words splits a list that a person typed: by commas, spaces or lines.
func Words(s string) []string {
	return strings.FieldsFunc(s, func(r rune) bool { return r == ',' || r == ';' || r == ' ' || r == '\n' || r == '\t' || r == '\r' })
}

// Between keeps a number inside its limits.
func Between(n, low, high int) int { return max(low, min(n, high)) }

// Calm turns a panic into an error. The base catches panics only in its own goroutine, so every
// other one needs this, or a single odd answer would stop all connectors.
func Calm(work func() error) func() error {
	return func() (err error) {
		defer func() {
			if recover() != nil { // its text could hold content
				err = errors.New("the connector failed on an answer it did not expect")
			}
		}()
		return work()
	}
}
