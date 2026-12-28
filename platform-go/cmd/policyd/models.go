package main

import (
	"encoding/json"
	"net/http"

	"dcraft/platform/internal/access/toolguard"
)

// modelRoutes answers agentgateway about calls of language models. Its settings are in
// gateway/agentgateway/models.yaml. Both hooks refuse when policyd is away.
func modelRoutes(mux *http.ServeMux, g *toolguard.Guard) {
	mux.HandleFunc("POST /v1/models/request", func(w http.ResponseWriter, r *http.Request) { modelRequest(g, w, r) })
	mux.HandleFunc("POST /v1/models/usage", func(w http.ResponseWriter, r *http.Request) { modelUsage(g.Engine, w, r) })
	mux.HandleFunc("POST /v1/models/response", func(w http.ResponseWriter, r *http.Request) { modelResponse(g, w, r) })
}

// modelRequest is the extAuthz hook. The gateway sends on the body it gets back from here.
func modelRequest(g *toolguard.Guard, w http.ResponseWriter, r *http.Request) {
	var in struct {
		Who    map[string]any `json:"who"` // claims of the verified token
		Method string         `json:"method"`
		Path   string         `json:"path"`
		Body   string         `json:"body"`
	}
	if !read(w, r, &in) {
		return
	}
	body, checked, no := g.Prompt(in.Who, in.Method, in.Path, in.Body)
	reason := ""
	if no != nil {
		reason = no.Reason
	} else {
		reason = modelBudget(g.Engine, checked)
	}
	if reason != "" {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusForbidden)
		write(w, modelError(reason))
		return
	}
	write(w, map[string]string{"body": body, "checked": checked.String()})
}

type modelMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

type modelChoice struct {
	Message modelMessage `json:"message"`
}

// modelResponse is the webhook for answers. It also gets the parts of an answer that is
// sent in pieces; the gateway cannot replace text there, so Answer refuses instead of cleaning.
func modelResponse(g *toolguard.Guard, w http.ResponseWriter, r *http.Request) {
	var in struct {
		Body struct {
			Choices []modelChoice `json:"choices"`
		} `json:"body"`
	}
	if !read(w, r, &in) {
		return
	}
	texts := make([]string, len(in.Body.Choices))
	for i, c := range in.Body.Choices {
		texts[i] = c.Message.Content
	}
	clean, changed, no := g.Answer(r.Header.Get("X-Checked-Request"), texts)
	switch {
	case no != nil:
		raw, _ := json.Marshal(modelError(no.Reason))
		write(w, map[string]any{"action": map[string]any{"body": string(raw), "status_code": http.StatusForbidden, "reason": "refused by a rule"}})
	case changed:
		for i := range in.Body.Choices {
			in.Body.Choices[i].Message.Content = clean[i]
		}
		write(w, map[string]any{"action": map[string]any{"body": in.Body, "reason": "personal data was hidden"}})
	default:
		write(w, map[string]any{"action": map[string]any{"reason": "nothing to hide"}})
	}
}

// modelError has the form that the client libraries of model providers show to the user.
func modelError(reason string) map[string]any {
	return map[string]any{"error": map[string]any{"message": "Not allowed: " + reason, "type": "policy_refused", "code": "policy_refused"}}
}
