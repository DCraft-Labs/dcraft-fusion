package vectors

import (
	"context"
	"strings"

	"dcraft/platform/internal/connect"
)

// Doc is what the store knows about one document, for comparing it with the source.
type Doc struct {
	ID      string
	Whole   bool   // false: hidden, because it is being written or was set aside
	Version string // tells apart what the text of a document was
	Pieces  int
}

// Docs reads every document that the store has.
func (r *Reader) Docs(ctx context.Context, each func(Doc) error) error {
	return r.each(ctx, func(page map[string]state) error {
		for id, s := range page {
			if s.Gone {
				continue
			}
			if err := each(Doc{ID: id, Whole: s.Whole, Version: s.Hashes, Pieces: s.Pieces}); err != nil {
				return err
			}
		}
		return nil
	})
}

// Version is the version that a document gets when its columns of text hold these values, in the
// order of About. The text itself is not kept.
func (r *Reader) Version(texts []string) string {
	pieces, _ := r.d.cut(texts)
	return versionOf(pieces)
}

// Rights tells whether a table holds rights or people and no documents.
func (r *Reader) Rights() bool {
	t := &connect.Target{Schema: r.w.Schema, Name: r.w.Table}
	switch r.d.cfg.Rights {
	case RightsAccess:
		return is(t, r.d.cfg.RightsTable) || is(t, r.d.cfg.Principals)
	case RightsTable:
		return is(t, r.d.cfg.RightsTable)
	}
	return false
}

// SecondCopy tells whether the settings name a second copy, of a change to another model.
func SecondCopy(s connect.Settings) bool { return second(s) != nil }

// IsStore tells whether a kind of destination is a vector store.
func IsStore(kind string) bool { _, ok := stores[kind]; return ok }

// cut makes the pieces of a document from its columns of text.
func (d *Dest) cut(texts []string) (pieces []string, taken string) {
	var parts []string
	for _, t := range texts {
		if t = strings.TrimSpace(t); t != "" {
			parts = append(parts, t)
		}
	}
	whole, taken := replacePersonal(strings.Join(parts, "\n\n"), d.cfg.Replace)
	return Cut(whole, d.cfg.Size, d.cfg.Lap), taken
}
