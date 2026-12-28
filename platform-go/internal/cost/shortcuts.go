package cost

import (
	"cmp"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"dcraft/platform/internal/contract"
	"dcraft/platform/internal/cp"
	"dcraft/platform/internal/policy"
	"dcraft/platform/internal/shortcut"
)

// shortcutOptions are part of the settings of the cost module. Both are off until somebody switches them on.
type shortcutOptions struct {
	Reuse struct {
		On      bool `json:"on"`
		Minutes int  `json:"minutes"`
		Shared  bool `json:"shared"` // also between users
	} `json:"reuse"`
	Move struct {
		Mode     string `json:"mode"` // off | watch | on
		MaxBytes int64  `json:"max_bytes"`
	} `json:"move"`
}

const (
	compareEvery = time.Hour // of one query, while it is not approved
	stayOnTrino  = 20        // of an approved query, one run in so many stays and is compared
	mostShapes   = 5000      // that are followed between two exchanges with the control plane
	tellEvery    = 10 * time.Second
	defaultMove  = 1 << 30
)

// changing are the words with which a query can give another answer though its tables did not change.
var changing = wordSet(`now current_date current_time current_timestamp localtime localtimestamp current_user current_catalog
	current_schema current_path current_groups random rand uuid shuffle tablesample for table system typeof version`)

// moveRow is what happened to one query, without its literals, since the last exchange.
type moveRow struct {
	Print     string          `json:"fingerprint"`
	Shape     string          `json:"sql_shape"`
	Runs      int64           `json:"runs"`
	Could     int64           `json:"could_move"` // runs that DuckDB could have taken over
	Moved     int64           `json:"moved"`
	FellBack  int64           `json:"fell_back"`
	Same      int64           `json:"same"`
	Different int64           `json:"different"`
	Unclear   int64           `json:"unclear"`
	Reused    int64           `json:"reused"`
	SavedUSD  float64         `json:"saved_usd"`
	CouldUSD  float64         `json:"could_save_usd"`
	Why       string          `json:"reason"`     // why it stays on Trino, the newest one
	Differs   string          `json:"difference"` // the newest one
	Columns   json.RawMessage `json:"result_columns,omitempty"`
	TrinoMS   int64           `json:"trino_ms"`
	DuckMS    int64           `json:"duckdb_ms"`
}

type shortcutStore struct {
	mu       sync.Mutex
	rows     map[string]*moveRow
	compared map[string]time.Time
	turn     map[string]int
	approved map[string]json.RawMessage // columns that Trino gave
	problem  *string                    // nil: nothing new
	heard    bool
}

var shortcuts = &shortcutStore{rows: map[string]*moveRow{}, compared: map[string]time.Time{}, turn: map[string]int{}}

// SameRules reports why the rules or places of two engines differ for a query, or "".
type SameRules func(state *policy.State, tables []string) string

// ShortcutRoutes adds what the service in front of Trino asks. See internal/shortcut.
func ShortcutRoutes(mux *http.ServeMux, e *policy.Engine, same SameRules) {
	mux.HandleFunc("POST /v1/shortcuts/plan", func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			SQL     string `json:"sql"`
			Catalog string `json:"catalog"`
		}
		if state := ready(w, r, e, &in); state != nil {
			reply(w, shortcuts.plan(state, in.SQL, in.Catalog, same, time.Now()))
		}
	})
	mux.HandleFunc("POST /v1/shortcuts/tell", func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Events []shortcut.Event `json:"events"`
		}
		if ready(w, r, e, &in) != nil {
			shortcuts.tell(in.Events)
			w.WriteHeader(http.StatusNoContent)
		}
	})
}

func shortcutsOf(state *policy.State) (o shortcutOptions) {
	var all struct {
		Shortcuts shortcutOptions `json:"shortcuts"`
	}
	if raw := state.Options[contract.ModuleCost]; len(raw) == 0 || json.Unmarshal(raw, &all) != nil {
		return o
	}
	o = all.Shortcuts
	o.Reuse.Minutes = min(max(o.Reuse.Minutes, 1), int(shortcut.MaxKept/time.Minute))
	if o.Move.MaxBytes <= 0 {
		o.Move.MaxBytes = defaultMove
	}
	return o
}

func (s *shortcutStore) plan(state *policy.State, sql, catalog string, same SameRules, now time.Time) (out shortcut.Plan) {
	o := shortcutsOf(state)
	move := o.Move.Mode == contract.ModeWatch || o.Move.Mode == "on"
	if !o.Reuse.On && !move {
		return out
	}
	tables, fixed := lakeTables(readOptions(state).of("trino"), sql, catalog)
	if len(tables) == 0 {
		return out
	}
	est := estimates.estimate(state, "trino", sql)
	out.Print, out.Tables, out.Fixed = est.print(), tables, fixed
	if o.Reuse.On && fixed {
		out.ReuseSeconds, out.ReuseShared = o.Reuse.Minutes*60, o.Reuse.Shared
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	row := s.row(out.Print, sql)
	if row == nil {
		return out
	}
	row.Runs++
	if est.USD != nil && est.bounded() {
		out.ReuseUSD = *est.USD
	}
	if !move {
		return out
	}
	less, why := cheaper(state, est, sql, o.Move.MaxBytes)
	if !fixed {
		why = "its answer depends on more than its tables, such as the time"
	}
	if row.Why = cmp.Or(why, same(state, tables)); row.Why != "" {
		return out
	}
	out.Move, out.MoveUSD = "watch", less
	if columns := s.approved[out.Print]; columns != nil && o.Move.Mode == "on" {
		if s.turn[out.Print]++; s.turn[out.Print]%stayOnTrino != 0 {
			out.Move, out.Columns = "move", columns
			return out
		}
	} else if now.Sub(s.compared[out.Print]) < compareEvery {
		return out
	}
	s.compared[out.Print] = now
	out.Move = "compare"
	return out
}

// cheaper says what DuckDB would save, or why it may not take the query. Both are judged by the most they could read.
func cheaper(state *policy.State, trino *Estimate, sql string, most int64) (less float64, why string) {
	duck := estimates.estimate(state, "duckdb", sql)
	switch {
	case !trino.bounded() || !duck.bounded():
		return 0, "its size is not known"
	case *duck.Bytes > most:
		return 0, "it reads more than the limit for DuckDB"
	case trino.USD == nil || duck.USD == nil:
		return 0, "a price per TB is missing for Trino or DuckDB"
	case *duck.USD >= *trino.USD:
		return 0, "it is not cheaper on DuckDB"
	}
	return *trino.USD - *duck.USD, ""
}

// lakeTables names every table of a query as schema.table, or none when one cannot be told for sure.
func lakeTables(o engineOptions, sql, catalog string) (names []string, fixed bool) {
	tokens, closed := tokenize(sql, syntax{})
	a, err := analyze(tokens, closed, false, today, func([]string) (bool, func(string) bool) { return false, nil })
	if err != nil || len(a.Notes) > 0 || a.None != "" {
		return nil, false
	}
	catalogs := o.LakeCatalogs
	if len(catalogs) == 0 {
		catalogs = []string{"iceberg"}
	}
	for _, sc := range a.Scans {
		ref, in := sc.Ref, catalog
		if len(ref) == 3 {
			ref, in = ref[1:], ref[0]
		}
		if len(ref) != 2 || !slices.ContainsFunc(catalogs, func(c string) bool { return strings.EqualFold(c, in) }) || ref[0] == "information_schema" || strings.Contains(ref[1], "$") {
			return nil, false
		}
		if name := ref[0] + "." + ref[1]; !slices.Contains(names, name) {
			names = append(names, name)
		}
	}
	return names, !slices.ContainsFunc(tokens, func(t token) bool { return t.kind == word && changing[t.text] })
}

// row is nil when too many different queries came since the last exchange.
func (s *shortcutStore) row(print, sql string) *moveRow {
	row := s.rows[print]
	if row == nil && len(s.rows) < mostShapes {
		row = &moveRow{Print: print}
		if sql != "" {
			tokens, _ := tokenize(sql, syntax{})
			row.Shape, _ = shapeOf(tokens)
			row.Shape = row.Shape[:min(len(row.Shape), 20_000)]
		}
		s.rows[print] = row
	}
	return row
}

func (s *shortcutStore) tell(events []shortcut.Event) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.heard = true
	for _, e := range events {
		if e.Kind == "problem" || e.Kind == "fine" {
			why := e.Why
			s.problem = &why
			continue
		}
		row := s.row(e.Print, "")
		if e.Kind == "different" {
			delete(s.approved, e.Print) // at once, not only after the next exchange
			if row == nil {
				row = &moveRow{Print: e.Print}
				s.rows[e.Print] = row
			}
		}
		if row == nil {
			continue
		}
		switch e.Kind {
		case "reused":
			row.Reused++
			row.SavedUSD += e.USD
		case "moved":
			row.Moved++
			row.SavedUSD += e.USD
			row.DuckMS = e.DuckMS
		case "fell_back":
			row.FellBack++
			row.Differs = e.Why
		case "stays":
			row.Why = e.Why
		case "could":
			row.Could++
			row.CouldUSD += e.USD
			row.Why = ""
		case "same":
			row.Same++
			row.Columns, row.TrinoMS, row.DuckMS = e.Columns, e.TrinoMS, e.DuckMS
		case "different":
			row.Different++
			row.Differs = e.Why
		case "unclear":
			row.Unclear++
		}
	}
}

// keep exchanges what happened for the list of queries that may move.
func (s *shortcutStore) keep(ctx context.Context, client *cp.Client, bankID *string) {
	t := time.NewTicker(tellEvery)
	defer t.Stop()
	for {
		if err := s.sync(ctx, client, bankID); err != nil && ctx.Err() == nil {
			slog.Warn("reporting what the shortcuts did", "err", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

func (s *shortcutStore) sync(ctx context.Context, client *cp.Client, bankID *string) error {
	s.mu.Lock()
	sent, problem, heard := s.rows, s.problem, s.heard
	if !heard && len(sent) == 0 { // the service is not in use
		s.mu.Unlock()
		return nil
	}
	s.rows, s.problem, s.heard = map[string]*moveRow{}, nil, false
	s.mu.Unlock()

	rows := make([]*moveRow, 0, len(sent))
	for _, r := range sent {
		rows = append(rows, r)
	}
	var out struct {
		Approved map[string]json.RawMessage `json:"approved"`
	}
	_, err := client.Do(ctx, http.MethodPost, "/cost/shortcuts", nil,
		map[string]any{"bank_id": bankID, "rows": rows, "problem": problem}, &out)
	s.mu.Lock()
	defer s.mu.Unlock()
	if err != nil { // what is added up twice after a lost answer are only counters for a report
		for print, old := range sent {
			if row := s.rows[print]; row != nil {
				row.add(old)
			} else {
				s.rows[print] = old
			}
		}
		s.problem, s.heard = cmp.Or(s.problem, problem), true
		return err
	}
	for print, row := range s.rows { // found different while this was on its way
		if row.Different > 0 {
			delete(out.Approved, print)
		}
	}
	s.approved = out.Approved
	if len(s.compared) > 4*mostShapes {
		clear(s.compared)
		clear(s.turn)
	}
	return nil
}

func (r *moveRow) add(old *moveRow) {
	r.Runs, r.Could, r.Moved, r.FellBack = r.Runs+old.Runs, r.Could+old.Could, r.Moved+old.Moved, r.FellBack+old.FellBack
	r.Same, r.Different, r.Unclear, r.Reused = r.Same+old.Same, r.Different+old.Different, r.Unclear+old.Unclear, r.Reused+old.Reused
	r.SavedUSD, r.CouldUSD = r.SavedUSD+old.SavedUSD, r.CouldUSD+old.CouldUSD
	r.Shape, r.Why, r.Differs = cmp.Or(r.Shape, old.Shape), cmp.Or(r.Why, old.Why), cmp.Or(r.Differs, old.Differs)
	r.TrinoMS, r.DuckMS = cmp.Or(r.TrinoMS, old.TrinoMS), cmp.Or(r.DuckMS, old.DuckMS)
	if r.Columns == nil {
		r.Columns = old.Columns
	}
}
