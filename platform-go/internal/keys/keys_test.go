package keys

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"os"
	"strings"
	"testing"
	"time"
)

var write = flag.Bool("write", false, "write testdata/sealed.json")

type example struct {
	ID     string `json:"id"`
	Key    []byte `json:"key"`
	Text   string `json:"text"`
	Sealed string `json:"sealed"`
	Hash   string `json:"hash"`
	Token  string `json:"token"`
}

func TestTheFormatIsTheSameInGoAndPython(t *testing.T) {
	if *write {
		var out []example
		for i, text := range []string{"", "anna@example.test", "Zoë 日本", strings.Repeat("long ", 60)} {
			id, key := sha256.Sum256([]byte{byte(i)}), sha256.Sum256([]byte{byte(i), 1})
			k, _ := NewKey(id[:16], key[:])
			f, _ := NewFixed(key[:])
			raw := append(append(make([]byte, 0, 64), id[:16]...), key[:12]...)
			out = append(out, example{hex.EncodeToString(id[:16]), key[:], text, k.seal(raw, text), HashWith(key[:], text), f.Token(text)})
		}
		raw, _ := json.MarshalIndent(out, "", " ")
		_ = os.MkdirAll("testdata", 0o755)
		if err := os.WriteFile("testdata/sealed.json", append(raw, '\n'), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	raw, err := os.ReadFile("testdata/sealed.json")
	if err != nil {
		t.Fatal(err)
	}
	var all []example
	if err := json.Unmarshal(raw, &all); err != nil || len(all) < 4 {
		t.Fatal(err, len(all))
	}
	for _, e := range all {
		id, _ := hex.DecodeString(e.ID)
		k, err := NewKey(id, e.Key)
		if err != nil {
			t.Fatal(err)
		}
		if got, err := k.Open(e.Sealed); err != nil || got != e.Text {
			t.Errorf("Open: %q %v", got, err)
		}
		if got, ok := ID(e.Sealed); !ok || got != e.ID {
			t.Errorf("ID: %q %v", got, ok)
		}
		if again := k.Seal(e.Text); again == e.Sealed || again == k.Seal(e.Text) {
			t.Error("the same value gave the same sealed text twice")
		} else if got, err := k.Open(again); err != nil || got != e.Text {
			t.Errorf("Open(Seal): %q %v", got, err)
		}
		if got := HashWith(e.Key, e.Text); got != e.Hash {
			t.Errorf("Hash: %s", got)
		}
		f, _ := NewFixed(e.Key)
		if got := f.Token(e.Text); got != e.Token {
			t.Errorf("Token: %s", got)
		}
		if got, err := f.Open(e.Token); err != nil || got != e.Text {
			t.Errorf("Open(Token): %q %v", got, err)
		}
	}
}

func TestAChangedOrForeignValueIsRefused(t *testing.T) {
	a, _ := NewKey(bytes.Repeat([]byte{1}, 16), bytes.Repeat([]byte{1}, 32))
	b, _ := NewKey(bytes.Repeat([]byte{2}, 16), bytes.Repeat([]byte{2}, 32))
	sealed := a.Seal("canary")
	if _, err := b.Open(sealed); !errors.Is(err, ErrNoKey) {
		t.Error(err)
	}
	at := len(sealed) - 5
	other := byte('A')
	if sealed[at] == other {
		other = 'B'
	}
	if _, err := a.Open(sealed[:at] + string(other) + sealed[at+1:]); err == nil {
		t.Error("a changed value was opened")
	}
	for _, plain := range []string{"", "anna", "dk1.", "dk1.%%%", "dk1.AAAA"} {
		if _, ok := ID(plain); ok {
			t.Errorf("%q counts as sealed", plain)
		}
	}
	f, _ := NewFixed(bytes.Repeat([]byte{3}, 32))
	g, _ := NewFixed(bytes.Repeat([]byte{4}, 32))
	if _, err := g.Open(f.Token("canary")); err == nil {
		t.Error("a token of another key was opened")
	}
}

func TestKeysAreAskedForOncePerBatch(t *testing.T) {
	var asked [][]string
	valid := 60
	k := New(func(_ context.Context, people []string) (*Answer, error) {
		asked = append(asked, people)
		out := &Answer{ValidFor: valid, HashKey: bytes.Repeat([]byte{9}, 32)}
		for _, p := range people {
			id := sha256.Sum256([]byte(p))
			out.Keys = append(out.Keys, struct {
				ID  string `json:"id"`
				Key []byte `json:"key"`
			}{hex.EncodeToString(id[:16]), id[:]})
		}
		return out, nil
	})
	if _, err := k.Hash("x"); err == nil {
		t.Error("a hash without its key")
	}
	got, err := k.For(context.Background(), []string{"a", "b", "a", Nobody})
	if err != nil || len(got) != 4 || got[0] != got[2] || got[0].id == got[1].id {
		t.Fatal(got, err)
	}
	if len(asked) != 1 || len(asked[0]) != 3 {
		t.Fatalf("asked %v", asked)
	}
	if _, err := k.For(context.Background(), []string{"b", "c"}); err != nil || len(asked) != 2 || len(asked[1]) != 1 {
		t.Fatalf("asked %v, %v", asked, err)
	}
	if h, err := k.Hash("x"); err != nil || len(h) != 64 {
		t.Error(h, err)
	}
	for p, h := range k.now {
		h.until = time.Now().Add(-time.Second)
		k.now[p] = h
	}
	if _, err := k.For(context.Background(), []string{"b"}); err != nil || len(asked) != 3 {
		t.Errorf("an old key was used: %v %v", asked, err)
	}
	many := make([]string, 12_000)
	for i := range many {
		many[i] = hex.EncodeToString([]byte{byte(i), byte(i >> 8)})
	}
	if _, err := k.For(context.Background(), many); err != nil || len(asked) != 6 {
		t.Errorf("%d questions, %v", len(asked), err)
	}
}

func TestWithoutKeysNothingIsSealed(t *testing.T) {
	down := New(func(context.Context, []string) (*Answer, error) { return nil, errors.New("withdrawn") })
	if _, err := down.For(context.Background(), []string{"a"}); err == nil || !strings.Contains(err.Error(), "withdrawn") {
		t.Error(err)
	}
	short := New(func(context.Context, []string) (*Answer, error) {
		return &Answer{ValidFor: 1, HashKey: make([]byte, 32)}, nil
	})
	if _, err := short.For(context.Background(), []string{"a"}); err == nil {
		t.Error("an answer without keys was used")
	}
}

func TestBothCopiesAreTheSame(t *testing.T) {
	found := 0
	for _, dir := range []string{"../../../cdc-sink-go/keys/", "../../platform-go/internal/keys/"} {
		for _, name := range []string{"keys.go", "fixed.go", "keys_test.go", "testdata/sealed.json"} {
			theirs, err := os.ReadFile(dir + name)
			if err != nil {
				continue // only one of the two is the other one
			}
			found++
			if mine, _ := os.ReadFile(name); !bytes.Equal(mine, theirs) {
				t.Errorf("%s%s is not the same", dir, name)
			}
		}
	}
	if found != 0 && found != 4 {
		t.Errorf("only %d files of the other copy are there", found)
	}
}

func BenchmarkSeal(b *testing.B) {
	k, _ := NewKey(make([]byte, 16), make([]byte, 32))
	for b.Loop() {
		k.Seal("anna.example@mail.test")
	}
}

func BenchmarkNewKey(b *testing.B) {
	for b.Loop() {
		_, _ = NewKey(make([]byte, 16), make([]byte, 32))
	}
}
