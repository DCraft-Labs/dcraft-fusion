package steps

import (
	"errors"
	"strings"
	"testing"
)

func TestKeyedHashMask(t *testing.T) {
	const step = `{"type":"mask","column":"mail","strategy":"keyed_hash","output_column":"o"}`
	t.Setenv("PERSON_HASH_KEY", "short")
	if _, err := compile(t, step); !errors.Is(err, errNoMaskKey) {
		t.Fatal("a hash with a weak key was accepted", err)
	}
	t.Setenv("PERSON_HASH_KEY", strings.Repeat("k", 32))
	if _, err := compile(t, step); err != nil {
		t.Fatal(err)
	}
	// The same value in cdc-sink-go/mask_test.go and transform-worker/tests/test_keyed_hash.py.
	if got := keyedHash()("+15551234567"); got != "a2c9289aa11b8986347bc127ec7163f1c883f49ac94ca035bb4f2148b7bc7743" {
		t.Fatal(got)
	}
}
