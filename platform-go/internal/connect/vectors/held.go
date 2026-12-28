package vectors

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"

	"dcraft/platform/internal/connect"
	"dcraft/platform/internal/instructions"
)

// A document whose text gives orders to a language model is held back: it is not stored, its older
// version is taken out, and the change waits as a letter (internal/connect/letters.go) until a
// person has looked. A person who lets it through puts the sum of its text into the setting
// instructions_allowed, and sends the letter again (services/platform/search_held.py).

// looked is the number of the check that a stored document went through. A higher one checks
// everything again when it comes by.
const looked = 1

// HeldSays is how the reason of a held document begins. The control plane finds it by that.
const HeldSays = "Held back for a person to look at: "

type heldError struct{ why, sum string }

func (e *heldError) Error() string {
	return fmt.Sprintf("%s%s. See AI search, Held documents (text %s)", HeldSays, e.why, e.sum)
}

// Judgement is what the check says about one document.
type Judgement struct {
	Held     bool      `json:"held"`
	Why      string    `json:"why"`
	Sum      string    `json:"-"` // of all the text that was checked
	Passages []Passage `json:"passages"`
}

// Passage quotes the document. It is for a person who may read it: never log or keep it.
type Passage struct {
	Text  string   `json:"text"`
	Rules []string `json:"rules"`
	Held  bool     `json:"held"` // heavy enough to hold the document back
}

const mostPassages = 20

// judge checks everything of a row that reaches a reader: its text, and the columns next to it.
func (d *Dest) judge(tb *table, values []any) *Judgement {
	var all strings.Builder
	for _, at := range slices.Concat(tb.text, tb.keep) {
		if v := words(values[at]); v != "" {
			clean, _ := replacePersonal(v, d.cfg.Replace)
			all.WriteString(clean)
			all.WriteString("\n\n")
		}
	}
	return judged(all.String())
}

func judged(whole string) *Judgement {
	sum := sha256.Sum256([]byte(whole))
	out := &Judgement{Sum: hex.EncodeToString(sum[:12]), Passages: []Passage{}}
	found := instructions.Find(whole)
	if worst := instructions.Worst(found, instructions.Held); worst != nil {
		out.Held, out.Why = true, instructions.Why(worst)
	}
	slices.SortStableFunc(found, func(a, b instructions.Passage) int { return b.Weight - a.Weight })
	for _, p := range found[:min(len(found), mostPassages)] {
		out.Passages = append(out.Passages, Passage{Text: p.Text, Rules: p.Rules, Held: p.Weight >= instructions.Held})
	}
	return out
}

// words returns the text in a value. Numbers and dates give nobody orders.
func words(v any) string {
	switch v := v.(type) {
	case string:
		return v
	case nil, bool, int64, float64, json.Number, time.Time, []byte:
		return ""
	}
	return text(v)
}

// hold marks the plans whose documents must not be stored.
func (d *Dest) hold(tb *table, plans []*plan) {
	work := make(chan *plan)
	var all sync.WaitGroup
	for range min(len(plans), runtime.GOMAXPROCS(0)) {
		all.Go(func() {
			for p := range work {
				if j := d.judge(tb, p.values); j.Held && !slices.Contains(d.cfg.Allowed, j.Sum) {
					p.held = &heldError{j.Why, j.Sum}
				}
			}
		})
	}
	for _, p := range plans {
		work <- p
	}
	close(work)
	all.Wait()
}

// Judge checks a row for a person, the same way as the writer does. It opens no store.
func Judge(s connect.Settings, t *connect.Target, values []any) (*Judgement, error) {
	if len(values) != len(t.Columns) {
		return nil, errors.New("the row does not fit its table")
	}
	d := &Dest{cfg: Config{Text: parseLists(s.Str("text_columns")), Keep: parseLists(s.Str("keep_columns")), Rights: RightsEveryone,
		Replace: replaced(s)}}
	tb, err := d.understand(t)
	if err != nil {
		return nil, err
	}
	return d.judge(tb, values), nil
}
