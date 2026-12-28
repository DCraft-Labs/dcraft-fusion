package main

import (
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"

	"dcraft/platform/internal/access"
	"dcraft/platform/internal/access/toolguard"
	"dcraft/platform/internal/cost"
	"dcraft/platform/internal/policy"
)

func callersOf(e *policy.Engine, checked toolguard.Checked) []cost.Caller {
	state := e.State()
	if state == nil || checked.Model == "" {
		return nil
	}
	found := access.Callers(state, access.ClaimsFrom(checked.Who))
	out := make([]cost.Caller, len(found))
	for i, c := range found {
		out[i] = cost.Caller{Who: c.Who, OnBehalfOf: c.OnBehalfOf}
	}
	return out
}

// modelBudget says why a budget refuses this call, or "".
func modelBudget(e *policy.Engine, checked toolguard.Checked) string {
	return cost.ModelRefusal(e, checked.Model, callersOf(e, checked))
}

// modelUsage takes the access log of the model gateway, which says after each call how many tokens
// it used. The settings are in gateway/agentgateway/models.yaml. It holds no prompt and no answer.
func modelUsage(e *policy.Engine, w http.ResponseWriter, r *http.Request) {
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBody))
	if err != nil {
		http.Error(w, "too large", http.StatusRequestEntityTooLarge)
		return
	}
	records, err := cost.ReadLog(raw)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	for _, v := range records {
		text, _ := v["usage.checked"].(string)
		var checked toolguard.Checked
		if whole, err := base64.StdEncoding.DecodeString(text); err != nil || json.Unmarshal(whole, &checked) != nil {
			continue
		}
		number := func(name string) int64 { n, _ := v[name].(int64); return max(n, 0) }
		used := cost.Tokens{Input: number("usage.input"), Cached: number("usage.cached"), Output: number("usage.output")}
		if used != (cost.Tokens{}) { // a call that failed used none
			cost.ChargeModel(e, checked.Model, callersOf(e, checked), used)
		}
	}
	w.Header().Set("Content-Type", "application/x-protobuf") // the empty answer means that all was taken
}
