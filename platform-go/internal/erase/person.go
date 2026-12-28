package erase

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"

	"dcraft/platform/internal/person"
	"dcraft/platform/internal/worker"
	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/arrow-go/v18/arrow/extensions"
)

const minKeyBytes = 32

// ErrNoKey means people cannot be recognised on this machine.
var ErrNoKey = fmt.Errorf("PERSON_HASH_KEY is not set, or is shorter than %d bytes", minKeyBytes)

// HashKey reads the key shared with the control plane and the sink.
func HashKey() ([]byte, error) {
	key := []byte(os.Getenv("PERSON_HASH_KEY"))
	if len(key) < minKeyBytes {
		return nil, ErrNoKey
	}
	return key, nil
}

// Normalize is the text a person is recognised by: see the package person.
func Normalize(value string) string { return person.Normal(value) }

// Hash is HMAC-SHA256 (hex) of the normalized value, as contract/README.md section 3 says.
func Hash(key []byte, value string) string { return hashOf(key, Normalize(value)) }

func hashOf(key []byte, text string) string {
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(text))
	return hex.EncodeToString(mac.Sum(nil))
}

// NumberText writes a number so that 7, 7.0 and 7e0 are the same person.
func NumberText(tok string) string { return person.Number(tok)[0] }

// matcher returns a test for one column: which person does row i hold? -1 is nobody.
func matcher(col arrow.Array, who *people) (func(i int) int, error) {
	f := who.finder()
	var test func(i int) int
	switch a := col.(type) {
	case *array.Dictionary:
		values, err := matcher(a.Dictionary(), who)
		if err != nil {
			return nil, err
		}
		hit := make([]int, a.Dictionary().Len())
		for i := range hit {
			hit[i] = values(i)
		}
		test = func(i int) int { return hit[a.GetValueIndex(i)] }
	case *extensions.UUIDArray:
		test = func(i int) int { return f.find(person.Text(a.Value(i).String())) }
	case array.ExtensionArray:
		return matcher(a.Storage(), who)
	case array.StringLike:
		test = func(i int) int { return f.find(person.Text(a.Value(i))) }
	case *array.FixedSizeBinary:
		test = func(i int) int { return f.find(person.Bytes(a.Value(i))) }
	case *array.Binary:
		test = func(i int) int { return f.find(person.Bytes(a.Value(i))) }
	case *array.LargeBinary:
		test = func(i int) int { return f.find(person.Bytes(a.Value(i))) }
	case *array.Int8, *array.Int16, *array.Int32, *array.Int64, *array.Uint8, *array.Uint16, *array.Uint32, *array.Uint64,
		*array.Decimal32, *array.Decimal64, *array.Decimal128, *array.Decimal256, *array.Float32, *array.Float64:
		if err := who.checkNumbers(); err != nil {
			return nil, err
		}
		test = func(i int) int { return f.find(person.Number(a.ValueStr(i))) }
	case *array.Null:
		test = func(int) int { return nobody }
	default:
		return nil, worker.Permanent(fmt.Errorf("a person cannot be recognised in a column of type %s", col.DataType()))
	}
	return func(i int) int {
		if col.IsNull(i) {
			return nobody
		}
		return test(i)
	}, nil
}

// errNumber has examples in it, but never the person's own ID.
var errNumber = errors.New("the column holds numbers, and the person was asked for as a number with zeros or an exponent that mean nothing, " +
	"such as 7.0 or 007. Cancel this request and ask for the plain number, such as 7")

// checkNumbers refuses a person who was asked for as 7.0 where the column holds numbers. The rows of 7 would be
// erased, but the lists keep only a hash of "7.0", so 7 would come back with the next load.
func (p *people) checkNumbers() error {
	for _, o := range p.all {
		if n, ok := person.PlainNumber(o.value); ok && n != o.value {
			return worker.Permanent(errNumber)
		}
	}
	return nil
}
