package main

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"database/sql/driver"
	"encoding/hex"
	"errors"
	"os"

	duckdb "github.com/marcboeker/go-duckdb/v2"
)

// The mask keyed_hash: a hash that nobody can guess from a list of phone numbers or mail addresses without the
// key of this installation. transform-worker/keyed_hash.py and platform-go/internal/connect/steps give the same
// values. The key stays in this function: a step's own SQL (expression) can call it, but cannot read it.

const keyedHashName = "dcraft_keyed_hash"

var errNoMaskKey = errors.New("the mask keyed_hash needs PERSON_HASH_KEY with at least 32 characters")

// maskKey is derived from the key that keeps erased people out, so that neither hash can be used for the other.
func maskKey() []byte {
	key := os.Getenv("PERSON_HASH_KEY")
	if len(key) < minPersonKeyBytes {
		return nil
	}
	h := hmac.New(sha256.New, []byte(key))
	h.Write([]byte("dcraft column mask v1"))
	return h.Sum(nil)
}

type keyedHash struct {
	key  []byte
	text duckdb.TypeInfo
}

func (k keyedHash) Config() duckdb.ScalarFuncConfig {
	return duckdb.ScalarFuncConfig{InputTypeInfos: []duckdb.TypeInfo{k.text}, ResultTypeInfo: k.text}
}

func (k keyedHash) Executor() duckdb.ScalarFuncExecutor {
	return duckdb.ScalarFuncExecutor{RowExecutor: func(values []driver.Value) (any, error) {
		h := hmac.New(sha256.New, k.key)
		h.Write([]byte(values[0].(string))) // NULL never gets here
		return hex.EncodeToString(h.Sum(nil)), nil
	}}
}

// registerMasks adds the function to the database behind db. Without a key there is none, and StepOps says why.
func registerMasks(db *sql.DB) error {
	key := maskKey()
	if key == nil {
		return nil
	}
	text, err := duckdb.NewTypeInfo(duckdb.TYPE_VARCHAR)
	if err != nil {
		return err
	}
	conn, err := db.Conn(context.Background())
	if err != nil {
		return err
	}
	defer conn.Close()
	return duckdb.RegisterScalarUDF(conn, keyedHashName, keyedHash{key, text})
}
