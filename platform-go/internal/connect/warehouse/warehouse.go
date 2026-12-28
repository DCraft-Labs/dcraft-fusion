// Package warehouse holds what the warehouse destinations share: values that do not fit a column,
// the order of batches, and how people are compared when they are erased.
package warehouse

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"math/big"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"dcraft/platform/internal/connect"
	"dcraft/platform/internal/connect/spread"
)

// Limits are what the columns of a destination can hold.
type Limits struct {
	MinDate, MaxDate time.Time // both days are allowed
	MinTime, MaxTime time.Time
	Precision, Scale int                        // of the widest decimal
	Text, Binary     int                        // bytes, 0 for no limit
	NoSpecial        bool                       // NaN and infinity are not possible
	RealTime         bool                       // a time of day has its own type
	NoNul            bool                       // a text cannot hold the character 0
	Nested           func(json.RawMessage) bool // more rules for nested values, or nil
}

// Decimal gives the precision and scale of a decimal column. ok is false when it is too wide.
func (l Limits) Decimal(c connect.Column) (p, s int, ok bool) {
	p, s = 38, 9 // the source did not say
	if c.Precision != nil {
		if p, s = *c.Precision, 0; c.Scale != nil {
			s = *c.Scale
		}
	}
	return p, s, p >= 1 && s >= 0 && s <= p && p <= l.Precision && s <= l.Scale
}

// Fit returns the rows with every value that a column cannot hold moved to _cdc_misfits, like the
// base does for values that do not match their type. A key that does not fit is a bad row. The rows
// that come in are not changed.
func (l Limits) Fit(t *connect.Target, rows []connect.Row) ([]connect.Row, error) {
	at := slices.IndexFunc(t.Columns, func(c connect.Column) bool { return c.Name == connect.Misfits })
	kinds := make([]connect.Column, len(t.Keys))
	for i, k := range t.Keys {
		n := slices.IndexFunc(t.Columns, func(c connect.Column) bool { return c.Name == k })
		if n < 0 {
			return nil, connect.Fatal(fmt.Errorf("the key column %s is not among the columns", k))
		}
		kinds[i] = t.Columns[n]
	}
	out := slices.Clone(rows)
	moved, wrong := make([]int, len(out)), make([]error, len(out))
	spread.Each(len(out), 1000, func(n int) { moved[n], wrong[n] = l.fitOne(t, kinds, at, &out[n]) })
	all := 0
	for n, err := range wrong { // the first one in the order of the rows
		if err != nil {
			return nil, err
		}
		all += moved[n]
	}
	if all > 0 {
		slog.Warn("values do not fit their columns, their text is in "+connect.Misfits, "table", t.Schema+"."+t.Name, "values", all)
	}
	return out, nil
}

// fitOne does it for one row and tells how many values it moved. kinds are the key columns, at is the place of _cdc_misfits.
func (l Limits) fitOne(t *connect.Target, kinds []connect.Column, at int, r *connect.Row) (int, error) {
	if len(r.Key) != len(t.Keys) || !r.Delete && len(r.Values) != len(t.Columns) {
		return 0, connect.Fatal(errors.New("a row does not line up with its columns"))
	}
	for i, v := range r.Key {
		if v == nil || !l.fits(kinds[i], v) {
			return 0, connect.BadRow(fmt.Errorf("the value of the key column %s does not fit", t.Keys[i]))
		}
	}
	if r.Delete {
		return 0, nil
	}
	var lost map[string]any
	for i, v := range r.Values {
		if v == nil || l.fits(t.Columns[i], v) {
			continue
		}
		if at < 0 || i == at {
			return 0, connect.BadRow(fmt.Errorf("a value does not fit the column %s", t.Columns[i].Name))
		}
		if lost == nil {
			lost = map[string]any{}
			r.Values = slices.Clone(r.Values)
		}
		lost[t.Columns[i].Name], r.Values[i] = Plain(t.Columns[i].Type, v), nil
	}
	if lost != nil {
		text, err := join(r.Values[at], lost)
		if err != nil || !l.fits(t.Columns[at], text) {
			return 0, connect.BadRow(errors.New("the values that do not fit are too long to keep"))
		}
		r.Values[at] = text
	}
	return len(lost), nil
}

// join adds values to the text in _cdc_misfits.
func join(before any, lost map[string]any) (string, error) {
	all := map[string]any{}
	if s, ok := before.(string); ok && s != "" {
		var old map[string]json.RawMessage
		if err := json.Unmarshal([]byte(s), &old); err != nil {
			return "", err
		}
		for k, v := range old {
			all[k] = v
		}
	}
	for k, v := range lost {
		all[k] = v
	}
	b, err := json.Marshal(all)
	return string(b), err
}

func (l Limits) fits(c connect.Column, v any) bool {
	switch x := v.(type) {
	case time.Time:
		low, high := l.MinTime, l.MaxTime
		if c.Type == connect.Date {
			low, high = l.MinDate, l.MaxDate
		}
		return !x.Before(low) && !x.After(high)
	case float64:
		if c.Type == connect.Float && !math.IsInf(x, 0) && math.Abs(x) > math.MaxFloat32 {
			return false
		}
		return !l.NoSpecial || !math.IsNaN(x) && !math.IsInf(x, 0)
	case int64:
		return c.Type != connect.Int || x >= math.MinInt32 && x <= math.MaxInt32
	case []byte:
		return l.Binary == 0 || len(x) <= l.Binary
	case json.RawMessage:
		if l.NoNul && bytes.Contains(x, []byte(`\u0000`)) || l.Nested != nil && !l.Nested(x) {
			return false
		}
		return l.Text == 0 || len(x) <= l.Text
	case string:
		if c.Type == connect.Decimal {
			if p, s, ok := l.Decimal(c); ok {
				if _, small := Small(x, p, s); small {
					return true
				}
				_, err := Unscaled(x, p, s)
				return err == nil
			}
		}
		if c.Type == connect.Time && l.RealTime {
			_, err := Clock(x)
			return err == nil
		}
		return utf8.ValidString(x) && !(l.NoNul && strings.ContainsRune(x, 0)) && (l.Text == 0 || len(x) <= l.Text)
	}
	return true
}

// Unscaled reads a decimal text as a whole number of units of 10^-scale. It is exact or an error.
func Unscaled(text string, precision, scale int) (*big.Int, error) {
	if n, ok := Small(text, precision, scale); ok {
		return big.NewInt(n), nil
	}
	return slowly(text, precision, scale)
}

func slowly(text string, precision, scale int) (*big.Int, error) {
	wrong := errors.New("the number does not fit its column")
	mantissa, exponent, scientific := strings.Cut(strings.ToLower(text), "e")
	places := 0
	if scientific {
		if _, err := fmt.Sscanf(exponent, "%d", &places); err != nil || places > 1000 || places < -1000 {
			return nil, wrong
		}
	}
	whole, part, _ := strings.Cut(mantissa, ".")
	digits := whole + part
	if strings.Trim(strings.TrimLeft(digits, "+-"), "0123456789") != "" || strings.Trim(digits, "+-") == "" {
		return nil, wrong
	}
	n, ok := new(big.Int).SetString(digits, 10)
	if !ok {
		return nil, wrong
	}
	if shift := scale + places - len(part); shift >= 0 {
		if n.Sign() != 0 && shift > precision+1 {
			return nil, wrong
		}
		n.Mul(n, power(shift))
	} else {
		rest := new(big.Int)
		if n.QuoRem(n, power(-shift), rest); rest.Sign() != 0 {
			return nil, wrong
		}
	}
	if n.CmpAbs(power(precision)) >= 0 {
		return nil, wrong
	}
	return n, nil
}

func power(n int) *big.Int { return new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(n)), nil) }

// Clock reads a time of day as the microseconds since midnight. 24:00:00 is not a time of day.
func Clock(text string) (int64, error) {
	for _, layout := range []string{"15:04:05.999999999", "15:04"} {
		if x, err := time.Parse(layout, text); err == nil {
			return x.Sub(time.Date(0, 1, 1, 0, 0, 0, 0, time.UTC)).Microseconds(), nil
		}
	}
	return 0, errors.New("the time of day does not fit its column")
}

// Plain is a value as it is written in event format 2 (contract/README.md).
func Plain(kind string, v any) any {
	switch x := v.(type) {
	case time.Time:
		switch kind {
		case connect.Date:
			return x.Format("2006-01-02")
		case connect.Timestamptz:
			return x.UTC().Format("2006-01-02T15:04:05.999999") + "Z"
		}
		return x.Format("2006-01-02T15:04:05.999999")
	case float64:
		if math.IsNaN(x) || math.IsInf(x, 0) {
			return fmt.Sprint(x)
		}
	case string:
		return strings.ToValidUTF8(x, "�")
	}
	return v
}

// Versions numbers the batches of one destination. A later batch always has a higher number, also
// after a restart and when the clock went back. The time of a change is not used: sources give the
// start of a statement, or nothing for loaded rows.
type Versions struct {
	mu    sync.Mutex
	last  int64
	base  int64     // the destination's clock, in microseconds
	since time.Time // when it was read
}

// Clock makes the numbers follow the clock of the destination instead of the one of this computer.
// It is needed where the highest stored number cannot be read back.
func (v *Versions) Clock(micros int64) {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.base, v.since = micros, time.Now()
}

// After makes the next numbers higher than one that is stored already.
func (v *Versions) After(stored int64) {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.last = max(v.last, stored)
}

func (v *Versions) Next() int64 {
	v.mu.Lock()
	defer v.mu.Unlock()
	now := time.Now().UnixMicro()
	if v.base > 0 {
		now = v.base + time.Since(v.since).Microseconds() // does not jump when the clock is set
	}
	v.last = max(v.last+1, now)
	return v.last
}

// Hashes are the SHA-256 of people's IDs, in small letters and without spaces around them. The
// statements compare hashes, so that no ID gets into the query history of the destination.
func Hashes(values []string) []string {
	var out []string
	for _, v := range values {
		if v = strings.ToLower(strings.TrimSpace(v)); v == "" {
			continue
		}
		h := sha256.Sum256([]byte(v))
		if s := hex.EncodeToString(h[:]); !slices.Contains(out, s) {
			out = append(out, s)
		}
	}
	return out
}

// Column finds the column of a person, in any letter case.
func Column(t *connect.Target, name string) (connect.Column, error) {
	for _, c := range t.Columns {
		if strings.EqualFold(c.Name, name) && c.Name != connect.Misfits {
			return c, nil
		}
	}
	return connect.Column{}, connect.Fatal(fmt.Errorf("the table %s.%s has no column %s", t.Schema, t.Name, name))
}

// Name checks a name before it is quoted.
func Name(kind, name string, longest int) error {
	if name == "" || len(name) > longest || !utf8.ValidString(name) || strings.ContainsFunc(name, func(r rune) bool { return r < ' ' || r == 0x7f }) {
		return connect.Fatal(fmt.Errorf("the %s name %q cannot be used at this destination", kind, name))
	}
	return nil
}
