// Package keys stores the values of a person encrypted with a key of that person. When the key is destroyed,
// every copy and every backup of these values can no longer be read.
//
// The control plane makes and keeps the keys. A writer asks for the keys of the people of one batch (Keys.For),
// replaces each value (Key.Seal) and writes a keyed hash beside those that must stay usable in joins (Keys.Hash).
//
// This folder is the same in platform-go/internal/keys and cdc-sink-go/keys; a test compares them. The format is
// also in control-plane/app/services/keys/sealed.py. testdata/sealed.json is read by all three.
package keys

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"
)

const (
	// Prefix begins every sealed value: dk1.<base64url without padding of key ID, nonce, encrypted text and tag>.
	Prefix = "dk1."

	idSize, nonceSize, keySize = 16, 12, 32
	about                      = "dcraft person value 1"
)

// Nobody stands for the person of a row without one. Its values are sealed as well, with a key of the customer.
const Nobody = "0000000000000000000000000000000000000000000000000000000000000000"

// ErrNoKey says that the key of a sealed value is not there. It was destroyed, or belongs to somebody else.
var ErrNoKey = errors.New("the key of this value does not exist any more")

// Plan tells what is sealed in one table. The names are those of the stored table, after its transform steps.
type Plan struct {
	Person  string   `json:"person"`  // whose key: the person key of the table rule
	Columns []string `json:"columns"` // stored sealed, as text
	Hashed  []string `json:"hashed"`  // those of Columns that also get a column HashColumn(name)
}

// HashColumn is the name of the column with the keyed hash of another one.
func HashColumn(name string) string { return name + "_hash" }

// Key is the key of one person.
type Key struct {
	id   [idSize]byte
	aead cipher.AEAD
}

// NewKey makes a key from its ID and its 32 bytes.
func NewKey(id, secret []byte) (*Key, error) {
	if len(id) != idSize || len(secret) != keySize {
		return nil, errors.New("a key of a person has the wrong length")
	}
	block, err := aes.NewCipher(secret)
	if err != nil {
		return nil, err
	}
	k := &Key{}
	copy(k.id[:], id)
	k.aead, err = cipher.NewGCM(block)
	return k, err
}

// Seal encrypts one value. The same value gives another text each time.
func (k *Key) Seal(text string) string {
	raw := make([]byte, idSize+nonceSize, idSize+nonceSize+len(text)+k.aead.Overhead())
	copy(raw, k.id[:])
	_, _ = rand.Read(raw[idSize:]) // it never fails
	return k.seal(raw, text)
}

func (k *Key) seal(raw []byte, text string) string {
	raw = k.aead.Seal(raw, raw[idSize:idSize+nonceSize], []byte(text), []byte(about))
	return Prefix + base64.RawURLEncoding.EncodeToString(raw)
}

// Open decrypts a value that this key sealed.
func (k *Key) Open(sealed string) (string, error) {
	id, rest, err := split(sealed)
	if err != nil {
		return "", err
	}
	if id != k.id {
		return "", ErrNoKey
	}
	text, err := k.aead.Open(nil, rest[:nonceSize], rest[nonceSize:], []byte(about))
	if err != nil {
		return "", errors.New("this value was changed after it was sealed")
	}
	return string(text), nil
}

// ID tells which key a stored value needs, as 32 hexadecimal digits. ok is false for a value that is not sealed.
func ID(stored string) (id string, ok bool) {
	raw, _, err := split(stored)
	return hex.EncodeToString(raw[:]), err == nil
}

func split(sealed string) (id [idSize]byte, rest []byte, err error) {
	body, ok := strings.CutPrefix(sealed, Prefix)
	if !ok {
		return id, nil, errors.New("this value is not sealed")
	}
	raw, err := base64.RawURLEncoding.DecodeString(body)
	if err != nil || len(raw) < idSize+nonceSize+16 {
		return id, nil, errors.New("this value is not sealed")
	}
	copy(id[:], raw)
	return id, raw[idSize:], nil
}

// Answer is what the control plane sends for the people of a batch, in the order of the question.
type Answer struct {
	ValidFor int    `json:"valid_for_seconds"`
	HashKey  []byte `json:"hash_key"`
	Keys     []struct {
		ID  string `json:"id"`
		Key []byte `json:"key"`
	} `json:"keys"`
}

// Asker sends one question: POST /internal/keys/people. An error stops the batch; its text may be shown to people.
type Asker func(ctx context.Context, people []string) (*Answer, error)

const (
	atOnce = 5000    // people in one question
	most   = 100_000 // keys in one half of the memory
)

type held struct {
	id, secret []byte
	until      time.Time
}

// Keys keeps the keys of the people of one connection for a short time. It is safe for several goroutines.
type Keys struct {
	ask Asker

	mu       sync.Mutex
	now, old map[string]held // when now is full it becomes old, and old is forgotten
	hash     []byte
	until    time.Time // of hash
}

func New(ask Asker) *Keys { return &Keys{ask: ask, now: map[string]held{}} }

// For returns the key of each person. people are their keyed hashes, as in the do-not-load list, or Nobody; one that
// occurs often is looked up once. Call it once per batch: it asks the control plane only for those it does not hold.
func (k *Keys) For(ctx context.Context, people []string) ([]*Key, error) {
	made := make(map[string]*Key, len(people))
	var missing []string
	at := time.Now()
	k.mu.Lock()
	if at.After(k.until) { // also loads the key of the hashes
		missing, made[Nobody] = append(missing, Nobody), nil
	}
	for _, p := range people {
		if _, seen := made[p]; seen {
			continue
		}
		made[p] = nil
		h, ok := k.now[p]
		if !ok {
			h, ok = k.old[p]
		}
		if !ok || at.After(h.until) {
			missing = append(missing, p)
			continue
		}
		key, err := NewKey(h.id, h.secret)
		if err != nil {
			k.mu.Unlock()
			return nil, err
		}
		made[p] = key
	}
	k.mu.Unlock()
	for len(missing) > 0 {
		part := missing[:min(atOnce, len(missing))]
		missing = missing[len(part):]
		if err := k.load(ctx, part, made); err != nil {
			return nil, err
		}
	}
	out := make([]*Key, len(people))
	for i, p := range people {
		out[i] = made[p]
	}
	return out, nil
}

func (k *Keys) load(ctx context.Context, people []string, made map[string]*Key) error {
	asked := time.Now()
	got, err := k.ask(ctx, people)
	if err != nil {
		return fmt.Errorf("the keys of the people in this batch are not available: %w", err)
	}
	if len(got.Keys) != len(people) || len(got.HashKey) != keySize || got.ValidFor <= 0 {
		return errors.New("the control plane sent keys that are not complete")
	}
	until := asked.Add(time.Duration(got.ValidFor) * time.Second)
	k.mu.Lock()
	defer k.mu.Unlock()
	k.hash, k.until = got.HashKey, until
	for i, p := range people {
		id, err := hex.DecodeString(got.Keys[i].ID)
		if err != nil {
			return errors.New("the control plane sent a key without a valid ID")
		}
		if made[p], err = NewKey(id, got.Keys[i].Key); err != nil {
			return err
		}
		if len(k.now) >= most {
			k.old, k.now = k.now, map[string]held{}
		}
		k.now[p] = held{id, got.Keys[i].Key, until}
	}
	return nil
}

// Hash is what the column HashColumn(name) holds for a value: the same value gives the same text in every table of the
// customer. personHash is the value's keyed hash as in the do-not-load list (connect.PersonHash of its first spelling),
// so that a person can be found by it after their value is forgotten. For must have worked before.
func (k *Keys) Hash(personHash string) (string, error) {
	k.mu.Lock()
	key := k.hash
	k.mu.Unlock()
	if key == nil {
		return "", errors.New("the key of the hashes is not loaded")
	}
	return HashWith(key, personHash), nil
}

// HashWith is Hash with a key at hand.
func HashWith(key []byte, personHash string) string {
	h := hmac.New(sha256.New, key)
	h.Write([]byte(personHash))
	return hex.EncodeToString(h.Sum(nil))
}
