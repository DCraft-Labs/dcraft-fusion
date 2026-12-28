package erase

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"

	"dcraft/platform/internal/contract"
	"dcraft/platform/internal/cp"
	"dcraft/platform/internal/person"
	"dcraft/platform/internal/worker"
)

const (
	nobody   = -1
	keyCheck = "key check" // the control plane hashes this text, so that a different key is noticed
)

// one is a person and the request that is about them. The value is empty when the request is closed:
// then only the hash is left.
type one struct {
	requestID string
	value     string // normalized
	hash      string
}

// people are who a job is about: one person, those of several requests that share a rewrite, or
// everyone who was ever erased from a table. It has no String method on purpose: never print it.
type people struct {
	all           []one
	column        string
	mayRemoveRefs bool
	maybeMissing  bool // no row with this column may have been written yet

	key    []byte
	texts  map[string]int
	hashes map[string]int // only of people whose value is not known

	mu  sync.Mutex
	met map[string]bool // values found by their hash, so that they can be kept out of error messages
}

func newPeople(key []byte, column string, all []one) *people {
	p := &people{all: all, column: column, key: key, texts: map[string]int{}, hashes: map[string]int{}, met: map[string]bool{}}
	for i, o := range all {
		if o.value == "" {
			p.hashes[o.hash] = i
			continue
		}
		p.texts[o.value] = i
	}
	return p
}

// fetchPeople asks the control plane, which leaves out everybody a legal hold protects.
func fetchPeople(ctx context.Context, c *cp.Client, job *contract.Job) (*people, error) {
	key, err := HashKey()
	if err != nil {
		return nil, worker.Permanent(err)
	}
	var in struct {
		People []struct {
			RequestID string `json:"erasure_request_id"`
			Person    string `json:"person"`
			Hash      string `json:"person_hash"`
		} `json:"people"`
		KeyCheck      string `json:"key_check"`
		Column        string `json:"person_key"`
		MayRemoveRefs bool   `json:"may_remove_refs"`
		MaybeMissing  bool   `json:"column_may_be_missing"`
	}
	code, err := c.Do(ctx, http.MethodGet, fmt.Sprintf("/privacy/jobs/%s/person?attempt=%d", job.ID, job.Attempt), nil, nil, &in)
	if err != nil {
		switch code {
		case http.StatusForbidden, http.StatusConflict, http.StatusGone, http.StatusLocked:
			err = worker.Permanent(err)
		}
		return nil, err
	}
	differs := worker.Permanent(errors.New("PERSON_HASH_KEY differs between this service and the control plane"))
	if !hmac.Equal([]byte(Hash(key, keyCheck)), []byte(in.KeyCheck)) {
		return nil, differs
	}
	all := make([]one, len(in.People))
	for i, o := range in.People {
		all[i] = one{requestID: o.RequestID, value: Normalize(o.Person), hash: o.Hash}
		if o.Hash == "" || o.RequestID == "" {
			return nil, worker.Permanent(errors.New("the job names a person without a hash or a request"))
		}
		// A request from before all spellings were known has the hash of another one.
		if o.Person != "" && !slices.ContainsFunc(person.Text(o.Person), func(text string) bool { return hmac.Equal([]byte(hashOf(key, text)), []byte(o.Hash)) }) {
			return nil, differs
		}
	}
	if len(all) == 0 || in.Column == "" {
		return nil, worker.Permanent(errors.New("the request names no person or no person column"))
	}
	p := newPeople(key, in.Column, all)
	p.mayRemoveRefs, p.maybeMissing = in.MayRemoveRefs, in.MaybeMissing
	return p, nil
}

// same tells whether the job is still about exactly these people.
func (p *people) same(q *people) bool {
	return p.column == q.column && p.mayRemoveRefs == q.mayRemoveRefs &&
		slices.EqualFunc(p.all, q.all, func(a, b one) bool { return a.requestID == b.requestID && a.hash == b.hash })
}

// requests lists every request once, with the rows counted for its people.
func (p *people) requests(rows map[int]int64) map[string]int64 {
	out := map[string]int64{}
	for i, o := range p.all {
		out[o.requestID] += rows[i]
	}
	return out
}

// finder looks people up. It is for one goroutine.
type finder struct {
	*people
	mac hash.Hash
	sum []byte
	hex [2 * sha256.Size]byte
}

func (p *people) finder() *finder {
	f := &finder{people: p}
	if len(p.hashes) > 0 {
		f.mac = hmac.New(sha256.New, p.key)
	}
	return f
}

// find returns the person that one of the spellings of a value stands for, or nobody.
func (f *finder) find(spellings []string) int {
	for _, text := range spellings {
		if i, ok := f.texts[text]; ok {
			return i
		}
		if i := f.byHash(text); i != nobody {
			f.mu.Lock()
			for _, v := range spellings {
				f.met[v] = true
			}
			f.mu.Unlock()
			return i
		}
	}
	return nobody
}

func (f *finder) byHash(text string) int {
	if f.mac == nil {
		return nobody
	}
	f.mac.Reset()
	f.mac.Write([]byte(text))
	f.sum = f.mac.Sum(f.sum[:0])
	hex.Encode(f.hex[:], f.sum)
	if i, ok := f.hashes[string(f.hex[:])]; ok {
		return i
	}
	return nobody
}

// startsWith tells whether text can be the shortened value of one of the people. Of people known only
// by their hash this cannot be told.
func (p *people) startsWith(text string) bool {
	if len(text) < 8 {
		return false
	}
	return slices.ContainsFunc(p.all, func(o one) bool {
		return o.value != "" && slices.ContainsFunc(person.Written(o.value), func(v string) bool { return strings.HasPrefix(v, text) })
	})
}

// values are all that is known of what these people are called.
func (p *people) values() []string {
	var out []string
	for _, o := range p.all {
		if o.value != "" {
			out = append(out, person.Written(o.value)...)
		}
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	for v := range p.met {
		out = append(out, v)
	}
	return out
}

// hidden keeps the original error for errors.Is and errors.As, but not its text.
type hidden struct {
	text  string
	cause error
}

func (h hidden) Error() string { return h.text }
func (h hidden) Unwrap() error { return h.cause }

// hide removes the people from an error message. Catalog and storage errors may quote values.
func (p *people) hide(err error) error {
	if err == nil || p == nil || errors.Is(err, errNumber) {
		return err
	}
	text := err.Error()
	for _, value := range p.values() {
		if len(value) < 4 { // too short to replace safely: "7" is part of many other words
			return hidden{"failed; the details are left out because they could name the person", err}
		}
		for _, v := range []string{value, url.QueryEscape(value), url.PathEscape(value), strconv.Quote(value)} {
			text = regexp.MustCompile(`(?i)`+regexp.QuoteMeta(v)).ReplaceAllString(text, "[person]")
		}
	}
	return hidden{text, err}
}

func (p *people) in(text string) bool {
	text = strings.ToLower(text)
	return slices.ContainsFunc(p.values(), func(v string) bool { return strings.Contains(text, v) })
}
