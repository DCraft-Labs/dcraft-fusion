package appkit

import (
	"bytes"
	"compress/gzip"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"slices"
	"strings"

	"github.com/RoaringBitmap/roaring/v2/roaring64"

	"dcraft/platform/internal/connect"
)

// Limits of what is stored with a source's position, which is written after every poll.
const (
	maxKeys     = 300_000
	maxKeyBytes = 24 << 20
)

// KeySet is a set of texts, each with a short note, that is stored compressed.
type KeySet struct{ m map[string]string }

func (s *KeySet) Has(k string) bool   { _, ok := s.m[k]; return ok }
func (s *KeySet) Get(k string) string { return s.m[k] }
func (s *KeySet) Len() int            { return len(s.m) }
func (s *KeySet) Remove(k string)     { delete(s.m, k) }
func (s *KeySet) Add(k string) error  { return s.Set(k, "") }

func (s *KeySet) Set(k, note string) error {
	if s.m == nil {
		s.m = map[string]string{}
	}
	if !s.Has(k) && len(s.m) >= maxKeys {
		return connect.Fatal(errors.New("there are more than 300,000 keys to remember, which this source needs to notice deletes. Split it into several sources"))
	}
	s.m[k] = note
	return nil
}

func (s *KeySet) All() []string {
	out := make([]string, 0, len(s.m))
	for k := range s.m {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}

// Some returns up to n keys, in no order.
func (s *KeySet) Some(n int) []string {
	out := make([]string, 0, min(n, len(s.m)))
	for k := range s.m {
		if len(out) == n {
			break
		}
		out = append(out, k)
	}
	return out
}

func (s KeySet) MarshalJSON() ([]byte, error) {
	raw, err := json.Marshal(s.m) // sorted by key, which compresses well
	if err != nil {
		return nil, err
	}
	var b bytes.Buffer
	z := gzip.NewWriter(&b)
	_, _ = z.Write(raw)
	if err := z.Close(); err != nil {
		return nil, err
	}
	return json.Marshal(base64.StdEncoding.EncodeToString(b.Bytes()))
}

func (s *KeySet) UnmarshalJSON(raw []byte) error {
	var text string
	if err := json.Unmarshal(raw, &text); err != nil {
		return err
	}
	z, err := gzip.NewReader(base64.NewDecoder(base64.StdEncoding, strings.NewReader(text)))
	if err != nil {
		return err
	}
	return json.NewDecoder(io.LimitReader(z, 256<<20)).Decode(&s.m)
}

// IDSet is a set of numbers. A million neighbours take little more than a hundred kilobytes.
type IDSet struct{ b *roaring64.Bitmap }

func (s *IDSet) bits() *roaring64.Bitmap {
	if s.b == nil {
		s.b = roaring64.New()
	}
	return s.b
}

func (s *IDSet) Add(id uint64)      { s.bits().Add(id) }
func (s *IDSet) Remove(id uint64)   { s.bits().Remove(id) }
func (s *IDSet) Has(id uint64) bool { return s.bits().Contains(id) }
func (s *IDSet) Len() uint64        { return s.bits().GetCardinality() }

// Clone returns a copy, to compare with later.
func (s *IDSet) Clone() IDSet { return IDSet{s.bits().Clone()} }

// Without lists the numbers that are not in other.
func (s *IDSet) Without(other *IDSet) []uint64 {
	return roaring64.AndNot(s.bits(), other.bits()).ToArray()
}

func (s *IDSet) All() []uint64 { return s.bits().ToArray() }

// TooLarge returns an error once the set no longer fits beside the position.
func (s *IDSet) TooLarge(what string) error {
	if s.bits().GetSerializedSizeInBytes() > maxKeyBytes {
		return connect.Fatal(errors.New("there are too many " + what + " to remember, which this source needs to notice deletes. Choose fewer projects"))
	}
	return nil
}

func (s IDSet) MarshalJSON() ([]byte, error) {
	b := s.bits()
	b.RunOptimize()
	raw, err := b.ToBytes()
	if err != nil {
		return nil, err
	}
	return json.Marshal(raw)
}

func (s *IDSet) UnmarshalJSON(raw []byte) error {
	var data []byte
	if err := json.Unmarshal(raw, &data); err != nil {
		return err
	}
	s.b = roaring64.New()
	return s.b.UnmarshalBinary(data)
}
