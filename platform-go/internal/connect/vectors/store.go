package vectors

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"

	"dcraft/platform/internal/connect"
)

// Fields that every store keeps with a piece, next to the columns of the row. A search for a
// person must filter on both FieldReaders and FieldLimited: one entry of each has to match.
const (
	FieldDoc     = "_cdc_doc"        // the document
	FieldNo      = "_cdc_no"         // which piece of it, from 0
	FieldText    = "_cdc_text"       // the text of the piece
	FieldReaders = "_cdc_readers"    // who may see it
	FieldLimited = "_cdc_limited_to" // and who else they must be; "anyone" when there is no such condition
	FieldVector  = "_cdc_embedding"
	FieldFind    = "_cdc_find" // on records only: hashes of the row's values
	FieldBody    = "_cdc_body" // on records only
)

// Place is where one table lives in a store: its pieces, and one small record per document.
type Place struct {
	Schema, Table string
	Columns       []connect.Column // kept with each piece
	Filter        []string         // the columns of these that searches filter by
	Dims          int
	Metric        string
	RecordsOnly   bool // a table with rights has no pieces
}

// Name is the table's full name, and the name of its records.
func (p *Place) Name() string {
	if p.Schema == "" {
		return p.Table
	}
	return p.Schema + "." + p.Table
}

// RecordsOf turns the name of a place into the name of its records.
func RecordsOf(name string) string { return name + "__cdc" }

// Piece is one piece of a document.
type Piece struct {
	Doc    string
	No     int
	Text   string
	Vector []float32
	Meta   []any // lines up with Place.Columns
	Access Access
}

// Patch changes what is kept next to the text of all pieces of a document.
type Patch struct {
	Doc    string
	Pieces int
	Meta   []any // nil leaves the columns as they are
	Access Access
}

// Record is what the store keeps about one document. Body belongs to this package.
type Record struct {
	ID   string // a UUID
	Find []string
	Body string
}

// Store keeps pieces and records. All of its writes can arrive twice, and must be visible to
// the next call when they return. It wraps ErrContent only when it refused the values.
type Store interface {
	Check(ctx context.Context) error
	// Create makes the place, or adds what it does not have yet. It refuses a place that was
	// made for other dimensions or another distance.
	Create(ctx context.Context, p *Place) error
	Records(ctx context.Context, p *Place, ids []string) ([]Record, error)
	PutRecords(ctx context.Context, p *Place, recs []Record) error
	DropRecords(ctx context.Context, p *Place, ids []string) error
	// Search returns records with one of these hashes; all records when find is nil. next is
	// empty after the last page.
	Search(ctx context.Context, p *Place, find []string, from string) (recs []Record, next string, err error)
	Put(ctx context.Context, p *Place, pieces []Piece) error
	Patch(ctx context.Context, p *Place, patches []Patch) error
	// Drop removes the pieces from..to-1 of a document.
	Drop(ctx context.Context, p *Place, drops []Drop) error
	// Left counts the pieces of these documents that a search still finds.
	Left(ctx context.Context, p *Place, docs []string) (int64, error)
	// Empty removes all pieces and records.
	Empty(ctx context.Context, p *Place) error
	// Remove takes the place away as a whole. It is no error when it is not there.
	Remove(ctx context.Context, p *Place) error
	// Ready makes the store ready for reading, without making anything in it.
	Ready(ctx context.Context) error
	// Words tells whether Find can look for words in this place.
	Words(ctx context.Context, p *Place) (bool, error)
	// Find returns the best pieces, best first. Rights and conditions are part of the store's own
	// query, so the limit counts only pieces that may be seen.
	Find(ctx context.Context, p *Place, q Query) ([]Hit, error)
	// Column reads this column of the first piece of every document. A value may come twice.
	Column(ctx context.Context, p *Place, c connect.Column, each func(value any) error) error
	// Purge takes removed data out of the files, as far as the store can be told to.
	Purge(ctx context.Context, p *Place) error
	Close() error
}

// ErrContent marks a write that the store refused because of what is in it.
var ErrContent = errors.New("the store refused the content")

type Drop struct {
	Doc      string
	From, To int
}

var space = uuid.MustParse("6f3a1c52-0f0e-4c8e-9a55-2d9f6b1c7e10") // never change it: all ids depend on it

func id(parts ...string) string {
	raw, _ := json.Marshal(parts)
	return uuid.NewHash(sha256.New(), space, raw, 8).String()
}

// docID is the same for a document in its own table and in the table with its rights.
func docID(schema, table string, key []string) string {
	return id(append([]string{"doc", strings.ToLower(schema), strings.ToLower(table)}, key...)...)
}

// PieceID is the id of a piece, for stores that want a UUID.
func PieceID(doc string, no int) string { return id("piece", doc, strconv.Itoa(no)) }

// text writes a value of a row in the one way that ids and comparisons use.
func text(v any) string {
	switch v := v.(type) {
	case nil:
		return ""
	case string:
		return v
	case bool:
		return strconv.FormatBool(v)
	case int64:
		return strconv.FormatInt(v, 10)
	case float64:
		return strconv.FormatFloat(v, 'f', -1, 64)
	case time.Time:
		return v.UTC().Format(time.RFC3339Nano)
	case []byte:
		return base64.StdEncoding.EncodeToString(v)
	case json.RawMessage:
		return string(v)
	}
	raw, _ := json.Marshal(v)
	return string(raw)
}

func normal(v any) string { return strings.ToLower(strings.TrimSpace(text(v))) }

// token is the hash under which a row is found again by one of its values.
func token(column, normalized string) string {
	sum := sha256.Sum256([]byte(strings.ToLower(column) + "\x00" + normalized))
	return hex.EncodeToString(sum[:12])
}

// findable tells whether a person can be looked up by a column of this type.
func findable(kind string) bool {
	return kind != connect.Struct && kind != connect.List && kind != connect.Binary
}

// JSON turns a value into what a store with JSON documents can filter by: numbers for decimals,
// text for dates. Numbers with more than 15 digits lose precision as decimals.
func JSON(kind string, v any) any {
	switch v := v.(type) {
	case time.Time:
		switch kind {
		case connect.Date:
			return v.Format(time.DateOnly)
		case connect.Timestamp:
			return v.Format("2006-01-02T15:04:05.999999999")
		}
		return v.UTC().Format(time.RFC3339Nano)
	case float64:
		if math.IsNaN(v) || math.IsInf(v, 0) {
			return nil
		}
	case string:
		if kind == connect.Decimal {
			if f, err := strconv.ParseFloat(v, 64); err == nil && !math.IsNaN(f) && !math.IsInf(f, 0) {
				return f
			}
		}
	case json.RawMessage:
		var out any
		d := json.NewDecoder(bytes.NewReader(v))
		d.UseNumber()
		if d.Decode(&out) == nil {
			return out
		}
		return string(v)
	}
	return v
}

// Batches cuts a list into parts of at most n.
func Batches[T any](list []T, n int) [][]T {
	var out [][]T
	for len(list) > n {
		out, list = append(out, list[:n]), list[n:]
	}
	if len(list) > 0 {
		out = append(out, list)
	}
	return out
}

// BySize cuts a list so that no part has more than n entries or more than most bytes.
func BySize(list []any, n, most int) [][]any {
	var out [][]any
	var part []any
	size := 0
	for _, v := range list {
		raw, _ := json.Marshal(v)
		if len(part) > 0 && (len(part) == n || size+len(raw) > most) {
			out, part, size = append(out, part), nil, 0
		}
		part, size = append(part, json.RawMessage(raw)), size+len(raw)+1
	}
	if len(part) > 0 {
		out = append(out, part)
	}
	return out
}

// Short makes a name fit a limit without two names becoming one.
func Short(name string, most int) string { return Safe(name, name, most) }

// Safe is Short for a name in which characters were replaced: a hash of the full name keeps two
// names apart that look the same afterwards.
func Safe(full, replaced string, most int) string {
	if full == replaced && len(full) <= most {
		return full
	}
	sum := sha256.Sum256([]byte(full))
	cut := min(len(replaced), most-13)
	for cut > 0 && cut < len(replaced) && replaced[cut]&0xC0 == 0x80 { // not in the middle of a letter
		cut--
	}
	return replaced[:cut] + "_" + hex.EncodeToString(sum[:6])
}
