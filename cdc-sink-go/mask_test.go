package main

import (
	"context"
	"errors"
	"strings"
	"testing"
)

// The same value in transform-worker/tests/test_keyed_hash.py and platform-go/internal/connect/steps.
const keyedCanary = "a2c9289aa11b8986347bc127ec7163f1c883f49ac94ca035bb4f2148b7bc7743"

func TestKeyedHashMask(t *testing.T) {
	steps, err := ParseSteps(`[{"type": "mask", "column": "phone", "strategy": "keyed_hash"}]`)
	if err != nil {
		t.Fatal(err)
	}
	step := steps[0]
	t.Setenv("PERSON_HASH_KEY", "short")
	if _, _, err := StepOps(step); !errors.Is(err, errNoMaskKey) {
		t.Fatal("a hash with a weak key was accepted", err)
	}
	t.Setenv("PERSON_HASH_KEY", strings.Repeat("k", 32))
	tr, err := NewTransformer()
	if err != nil {
		t.Fatal(err)
	}
	defer tr.Close()
	ops, _, err := StepOps(step)
	if err != nil {
		t.Fatal(err)
	}
	if err := tr.run(context.Background(), "CREATE TABLE got AS SELECT "+ops[0].Expr+" AS h, phone IS NULL AS empty FROM (VALUES ('+15551234567'), (NULL)) v(phone)"); err != nil {
		t.Fatal(err)
	}
	check := "SELECT CASE WHEN count(*) FILTER (h = '" + keyedCanary + "') = 1 AND count(*) FILTER (empty AND h IS NULL) = 1 THEN 1 ELSE error('wrong value') END FROM got"
	if err := tr.run(context.Background(), check); err != nil {
		t.Fatal(err)
	}
}
