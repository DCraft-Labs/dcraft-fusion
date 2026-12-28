package connect

// Keeps erased people out of every destination of this package. Owned by the privacy module,
// see contract/README.md, section 3.

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"dcraft/platform/internal/cp"
	"dcraft/platform/internal/keys"
	"dcraft/platform/internal/person"
)

// Lister tells which values a column still holds. each gets every different value that is stored,
// as text, in no particular order, and may get one twice. Also values of rows that are only hidden
// (old versions of a key, delete marks), if a query can still read them. It changes nothing. An
// error of each stops it and is returned. A value never appears in an error or a log line.
//
// Privacy checks an erasure with it. After a restore only keyed hashes of the erased people are
// left, so their values must be found in the destination.
type Lister interface {
	Values(ctx context.Context, t *Target, column string, each func(value string) error) error
}

// Shape is a table as it is stored, after its transform steps. plan names the encrypted columns, or is nil.
func Shape(schema, name string, keyColumns []string, columns []Column, steps []json.RawMessage, plan *keys.Plan) (*Target, error) {
	t := &table{Target: &Target{Schema: schema, Name: name, Keys: keyColumns, Columns: slices.Clone(columns)}, steps: steps, seal: plan}
	if !slices.ContainsFunc(columns, func(c Column) bool { return c.Name == Misfits }) {
		t.Columns = append(t.Columns, Column{Name: Misfits, Type: String, Nullable: true})
	}
	if err := t.compile(nil); err != nil {
		return nil, err
	}
	return t.out, nil
}

// PersonTexts gives the ways a stored value can be written as a person's ID: see the package person. The first one is
// the usual one. Only in a column of numbers are 7, 7.0 and 7e0 the same: as text they are different people.
func PersonTexts(kind string, v any) []string {
	switch x := v.(type) {
	case nil:
		return nil
	case float64:
		return person.Number(strconv.FormatFloat(x, 'f', -1, 64))
	case []byte:
		return person.Bytes(x)
	case json.RawMessage:
		v = string(x)
	}
	if IsNumber(kind) {
		return person.Number(fmt.Sprint(v))
	}
	return person.Text(fmt.Sprint(v))
}

// IsNumber tells whether a column holds numbers.
func IsNumber(kind string) bool {
	return slices.Contains([]string{Int, Long, Decimal, Float, Double}, kind)
}

// PersonHash is the keyed hash the control plane keeps of an erased person. text comes from PersonTexts.
func PersonHash(key []byte, text string) string {
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(text))
	return hex.EncodeToString(mac.Sum(nil))
}

// find returns the hash of the erased person a value stands for, or "".
func (p *erasedPeople) find(kind string, v any, gone map[string]bool) string {
	for _, text := range PersonTexts(kind, v) {
		if h := PersonHash(p.key, text); gone[h] {
			return h
		}
	}
	return ""
}

// erasedPeople is the "do not load again" list of one connection.
type erasedPeople struct {
	cp     *cp.Client
	conn   string
	key    []byte
	tables map[string]struct {
		Field  *string  `json:"person_field"`
		People []string `json:"people"`
	}
	sealed map[string]*keys.Plan // columns to store encrypted, by table
	writes []string              // what this connection writes, as the control plane knows it; nil: nobody is on the list
	met    map[string]bool       // tables that the list was loaded for after their name was first seen
	asked  time.Time
	until  time.Time

	looked time.Time
}

const (
	askAgain  = 10 * time.Second
	askInIdle = 30 * time.Second
)

// look loads the list again when it is old. The writer calls it all the time, also when there is nothing to
// write: an erasure waits until every active connection has loaded the list that names the person. A failure
// does not matter here, because keepOut asks again before anything is written.
func (p *erasedPeople) look(ctx context.Context) {
	if time.Since(p.asked) >= askInIdle && time.Since(p.looked) >= askAgain {
		p.looked = time.Now()
		_ = p.refresh(ctx)
	}
}

func (p *erasedPeople) refresh(ctx context.Context) error {
	if time.Since(p.asked) < askAgain {
		return nil
	}
	return p.load(ctx, time.Now().Add(time.Minute).Before(p.until))
}

// meet loads the list again for a table that got its name after the list was made: the control plane carries the
// people of the old name over when it is asked.
func (p *erasedPeople) meet(ctx context.Context, ref string) error {
	if _, listed := p.tables[ref]; listed || p.writes == nil || p.met[ref] || slices.Contains(p.writes, ref) {
		return nil
	}
	if err := p.load(ctx, false); err != nil {
		return err
	}
	if p.met == nil {
		p.met = map[string]bool{}
	}
	p.met[ref] = true
	return nil
}

func (p *erasedPeople) load(ctx context.Context, oldWillDo bool) error {
	host, _ := os.Hostname()
	q := url.Values{"connection_id": {p.conn}, "reader": {"connect/" + host}}
	asked := time.Now()
	var in struct {
		ValidFor int      `json:"valid_for_seconds"`
		Writes   []string `json:"writes"`
		Tables   map[string]struct {
			Field  *string  `json:"person_field"`
			People []string `json:"people"`
		} `json:"tables"`
		Sealed map[string]*keys.Plan `json:"sealed"`
	}
	if _, err := p.cp.Do(ctx, http.MethodGet, "/privacy/suppressed?"+q.Encode(), nil, nil, &in); err != nil {
		if oldWillDo {
			return nil // the last list is still good
		}
		return fmt.Errorf("writing stopped to keep erased people out: %w", err)
	}
	p.tables, p.sealed, p.writes, p.asked, p.until = in.Tables, in.Sealed, in.Writes, asked, asked.Add(time.Duration(in.ValidFor)*time.Second)
	return nil
}

// keepOut removes the rows of erased people. A row that was changed to belong to one is deleted.
// Where the column is a list of people, such as the readers of a document, only the erased leave it.
func (p *erasedPeople) keepOut(ctx context.Context, t *Target, rows []Row) ([]Row, error) {
	if err := p.refresh(ctx); err != nil {
		return nil, err
	}
	if err := p.meet(ctx, t.ref()); err != nil {
		return nil, err
	}
	list, ok := p.tables[t.ref()]
	if !ok || len(list.People) == 0 {
		return rows, nil
	}
	if len(p.key) < 32 {
		return nil, Fatal(errors.New("people were erased from " + t.ref() + ", but PERSON_HASH_KEY is not set to at least 32 characters"))
	}
	at := -1
	for i, c := range t.Columns {
		if list.Field != nil && strings.EqualFold(c.Name, *list.Field) {
			at = i
		}
	}
	if at < 0 {
		return nil, Fatal(fmt.Errorf("people were erased from %s, but their column is not in the rows", t.ref()))
	}
	inKey := slices.IndexFunc(t.Keys, func(k string) bool { return strings.EqualFold(k, t.Columns[at].Name) })
	gone := make(map[string]bool, len(list.People))
	for _, h := range list.People {
		gone[h] = true
	}
	held := map[string]int{}
	out := rows[:0]
	for _, r := range rows {
		var v any
		if r.Delete {
			if inKey >= 0 {
				v = r.Key[inKey]
			}
		} else {
			v = r.Values[at]
		}
		if raw, ok := v.(json.RawMessage); ok && t.Columns[at].Type == List {
			left, err := p.withoutPeople(raw, gone, held)
			if err != nil {
				return nil, Fatal(fmt.Errorf("people were erased from %s, but its column %s cannot be read as a list", t.ref(), t.Columns[at].Name))
			}
			if left != nil {
				r.Values = slices.Clone(r.Values)
				r.Values[at] = left
			}
			out = append(out, r)
			continue
		}
		h := p.find(t.Columns[at].Type, v, gone)
		if h == "" {
			out = append(out, r)
			continue
		}
		if !r.Delete {
			held[h]++
		}
		if inKey < 0 {
			out = append(out, Row{Key: r.Key, Delete: true, TS: r.TS, Epoch: r.Epoch, Pos: r.Pos})
		}
	}
	if len(held) == 0 {
		return out, nil
	}
	items := make([]map[string]any, 0, len(held))
	for h, n := range held {
		items = append(items, map[string]any{"table_ref": t.ref(), "person_hash": h, "count": n})
	}
	_, err := p.cp.Do(ctx, http.MethodPost, "/privacy/held", nil, map[string]any{"connection_id": p.conn, "held": items}, nil)
	return out, err
}

// withoutPeople returns the list without the erased, or nil when none of them is in it.
func (p *erasedPeople) withoutPeople(raw json.RawMessage, gone map[string]bool, held map[string]int) (json.RawMessage, error) {
	var all []json.RawMessage
	if err := json.Unmarshal(raw, &all); err != nil {
		return nil, err
	}
	left := make([]json.RawMessage, 0, len(all))
	for _, one := range all {
		v, err := convert(String, one)
		if err != nil {
			return nil, err
		}
		if h := p.find(String, v, gone); h != "" {
			held[h]++
			continue
		}
		left = append(left, one)
	}
	if len(left) == len(all) {
		return nil, nil
	}
	return marshal(left), nil
}
