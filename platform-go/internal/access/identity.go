package access

import (
	"dcraft/platform/internal/policy"
)

// Claims are the parts of a verified token that say who is calling. Fill them only from a
// token the gateway has checked, never from a header.
type Claims struct {
	Subject       string   // sub
	Client        string   // azp or client_id: the application that asked for the token
	Actors        []string // act.sub, then the actors behind it
	Email         string
	EmailVerified bool
	Groups        []string // groups of the subject, as the sign-in service wrote them
}

// Caller is one agent or person to check, and the person it acts for.
type Caller struct{ Who, OnBehalfOf string }

// ClaimsFrom reads the claims from decoded JSON, such as gateway metadata.
func ClaimsFrom(m map[string]any) Claims {
	text := func(key string) string { s, _ := m[key].(string); return s }
	c := Claims{Subject: text("sub"), Client: text("azp"), Email: text("email")}
	if c.Client == "" {
		c.Client = text("client_id")
	}
	c.EmailVerified, _ = m["email_verified"].(bool)
	groups, _ := m["groups"].([]any)
	for _, g := range groups {
		if name, ok := g.(string); ok {
			c.Groups = append(c.Groups, name)
		}
	}
	for next, present := m["act"]; present && next != nil; {
		// An actor we cannot read stays in the list without a name, so the call is refused.
		act, _ := next.(map[string]any)
		sub, _ := act["sub"].(string)
		c.Actors = append(c.Actors, sub)
		next, present = act["act"]
	}
	return c
}

// Callers turns token claims into the callers that must all be allowed. It is empty when the
// token names nobody.
//
//   - "act" (RFC 8693) names the agent, and "sub" the person it acts for.
//   - Otherwise a person's token fetched by an application is that application acting for the
//     person. An application that is not a registered agent resolves to nobody and is refused.
//   - An agent's own token stands for the agent alone.
func Callers(s *policy.State, c Claims) []Caller {
	if c.Subject == "" {
		return nil
	}
	self := s.Resolve(c.Subject)
	if !self.Known && !self.Off && c.EmailVerified && c.Email != "" {
		self = s.Resolve(c.Email)
		if self.Agent { // an e-mail address must not turn a person into an agent
			self = policy.Identity{}
		}
	}
	subject := c.Subject
	if self.Known {
		subject = self.Key
	}
	if len(c.Actors) > 0 {
		out := make([]Caller, 0, len(c.Actors))
		for _, a := range c.Actors {
			out = append(out, Caller{Who: "agent:" + a, OnBehalfOf: subject})
		}
		return out
	}
	if self.Agent || c.Client == "" {
		return []Caller{{Who: subject}}
	}
	return []Caller{{Who: "agent:" + c.Client, OnBehalfOf: subject}}
}

// Person is Callers for the SQL gateway, where people also use BI tools that are not agents:
// a person's token fetched by an application that was never registered stands for the person. One
// that was registered and then disabled stays that agent, and is refused.
func Person(s *policy.State, c Claims) []Caller {
	callers := Callers(s, c)
	if len(c.Actors) == 0 && len(callers) == 1 && callers[0].OnBehalfOf != "" {
		if app := s.Resolve(callers[0].Who); !app.Known && !app.Off {
			return []Caller{{Who: callers[0].OnBehalfOf}}
		}
	}
	return callers
}
