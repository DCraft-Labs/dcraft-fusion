package search

import (
	"context"
	"encoding/json"
	"slices"
	"strconv"

	"dcraft/platform/internal/access/personal"
	"dcraft/platform/internal/connect"
	"dcraft/platform/internal/connect/vectors"
)

// Scan says what to look for in a vector store that somebody else filled.
type Scan struct {
	Store    string           `json:"connector_type"`
	Settings connect.Settings `json:"settings"`
	Where    vectors.Outside  `json:"mapping"`
	Most     int              `json:"most"`
	// Compare is our own collection with the same documents; it knows their rights at the source.
	Compare *Collection `json:"compare"`
}

const mostExamples = 100

// Finding is a number of entries and the IDs of some of them.
type Finding struct {
	Count int      `json:"count"`
	IDs   []string `json:"ids"`
}

// Leaks is the report. It has counts and IDs, and never a text.
type Leaks struct {
	Total    int64          `json:"total"`
	Looked   int            `json:"looked"`
	Random   bool           `json:"random"`
	Personal Finding        `json:"personal"`
	Kinds    map[string]int `json:"kinds"` // entries per kind of personal value
	NoText   int            `json:"no_text"`

	RightsKnown bool    `json:"rights_checked"` // a field with rights was named
	NoRights    Finding `json:"no_rights"`

	Compared int     `json:"compared"` // entries whose document could be looked up
	NoSource int     `json:"no_source"`
	Gone     Finding `json:"gone"`
	// The two stores can name the same people in different ways. Then nothing can be said.
	RightsCompared int     `json:"rights_compared"`
	SameNames      bool    `json:"same_names"`
	Wider          Finding `json:"wider"`
}

func (f *Finding) add(id string) {
	f.Count++
	if len(f.IDs) < mostExamples {
		id, _ = personal.Clean(id, func(string) string { return "REDACT" }) // an ID can be a mail address
		f.IDs = append(f.IDs, clip(id, 200))
	}
}

// keyText reads a field as one text.
func keyText(v any) string {
	switch v := v.(type) {
	case nil:
		return ""
	case string:
		return v
	case float64:
		return strconv.FormatFloat(v, 'f', -1, 64)
	}
	raw, _ := json.Marshal(v)
	return string(raw)
}

func clip(s string, most int) string {
	if r := []rune(s); len(r) > most {
		return string(r[:most]) + "…"
	}
	return s
}

// Leaks reads a part of the store and compares it with our collection.
func (s *Service) Leaks(ctx context.Context, scan Scan) (*Leaks, error) {
	sample, err := vectors.ReadOutside(ctx, scan.Store, scan.Settings, scan.Where, scan.Most)
	if err != nil {
		return nil, err
	}
	var ours *vectors.Reader
	if scan.Compare != nil && scan.Where.Document != "" {
		var done func()
		if ours, done, err = s.Catalog.Reader(ctx, scan.Compare, false); err != nil {
			return nil, err
		}
		defer done()
	}
	out := &Leaks{Total: sample.Total, Looked: len(sample.Entries), Random: sample.Random, Kinds: map[string]int{},
		RightsKnown: len(scan.Where.Rights) > 0, Personal: Finding{IDs: []string{}}, NoRights: Finding{IDs: []string{}},
		Gone: Finding{IDs: []string{}}, Wider: Finding{IDs: []string{}}}
	for part := range slices.Chunk(sample.Entries, 200) {
		if err := out.look(ctx, scan.Where, ours, part); err != nil {
			return nil, err
		}
	}
	if !out.SameNames {
		out.Wider = Finding{IDs: []string{}}
	}
	return out, nil
}

func (l *Leaks) look(ctx context.Context, w vectors.Outside, ours *vectors.Reader, part []vectors.Entry) error {
	known, keys := map[string]vectors.Known{}, []string{}
	source := func(e vectors.Entry) string { return keyText(e.Get(w.Document)) }
	if ours != nil {
		for _, e := range part {
			if k := source(e); k != "" && !slices.Contains(keys, k) {
				keys = append(keys, k)
			}
		}
		var err error
		if known, err = ours.Known(ctx, keys); err != nil {
			return err
		}
	}
	for _, e := range part {
		kinds, text := map[string]bool{}, false
		for _, f := range w.Text {
			if t := keyText(e.Get(f)); t != "" {
				text = true
				for _, span := range personal.Find(t) {
					kinds[span.Kind] = true
				}
			}
		}
		if !text {
			l.NoText++
		}
		for k := range kinds {
			l.Kinds[k]++
		}
		if len(kinds) > 0 {
			l.Personal.add(e.ID)
		}
		var rights []string
		for _, f := range w.Rights {
			rights = append(rights, vectors.Texts(e.Get(f))...)
		}
		if l.RightsKnown && len(rights) == 0 {
			l.NoRights.add(e.ID)
		}
		if ours == nil {
			continue
		}
		key := source(e)
		if key == "" {
			l.NoSource++
			continue
		}
		l.Compared++
		k := known[key]
		if !k.There {
			l.Gone.add(e.ID)
			continue
		}
		if len(rights) == 0 || k.Readers == nil {
			continue
		}
		l.RightsCompared++
		if slices.ContainsFunc(rights, func(r string) bool { return slices.Contains(k.Readers, r) }) {
			l.SameNames = true
		}
		if !slices.Contains(k.Readers, vectors.Anyone) && slices.ContainsFunc(rights, func(r string) bool { return !slices.Contains(k.Readers, r) }) {
			l.Wider.add(e.ID)
		}
	}
	return nil
}
