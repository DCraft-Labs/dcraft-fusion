package main

// The mask token: each value is replaced by a token made with a key of the customer (package keys). The same value
// gives the same token, so joins, counts and comparisons for equality work on the stored column; sums, ranges and
// search inside a text do not. Some people may turn a token back in the console.

import (
	"context"
	"crypto/rand"
	"database/sql/driver"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"sync"
	"time"

	duckdb "github.com/marcboeker/go-duckdb/v2"

	"cdcsink/keys"
)

const tokenName = "dcraft_token"

// tokenKey asks the control plane for the customer's key and forgets it after the time that the answer names, so
// that a customer who withdraws their key stops the writing of new tokens.
type tokenKey struct {
	ask func(ctx context.Context) (key []byte, valid time.Duration, err error)

	mu    sync.Mutex
	fixed *keys.Fixed
	until time.Time
}

func newTokenKey(cp *controlPlane, conn string) *tokenKey {
	return &tokenKey{ask: func(ctx context.Context) ([]byte, time.Duration, error) {
		var out struct {
			ValidFor int    `json:"valid_for_seconds"`
			Key      string `json:"key"`
		}
		if _, err := cp.do(ctx, http.MethodPost, "/access/tokens/key", map[string]any{"connection_id": conn}, &out); err != nil {
			return nil, 0, err
		}
		key, err := base64.StdEncoding.DecodeString(out.Key)
		return key, time.Duration(out.ValidFor) * time.Second, err
	}}
}

// exampleTokens is for a preview: tokens of the right form that are not those of the customer.
func exampleTokens() *tokenKey {
	return &tokenKey{ask: func(context.Context) ([]byte, time.Duration, error) {
		key := make([]byte, 32)
		_, _ = rand.Read(key) // it never fails
		return key, time.Hour, nil
	}}
}

func (t *tokenKey) get(ctx context.Context) (*keys.Fixed, error) {
	if t == nil {
		return nil, errors.New("a column is stored as tokens, but there is no control plane to give the key")
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.fixed != nil && time.Now().Before(t.until) {
		return t.fixed, nil
	}
	asked := time.Now()
	key, valid, err := t.ask(ctx)
	if err == nil {
		var fixed *keys.Fixed
		if fixed, err = keys.NewFixed(key); err == nil {
			t.fixed, t.until = fixed, asked.Add(valid)
			return fixed, nil
		}
	}
	t.fixed = nil
	return nil, fmt.Errorf("nothing is written, because the key for the tokens is missing: %w", err)
}

type tokenFunc struct {
	fixed *keys.Fixed
	text  duckdb.TypeInfo
}

func (f tokenFunc) Config() duckdb.ScalarFuncConfig {
	return duckdb.ScalarFuncConfig{InputTypeInfos: []duckdb.TypeInfo{f.text}, ResultTypeInfo: f.text}
}

func (f tokenFunc) Executor() duckdb.ScalarFuncExecutor {
	return duckdb.ScalarFuncExecutor{RowExecutor: func(values []driver.Value) (any, error) {
		return f.fixed.Token(values[0].(string)), nil // NULL never gets here
	}}
}

// use adds the function when one of the steps needs it. An error means that nothing may be written now, not that a
// row is wrong. The key stays in the function, and an expression of a person may not call it.
func (t *tokenKey) use(ctx context.Context, tr *Transformer, steps []Step) error {
	if !slices.ContainsFunc(steps, func(s Step) bool { return s.Type == "mask" && s.str("strategy", "") == "token" }) {
		return nil
	}
	fixed, err := t.get(ctx)
	if err != nil {
		return err
	}
	text, err := duckdb.NewTypeInfo(duckdb.TYPE_VARCHAR)
	if err != nil {
		return err
	}
	conn, err := tr.db.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	return duckdb.RegisterScalarUDF(conn, tokenName, tokenFunc{fixed, text})
}
