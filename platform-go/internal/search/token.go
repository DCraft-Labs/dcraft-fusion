// Package search answers questions about the documents in a vector store. Who may see what is
// decided here, for a caller with a checked sign-in token, and nobody can switch that off.
package search

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"
)

// Only keys that the sign-in service alone can sign with. A shared secret or "none" is refused.
var signatures = []jose.SignatureAlgorithm{jose.RS256, jose.RS384, jose.RS512, jose.PS256, jose.PS384, jose.PS512,
	jose.ES256, jose.ES384, jose.ES512, jose.EdDSA}

const (
	keysFresh = 10 * time.Minute // then they are read again
	keysWait  = 15 * time.Second // at least this long between two readings
	keysOld   = time.Hour        // when they cannot be read for so long, nobody gets in
)

// Tokens checks sign-in tokens.
type Tokens struct {
	Issuer, Audience string
	KeysURL          string // empty: the issuer says where they are
	HTTP             *http.Client

	mu    sync.Mutex
	keys  jose.JSONWebKeySet
	read  time.Time // last success
	tried time.Time
}

var (
	errToken = errors.New("the sign-in token is missing, not valid or not meant for this service")
	errKeys  = errors.New("the keys of the sign-in service cannot be read, so nobody can be let in")
)

// Check returns the claims of a token that is signed by the issuer, meant for us and still valid.
func (t *Tokens) Check(ctx context.Context, header string) (map[string]any, error) {
	kind, raw, _ := strings.Cut(header, " ")
	if !strings.EqualFold(kind, "Bearer") || raw == "" || len(raw) > 16<<10 {
		return nil, errToken
	}
	token, err := jwt.ParseSigned(strings.TrimSpace(raw), signatures)
	if err != nil || len(token.Headers) != 1 {
		return nil, errToken
	}
	keys, err := t.find(ctx, token.Headers[0].KeyID)
	if err != nil {
		return nil, err
	}
	for _, k := range keys {
		var known jwt.Claims
		all := map[string]any{}
		if token.Claims(k, &known, &all) != nil {
			continue
		}
		if known.Expiry == nil || known.Subject == "" ||
			known.Validate(jwt.Expected{Issuer: t.Issuer, AnyAudience: jwt.Audience{t.Audience}}) != nil {
			return nil, errToken
		}
		return all, nil
	}
	return nil, errToken
}

// find returns the public keys that may have signed a token.
func (t *Tokens) find(ctx context.Context, id string) ([]jose.JSONWebKey, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	pick := func() (out []jose.JSONWebKey) {
		for _, k := range t.keys.Keys {
			if (id == "" || k.KeyID == id) && k.IsPublic() && k.Use != "enc" {
				out = append(out, k)
			}
		}
		return out
	}
	found := pick()
	if (len(found) == 0 || time.Since(t.read) > keysFresh) && time.Since(t.tried) > keysWait {
		t.tried = time.Now()
		keys, err := t.load(ctx)
		if err == nil {
			t.keys, t.read = keys, time.Now()
			found = pick()
		} else if time.Since(t.read) > keysOld {
			return nil, fmt.Errorf("%w: %w", errKeys, err)
		}
	}
	if time.Since(t.read) > keysOld {
		return nil, errKeys
	}
	return found, nil
}

func (t *Tokens) load(ctx context.Context) (keys jose.JSONWebKeySet, err error) {
	from := t.KeysURL
	if from == "" {
		var about struct {
			Issuer string `json:"issuer"`
			Keys   string `json:"jwks_uri"`
		}
		if err := t.get(ctx, strings.TrimRight(t.Issuer, "/")+"/.well-known/openid-configuration", &about); err != nil {
			return keys, err
		}
		if about.Issuer != t.Issuer || about.Keys == "" {
			return keys, errors.New("the sign-in service describes another issuer than the one in the settings")
		}
		from = about.Keys
	}
	return keys, t.get(ctx, from, &keys)
}

func (t *Tokens) get(ctx context.Context, url string, out any) error {
	ctx, stop := context.WithTimeout(ctx, 10*time.Second)
	defer stop()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	client := t.HTTP
	if client == nil {
		client = http.DefaultClient
	}
	res, err := client.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return fmt.Errorf("%s answered %s", req.URL.Host, res.Status)
	}
	return json.NewDecoder(io.LimitReader(res.Body, 1<<20)).Decode(out)
}
