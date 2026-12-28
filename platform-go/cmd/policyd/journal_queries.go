package main

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"strings"

	"dcraft/platform/internal/access"
	"dcraft/platform/internal/access/journal"
	"dcraft/platform/internal/contract"
	"dcraft/platform/internal/policy"
	"dcraft/platform/internal/residency"
)

// logQueries notes every query that QueryFlux asks about: one entry with all its tables and the
// strictest answer. It reads the question and the answer that was really sent.
func logQueries(e *policy.Engine, next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !calls.On() {
			next(w, r)
			return
		}
		asked, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBody))
		if err != nil {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		r.Body = io.NopCloser(bytes.NewReader(asked))
		copied := &copyWriter{ResponseWriter: w}
		next(copied, r)
		if c, ok := queryCall(e, asked, copied.sent.Bytes()); ok {
			calls.Add(c)
		}
	}
}

type copyWriter struct {
	http.ResponseWriter
	sent bytes.Buffer
}

func (w *copyWriter) Write(b []byte) (int, error) {
	w.sent.Write(b)
	return w.ResponseWriter.Write(b)
}

var strictness = map[string]int{"allow": 0, "mask": 1, "filter": 2, "deny": 3}

func queryCall(e *policy.Engine, asked, sent []byte) (journal.Call, bool) {
	var in accessRequest
	var out struct {
		Result struct {
			Resources []accessDecision `json:"resources"`
		} `json:"result"`
	}
	if json.Unmarshal(asked, &in) != nil || json.Unmarshal(sent, &out) != nil {
		return journal.Call{}, false // the question was refused as unreadable
	}
	state := e.State()
	var callers []access.Caller
	if state != nil {
		callers = in.Input.Identity.callers(state)
	}
	engine, _ := engineOf(in.Input.Context.Engine)
	call := journal.Answer(state, callers, contract.Answer{Decision: "allow"})
	call.Action, call.Engine = "query", engine
	if state != nil {
		call.Engine = residency.PlaceOf(state, engine, in.Input.Context.ClusterGroup)
	}
	for i, d := range out.Result.Resources {
		if i >= len(in.Input.Action.Resources) {
			break
		}
		table := in.Input.Action.Resources[i]
		ref := strings.ToLower(strings.Trim(table.Schema+"."+table.Table, "."))
		call.Tables = append(call.Tables, ref)
		// The answer to QueryFlux does not name the rule. Asking again records nothing.
		one := contract.Answer{}
		if len(callers) > 0 {
			one = decideTable(e.Check, state, in.Input.Context.Engine, in.Input.Context.ClusterGroup, table, callers)
		}
		// What was sent counts, should the rules have changed in between.
		switch really := decisionOf(d); {
		case really != one.Decision:
			one = contract.Answer{Decision: really, Reason: d.Reason}
		case one.Reason == "":
			one.Reason = d.Reason
		}
		found := journal.Answer(state, callers, one)
		if strictness[found.Decision] > strictness[call.Decision] || (call.Reason == "" && found.Decision == call.Decision) {
			call.Decision, call.Reason, call.Policy = found.Decision, found.Reason, found.Policy
		}
	}
	return call, true
}

func decisionOf(d accessDecision) string {
	switch {
	case !d.Allow:
		return "deny"
	case len(d.RowFilters) > 0:
		return "filter"
	case len(d.ColumnMasks) > 0:
		return "mask"
	}
	return "allow"
}
