package search

import (
	"context"
	"net/http"
	"strings"

	"dcraft/platform/internal/connect/vectors"
)

// Try asks as somebody else, for the people who look after a collection. It returns which
// documents would be shown, never their text. The access rules of the platform are about a
// token, so they are not part of it.
type Try struct {
	Collection *Collection `json:"collection"`
	Next       bool        `json:"next"` // the second copy, while the model changes
	Person
	Question string `json:"question"`
	Limit    int    `json:"limit"`
}

// Person is who a question is asked for.
type Person struct {
	Email  string   `json:"email"`
	Groups []string `json:"groups"`
}

func (p Person) principals() []vectors.Principal {
	own := []string{vectors.Anyone}
	if mail := strings.ToLower(strings.TrimSpace(p.Email)); mail != "" {
		own = append(own, "user:"+mail)
		if at := strings.LastIndex(mail, "@"); at >= 0 {
			own = append(own, "domain:"+mail[at+1:])
		}
	}
	for _, g := range p.Groups {
		if g = strings.ToLower(strings.TrimSpace(g)); g != "" {
			own = append(own, "group:"+g)
		}
	}
	return []vectors.Principal{{Email: p.Email, Own: own}}
}

type Tried struct {
	Documents []string `json:"documents"` // the best first, each one once
	Held      int      `json:"held_back"`
	Words     bool     `json:"words_searched"`
	Note      string   `json:"note"`
	Model     string   `json:"model"`
}

func (s *Service) Try(ctx context.Context, in Try) (*Tried, error) {
	if in.Collection == nil || strings.TrimSpace(in.Question) == "" || len(in.Question) > mostQuestion || in.Limit < 1 || in.Limit > mostHits {
		return nil, fault(http.StatusBadRequest, "a question and a limit between 1 and %d are needed", mostHits)
	}
	ctx, stop := context.WithTimeout(ctx, patience)
	defer stop()
	r, done, err := s.Catalog.Reader(ctx, in.Collection, in.Next)
	if err != nil {
		// The person who asks looks after this collection, so the reason helps. It has no contents.
		return nil, fault(http.StatusUnprocessableEntity, "%s", err)
	}
	defer done()
	out, err := try(ctx, r, in.Person, in.Question, in.Limit)
	if err != nil {
		return nil, fault(http.StatusUnprocessableEntity, "%s", err)
	}
	return out, nil
}

// try finds documents. Several pieces of one document count once.
func try(ctx context.Context, r *vectors.Reader, p Person, question string, limit int) (*Tried, error) {
	found, err := r.Search(ctx, vectors.Ask{Question: question, Principals: p.principals(), Limit: 3 * limit})
	if err != nil {
		return nil, err
	}
	out := &Tried{Documents: []string{}, Held: found.Held, Words: found.Words, Note: found.Note, Model: r.Model()}
	seen := map[string]bool{}
	for _, h := range found.Hits {
		if name := docName(r, h); !seen[h.Doc] && len(out.Documents) < limit {
			seen[h.Doc] = true
			out.Documents = append(out.Documents, name)
		}
	}
	return out, nil
}

func docName(r *vectors.Reader, h vectors.Hit) string {
	if key := r.Key(h); key != "" {
		return key
	}
	return h.Doc
}
