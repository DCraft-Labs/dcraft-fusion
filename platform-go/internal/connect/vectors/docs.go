package vectors

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"dcraft/platform/internal/connect"
	"dcraft/platform/internal/contract"
)

const (
	docsAtOnce   = 500  // documents that are compared at once
	piecesAtOnce = 512  // pieces that are held in memory with their embeddings
	mostHashes   = 2000 // more would not fit a Pinecone record; longer documents are embedded again as a whole
	hashLen      = 11
)

// state is the body of a document's record.
type state struct {
	moment         // of the newest change
	Gone    bool   `json:"g,omitempty"` // deleted; stays, so that an older change cannot bring it back
	Pieces  int    `json:"n,omitempty"` // no piece has this number or a higher one
	Hashes  string `json:"h,omitempty"` // of the text of each piece
	Meta    string `json:"m,omitempty"` // hash of the columns next to the text
	Allowed string `json:"a,omitempty"` // hash of the rights on the pieces
	Whole   bool   `json:"w,omitempty"` // false while the pieces are being written
	Item    string `json:"k,omitempty"` // for RightsAccess: the key, by which the search finds the rights
	Looked  int    `json:"i,omitempty"` // the check for hidden instructions that it went through
	Taken   string `json:"c,omitempty"` // personal values that were taken out, such as "email:2,phone:1"
}

// moment is the place of a change in the order of the source.
type moment struct {
	TS    int64        `json:"t,omitempty"` // only to forget old deletions; clocks differ
	Epoch uint64       `json:"e,omitempty"`
	Pos   contract.Pos `json:"p,omitzero"`
	Load  string       `json:"o,omitempty"` // the reload that last brought the row, see reload.go
}

func when(r connect.Row) moment { return moment{TS: r.TS, Epoch: r.Epoch, Pos: r.Pos} }

// before is false for the same place: that is the same change again, or a row of the same load.
func (m moment) before(known moment) bool {
	if m.Epoch != known.Epoch {
		return m.Epoch < known.Epoch
	}
	return m.Pos.Compare(known.Pos) < 0
}

// plan is what has to happen to one document.
type plan struct {
	id      string
	old     state
	next    state
	find    []string // hashes to find it by, afterwards
	oldFind []string
	pieces  []string
	put     []int // pieces with new text
	vecs    [][]float32
	patch   bool
	meta    []any
	access  Access
	remove  bool  // the record too
	values  []any // of the row, while it is checked
	held    error // why it must not be stored, see held.go
}

func (p *plan) record(s state, find []string) Record {
	raw, _ := json.Marshal(s)
	return Record{ID: p.id, Find: find, Body: string(raw)}
}

func (d *Dest) applyDocs(ctx context.Context, tb *table, rows []connect.Row) (refused, err error) {
	late := 0
	for _, part := range Batches(rows, docsAtOnce) {
		plans, skipped, err := d.compare(ctx, tb, part)
		if err != nil {
			return refused, err
		}
		late += skipped
		var window []*plan
		count := 0
		flush := func() error {
			if len(window) == 0 {
				return nil
			}
			no, err := d.write(ctx, tb, window)
			if no != nil {
				refused = no
			}
			window, count = nil, 0
			return err
		}
		for _, p := range plans {
			if p.held != nil {
				refused = p.held
				if err := d.takeOut(ctx, tb, p); err != nil {
					return refused, err
				}
				continue
			}
			if count > 0 && count+len(p.put) > piecesAtOnce {
				if err := flush(); err != nil {
					return refused, err
				}
			}
			if len(p.put) > piecesAtOnce {
				no, err := d.writeLong(ctx, tb, p)
				if err != nil {
					return refused, err
				}
				if no != nil {
					refused = no
				}
				continue
			}
			window, count = append(window, p), count+len(p.put)
		}
		if err := flush(); err != nil {
			return refused, err
		}
	}
	if late > 0 {
		d.log.Warn("changes were left out because the store has newer ones", "table", ref(tb.t), "count", late)
	}
	return refused, nil
}

func (d *Dest) compare(ctx context.Context, tb *table, rows []connect.Row) (plans []*plan, skipped int, err error) {
	ids := make([]string, len(rows))
	for i, r := range rows {
		ids[i] = docID(tb.t.Schema, tb.t.Name, texts(r.Key))
	}
	recs, err := d.records(ctx, tb.place, ids)
	if err != nil {
		return nil, 0, err
	}
	var rights map[string]Record
	about := make([]string, len(rows))
	if d.governed(tb.t) {
		for i, r := range rows {
			about[i] = d.rightsID(tb, ids[i], r)
		}
		if rights, err = d.records(ctx, d.rights, about); err != nil {
			return nil, 0, err
		}
	}
	var check []*plan
	var seen []Record // left out, but the source still has them
	for i, r := range rows {
		p := &plan{id: ids[i]}
		rec, known := recs[ids[i]]
		if known {
			if err := json.Unmarshal([]byte(rec.Body), &p.old); err != nil {
				return nil, 0, fmt.Errorf("the record of a document in %s cannot be read: %w", ref(tb.t), err)
			}
			p.oldFind = rec.Find
		}
		if known && when(r).before(p.old.moment) {
			skipped++
			if !r.Delete && tb.mark != "" && p.old.Load != tb.mark {
				p.old.Load = tb.mark
				seen = append(seen, p.record(p.old, p.oldFind))
			}
			continue
		}
		if r.Delete {
			p.next = state{moment: when(r), Gone: true, Whole: true}
			p.remove = p.next.moment == moment{}
			p.next.Load = tb.mark
			for k, name := range tb.keys {
				if v := normal(r.Key[k]); v != "" {
					p.find = append(p.find, token(name, v))
				}
			}
			if p.old != p.next && (known || !p.remove) {
				plans = append(plans, p)
			}
			continue
		}
		if p.access, err = d.allowed(tb, r, rights[about[i]]); err != nil {
			return nil, 0, err
		}
		d.fill(tb, r, p)
		if d.cfg.Hold {
			if p.next.Looked = looked; !p.old.Whole || p.old.Looked != looked || len(p.put) > 0 || p.old.Meta != p.next.Meta {
				p.values, check = r.Values, append(check, p)
			}
		}
		if len(p.put) > 0 || p.patch || p.old != p.next {
			plans = append(plans, p)
		}
	}
	d.hold(tb, check)
	if len(seen) > 0 {
		err = d.store.PutRecords(ctx, tb.place, seen)
	}
	return plans, skipped, err
}

// fill works out the pieces of a row and which of them are new.
func (d *Dest) fill(tb *table, r connect.Row, p *plan) {
	texts := make([]string, len(tb.text))
	for i, at := range tb.text {
		texts[i] = text(r.Values[at])
	}
	var taken string
	p.pieces, taken = d.cut(texts)
	for i, c := range tb.t.Columns {
		if v := normal(r.Values[i]); v != "" && findable(c.Type) {
			p.find = append(p.find, token(c.Name, v))
		}
	}
	p.meta = make([]any, len(tb.keep))
	named := make([]any, 0, 2*len(tb.keep)+1)
	for i, at := range tb.keep {
		p.meta[i] = r.Values[at]
		if r.Values[at] != nil { // a new column without a value changes nothing
			named = append(named, tb.t.Columns[at].Name, text(r.Values[at]))
		}
	}
	p.next = state{moment: when(r), Pieces: len(p.pieces), Meta: hash(append(named, p.find)), Allowed: hash(p.access), Whole: true, Taken: taken}
	if d.cfg.Rights == RightsAccess {
		p.next.Item = text(r.Key[0])
	}
	p.next.Load = tb.mark
	for i, t := range p.pieces {
		h := textHash(t)
		if !p.old.Whole || (i+1)*hashLen > len(p.old.Hashes) || p.old.Hashes[i*hashLen:(i+1)*hashLen] != h {
			p.put = append(p.put, i)
		}
	}
	if p.next.Hashes = versionOf(p.pieces); len(p.pieces) > mostHashes && p.old.Whole && p.old.Hashes == p.next.Hashes {
		p.put = nil
	}
	p.patch = len(p.put) < len(p.pieces) && (p.old.Meta != p.next.Meta || p.old.Allowed != p.next.Allowed)
}

func (d *Dest) records(ctx context.Context, p *Place, ids []string) (map[string]Record, error) {
	recs, err := d.store.Records(ctx, p, ids)
	out := make(map[string]Record, len(recs))
	for _, r := range recs {
		out[r.ID] = r
	}
	return out, err
}

// write carries out plans that fit into memory together. A document that the embedding server or
// the store refuses is taken out, and refused says why.
func (d *Dest) write(ctx context.Context, tb *table, plans []*plan) (refused, err error) {
	var send []string
	for _, p := range plans {
		for _, i := range p.put {
			send = append(send, p.pieces[i])
		}
	}
	vecs, refused, err := d.embed.All(ctx, send)
	if err != nil {
		return nil, err
	}
	var good []*plan
	for _, p := range plans {
		p.vecs, vecs = vecs[:len(p.put)], vecs[len(p.put):]
		if slices.ContainsFunc(p.vecs, func(v []float32) bool { return v == nil }) {
			if err := d.takeOut(ctx, tb, p); err != nil {
				return nil, err
			}
			continue
		}
		good = append(good, p)
	}
	no, err := d.save(ctx, tb, good)
	return errors.Join(refused, no), err
}

// save writes embedded plans. When the store refuses the content, it finds the document at fault.
func (d *Dest) save(ctx context.Context, tb *table, plans []*plan) (refused, err error) {
	if len(plans) == 0 {
		return nil, nil
	}
	var pieces []Piece
	var open []Record
	for _, p := range plans {
		for n, i := range p.put {
			pieces = append(pieces, Piece{Doc: p.id, No: i, Text: p.pieces[i], Vector: p.vecs[n], Meta: p.meta, Access: p.access})
		}
		if len(p.put) > 0 {
			open = append(open, p.open())
		}
	}
	if len(open) > 0 {
		if err = d.store.PutRecords(ctx, tb.place, open); err == nil {
			err = d.store.Put(ctx, tb.place, pieces)
		}
	}
	if err == nil {
		err = d.finish(ctx, tb, plans)
	}
	if err == nil || !errors.Is(err, ErrContent) {
		return nil, err
	}
	if len(plans) == 1 {
		return err, d.takeOut(ctx, tb, plans[0])
	}
	half := len(plans) / 2
	a, err := d.save(ctx, tb, plans[:half])
	if err != nil {
		return nil, err
	}
	b, err := d.save(ctx, tb, plans[half:])
	return errors.Join(a, b), err
}

// takeOut removes a document whose newest version cannot be stored. The old text, perhaps with
// old rights, or half of each, must not stay visible until a person has looked.
func (d *Dest) takeOut(ctx context.Context, tb *table, p *plan) error {
	if most := max(p.old.Pieces, p.next.Pieces); most > 0 {
		if err := d.store.Drop(ctx, tb.place, []Drop{{Doc: p.id, To: most}}); err != nil {
			return err
		}
	}
	return d.store.PutRecords(ctx, tb.place, []Record{p.record(state{moment: p.old.moment}, p.find)})
}

// open is the record while pieces are written. After a crash it still names every piece that
// may exist, so that a deletion misses none.
func (p *plan) open() Record {
	find := slices.Clone(p.find)
	for _, f := range p.oldFind {
		if !slices.Contains(find, f) {
			find = append(find, f)
		}
	}
	return p.record(state{moment: p.old.moment, Pieces: max(p.old.Pieces, p.next.Pieces)}, find)
}

// finish changes what is next to the text, removes what is left over, and closes the records.
func (d *Dest) finish(ctx context.Context, tb *table, plans []*plan) error {
	var recs []Record
	var patches []Patch
	var drops []Drop
	var gone []string
	for _, p := range plans {
		if p.patch {
			patches = append(patches, Patch{Doc: p.id, Pieces: p.next.Pieces, Meta: p.meta, Access: p.access})
		}
		if p.old.Pieces > p.next.Pieces {
			drops = append(drops, Drop{Doc: p.id, From: p.next.Pieces, To: p.old.Pieces})
		}
		if p.remove {
			gone = append(gone, p.id)
		} else {
			recs = append(recs, p.record(p.next, p.find))
		}
	}
	if len(patches) > 0 {
		if err := d.store.Patch(ctx, tb.place, patches); err != nil {
			return err
		}
	}
	if len(drops) > 0 {
		if err := d.store.Drop(ctx, tb.place, drops); err != nil {
			return err
		}
	}
	if len(gone) > 0 {
		if err := d.store.DropRecords(ctx, tb.place, gone); err != nil {
			return err
		}
	}
	if len(recs) == 0 {
		return nil
	}
	return d.store.PutRecords(ctx, tb.place, recs)
}

// writeLong writes a document with more pieces than fit into memory with their embeddings.
func (d *Dest) writeLong(ctx context.Context, tb *table, p *plan) (refused, err error) {
	if err := d.store.PutRecords(ctx, tb.place, []Record{p.open()}); err != nil {
		return nil, err
	}
	for _, part := range Batches(p.put, piecesAtOnce) {
		send := make([]string, len(part))
		for n, i := range part {
			send[n] = p.pieces[i]
		}
		vecs, refused, err := d.embed.All(ctx, send)
		if err != nil {
			return nil, err
		}
		if refused != nil {
			return refused, d.takeOut(ctx, tb, p)
		}
		pieces := make([]Piece, len(part))
		for n, i := range part {
			pieces[n] = Piece{Doc: p.id, No: i, Text: p.pieces[i], Vector: vecs[n], Meta: p.meta, Access: p.access}
		}
		if err := d.store.Put(ctx, tb.place, pieces); errors.Is(err, ErrContent) {
			return err, d.takeOut(ctx, tb, p)
		} else if err != nil {
			return nil, err
		}
	}
	return nil, d.finish(ctx, tb, []*plan{p})
}

// versionOf lists the hashes of the pieces, or one hash of all when they are too many.
func versionOf(pieces []string) string {
	var hashes strings.Builder
	for _, t := range pieces {
		hashes.WriteString(textHash(t))
	}
	if len(pieces) <= mostHashes {
		return hashes.String()
	}
	all := sha256.Sum256([]byte(hashes.String()))
	return "all:" + base64.RawURLEncoding.EncodeToString(all[:])
}

func textHash(t string) string {
	sum := sha256.Sum256([]byte(t))
	return base64.RawURLEncoding.EncodeToString(sum[:8])
}
