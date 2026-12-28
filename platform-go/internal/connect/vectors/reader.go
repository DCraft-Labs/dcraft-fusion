package vectors

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"golang.org/x/sync/errgroup"

	"dcraft/platform/internal/connect"
)

// Reader searches one table with documents in one of its copies. It never writes. It may be
// used by several requests at once.
type Reader struct {
	d     *Dest
	w     where
	place *Place
	about About
	known bool // the writer has noted what the table looks like
}

// ErrNotReady means that the table cannot be searched now, for a reason a person can act on.
var ErrNotReady = errors.New("this collection cannot be searched yet")

// ErrMissing is what Store.Records returns when the place was never made.
var ErrMissing = errors.New("it is not in the store")

// OpenReader opens the copy that the search uses, or the second one.
func OpenReader(ctx context.Context, kind string, s connect.Settings, schema, table string, next bool) (*Reader, error) {
	open, ok := stores[kind]
	if !ok {
		return nil, connect.Fatal(fmt.Errorf("%s is not a vector store", clip(kind, 50)))
	}
	return Read(ctx, open, s, schema, table, next)
}

// Read is OpenReader for a store that is not registered.
func Read(ctx context.Context, open Opener, s connect.Settings, schema, table string, next bool) (*Reader, error) {
	if next {
		if s = second(s); s == nil {
			return nil, fmt.Errorf("%w: there is no second copy", ErrNotReady)
		}
	}
	d, err := newDest(ctx, s, func(ctx context.Context, s connect.Settings, c Config) (Store, error) {
		c.Reading = true
		return open(ctx, s, c)
	})
	if err != nil {
		return nil, err
	}
	d.cfg.Reading = true
	r := &Reader{d: d, w: where{schema, table}}
	r.place = d.docs(r.w)
	if err := r.start(ctx); err != nil {
		_ = d.Close()
		return nil, err
	}
	return r, nil
}

func (r *Reader) start(ctx context.Context) error {
	if err := r.d.store.Ready(ctx); err != nil {
		return err
	}
	recs, err := r.d.records(ctx, r.place, []string{noteID, aboutID})
	if errors.Is(err, ErrMissing) {
		return fmt.Errorf("%w: nothing was written to it", ErrNotReady)
	}
	if err != nil {
		return err
	}
	if err := r.sameModel(recs[noteID]); err != nil {
		return err
	}
	if rec, ok := recs[aboutID]; ok {
		if err := json.Unmarshal([]byte(rec.Body), &r.about); err != nil {
			return fmt.Errorf("the note about the table cannot be read: %w", err)
		}
		r.known, r.place.Columns = true, r.about.Columns
	}
	return nil
}

func (r *Reader) Close() error { return r.d.Close() }

// About says what the writer noted about the table. known is false until the table was written
// by a version that notes it.
func (r *Reader) About() (about About, known bool) { return r.about, r.known }

// Model names the model of this copy.
func (r *Reader) Model() string { return r.d.cfg.Model }

// sameModel makes sure that the question is embedded by the model that embedded the documents.
func (r *Reader) sameModel(rec Record) error {
	var got note
	if rec.Body == "" {
		return fmt.Errorf("%w: nothing was written to it", ErrNotReady)
	}
	if err := json.Unmarshal([]byte(rec.Body), &got); err != nil {
		return fmt.Errorf("the note about the model cannot be read: %w", err)
	}
	want := r.d.note()
	if want.Cut = got.Cut; got != want { // the size of the pieces does not matter to a question
		if want.Forms = got.Forms; got == want {
			return fmt.Errorf("%w: it was filled with other word forms than the settings name", ErrNotReady)
		}
		return fmt.Errorf("%w: it holds embeddings of the model %s, but the settings name %s", ErrNotReady, clip(got.Model, 100), clip(want.Model, 100))
	}
	return nil
}

// Principal is one caller. All callers of a question must be allowed to see a hit.
type Principal struct {
	Email string   // verified; for rights that an app source sends
	Own   []string // "user:...", "group:...", "domain:...", "anyone"; for all others
}

// Ask is a question. Its Principals come from a verified token, never from the question itself.
type Ask struct {
	Question   string
	Principals []Principal
	Where      []Equal
	Limit      int
	Meaning    bool // do not look for words
}

// Found is the answer.
type Found struct {
	Hits  []Hit
	Held  int    // pieces that the store returned and that the check afterwards took out
	Words bool   // words were searched too
	Note  string // why not, or why nothing can be shown; for people
}

const (
	noWords  = "This collection finds by meaning only. Exact words, such as names and numbers, count less."
	notFound = "The mail address of the caller belongs to nobody in the source, so nothing can be shown. The table with the people must be part of the same connection."
	double   = "The mail address of the caller belongs to several accounts in the source, so nothing can be shown."
)

// Search finds the pieces that every principal may see. When it cannot tell who may see what, it
// returns nothing or an error, never more.
func (r *Reader) Search(ctx context.Context, a Ask) (out Found, err error) {
	who, why, err := r.who(ctx, a.Principals)
	if err != nil || len(who) == 0 {
		return Found{Note: why}, err
	}
	question, _ := replacePersonal(strings.TrimSpace(a.Question), r.d.cfg.Replace)
	if question == "" {
		return out, nil
	}
	vecs, refused, err := r.d.embed.All(ctx, []string{question})
	if err = errors.Join(err, refused); err != nil {
		return out, err
	}
	// Some hits may be taken out afterwards, so more are fetched than are asked for.
	q := Query{Vector: vecs[0], Who: who, Where: a.Where, Limit: a.Limit*2 + 10}
	if out.Words = !a.Meaning; out.Words {
		if out.Words, err = r.d.store.Words(ctx, r.place); err != nil {
			return Found{}, err
		}
		if !out.Words {
			out.Note = noWords
		}
	}
	var near, words []Hit
	work, wctx := errgroup.WithContext(ctx)
	work.Go(func() (err error) { near, err = r.d.store.Find(wctx, r.place, q); return err })
	if out.Words {
		byWords := q
		byWords.Words = asked(question, r.d.cfg.Forms)
		work.Go(func() (err error) { words, err = r.d.store.Find(wctx, r.place, byWords); return err })
	}
	if err := work.Wait(); err != nil {
		return Found{}, err
	}
	hits, held, err := r.verify(ctx, merge(near, words), who)
	if err != nil {
		return Found{}, err
	}
	out.Hits, out.Held = hits[:min(len(hits), a.Limit)], held
	return out, nil
}

// who turns the callers into entries for the lists on the pieces. why explains an empty answer.
func (r *Reader) who(ctx context.Context, list []Principal) (out []Who, why string, err error) {
	for _, p := range list {
		var w Who
		switch r.d.cfg.Rights {
		case RightsEveryone:
			w = Who{Readers: []string{Anyone}, Limited: []string{Anyone}}
		case RightsAccess:
			matches, known, err := r.d.lookUp(ctx, r.d.recordsPlace(r.d.cfg.Principals, r.w.Schema), p.Email)
			if errors.Is(err, errSeveral) {
				return nil, double, nil
			}
			if err != nil {
				return nil, "", fmt.Errorf("the people of the source cannot be read, so nobody can be shown anything: %w", err)
			}
			if !known {
				return nil, notFound, nil
			}
			w = Who{Readers: matches, Limited: matches}
		default:
			for _, name := range p.Own {
				w.Readers = append(w.Readers, normal(name))
			}
			// A column or a table without types can hold the bare address. A bare name is not
			// tried: it could be a person or a group.
			if mail := normal(p.Email); mail != "" {
				w.Readers = append(w.Readers, mail)
			}
			w.Limited = []string{Anyone} // here nothing has a second condition
		}
		if len(w.Readers) == 0 {
			return nil, notFound, nil
		}
		out = append(out, w)
	}
	return out, "", nil
}

// verify looks at the hits again, against the records that the writer changes first. It takes out
// what the store should not have returned, what is written at this moment, and what somebody may
// not see any more.
func (r *Reader) verify(ctx context.Context, hits []Hit, who []Who) (good []Hit, held int, err error) {
	if len(hits) == 0 {
		return nil, 0, nil
	}
	ids := []string{noteID}
	for _, h := range hits {
		if !slices.Contains(ids, h.Doc) {
			ids = append(ids, h.Doc)
		}
	}
	recs, err := r.d.records(ctx, r.place, ids)
	if err != nil {
		return nil, 0, err
	}
	if err := r.sameModel(recs[noteID]); err != nil {
		return nil, 0, err
	}
	states := map[string]state{}
	for _, id := range ids[1:] {
		var s state
		if rec, ok := recs[id]; ok {
			if err := json.Unmarshal([]byte(rec.Body), &s); err != nil {
				return nil, 0, fmt.Errorf("the record of a document cannot be read: %w", err)
			}
		}
		states[id] = s // without a record it is not whole
	}
	rights, err := r.rightsNow(ctx, states)
	if err != nil {
		return nil, 0, err
	}
	for _, h := range hits {
		s := states[h.Doc]
		now, governed := rights[h.Doc]
		if s.Whole && !s.Gone && h.No < s.Pieces && s.holds(h) && s.Allowed == hash(h.Access) && all(who, h.Access) &&
			(!governed || all(who, now)) {
			h.Item = s.Item
			good = append(good, h)
		} else {
			held++
		}
	}
	return good, held, nil
}

// holds tells whether a piece belongs to the version of the document that the record describes.
func (s state) holds(h Hit) bool {
	if strings.HasPrefix(s.Hashes, "all:") { // too many to list; "whole" has to be enough
		return true
	}
	to := (h.No + 1) * hashLen
	return to <= len(s.Hashes) && s.Hashes[to-hashLen:to] == textHash(h.Text)
}

// rightsNow reads the rights where they come from. The lists on the pieces follow a moment later.
func (r *Reader) rightsNow(ctx context.Context, docs map[string]state) (map[string]Access, error) {
	of := map[string]string{} // record -> document
	switch r.d.cfg.Rights {
	case RightsAccess:
		for doc, s := range docs {
			if s.Item != "" { // documents that an older version wrote do not have it
				of[entryID(r.w.Table, s.Item)] = doc
			}
		}
	case RightsTable:
		for doc := range docs {
			of[doc] = doc
		}
	default:
		return nil, nil
	}
	if len(of) == 0 {
		return nil, nil
	}
	ids := make([]string, 0, len(of))
	for id := range of {
		ids = append(ids, id)
	}
	recs, err := r.d.records(ctx, r.d.rightsPlace(r.w.Schema), ids)
	if err != nil {
		return nil, err
	}
	out := map[string]Access{}
	for id, doc := range of {
		if r.d.cfg.Rights == RightsAccess {
			e, err := readEntry(recs[id])
			if err != nil {
				return nil, err
			}
			out[doc] = e.who()
			continue
		}
		gs, err := readGrants(recs[id])
		if err != nil {
			return nil, err
		}
		out[doc] = only(who(gs))
	}
	return out, nil
}

// DocID is the document with this key, as hits name it.
func (r *Reader) DocID(key ...string) string { return docID(r.w.Schema, r.w.Table, key) }
