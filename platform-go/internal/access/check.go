package access

import (
	"encoding/json"
	"net/http"

	"dcraft/platform/internal/contract"
	"dcraft/platform/internal/policy"
)

const (
	maxCheckBody = 16 << 20
	maxQuestions = 5000
)

type checkRequest struct {
	BankID    *string             `json:"bank_id"`
	Modules   []string            `json:"modules"`
	Questions []contract.Question `json:"questions"`
}

// CheckHandler answers many questions at once without recording them, for trying a rule and
// for reports. A policy service belongs to one customer, so it refuses questions of another.
func CheckHandler(e *policy.Engine) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var in checkRequest
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxCheckBody)).Decode(&in); err != nil {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		s := StateFor(w, e, in.BankID)
		if s == nil {
			return
		}
		if len(in.Questions) > maxQuestions {
			http.Error(w, "too many questions", http.StatusRequestEntityTooLarge)
			return
		}
		if len(in.Modules) == 0 {
			in.Modules = []string{contract.ModuleAccess}
		}
		answers := make([]contract.Answer, 0, len(in.Questions))
		for _, q := range in.Questions {
			a := e.Check(q, in.Modules...)
			a.Masks = StrictestMasks(a.Masks)
			answers = append(answers, a)
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"etag": s.ETag, "answers": answers})
	}
}

// StateFor returns the rules, or answers the request itself and returns nil when there are none or
// when they belong to another customer.
func StateFor(w http.ResponseWriter, e *policy.Engine, bankID *string) *policy.State {
	s := e.State()
	switch {
	case s == nil:
		http.Error(w, "no rules loaded", http.StatusServiceUnavailable)
		return nil
	case value(s.BankID) != value(bankID):
		http.Error(w, "this policy service belongs to another customer", http.StatusConflict)
		return nil
	}
	return s
}

func value(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}
