package okta

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/google/uuid"

	"dcraft/platform/internal/connect"
	"dcraft/platform/internal/connect/appkit"
)

var scopes = []string{"okta.users.read", "okta.groups.read", "okta.logs.read"}

// login signs in as a service app with a private key.
// https://developer.okta.com/docs/guides/implement-oauth-for-okta-serviceapp/main/
//
// Apps can be set to demand DPoP: each request then carries a proof, signed with a second key,
// that the token was given to us. https://developer.okta.com/docs/guides/dpop/oktaresourceserver/main/
type login struct {
	base, client, keyID string
	key                 *rsa.PrivateKey
	http                *http.Client

	mu    sync.Mutex
	token string
	until time.Time
	bound bool            // this token needs a proof with each request
	proof *rsa.PrivateKey // only for proofs, made when Okta asks for one
	nonce string
	skew  time.Duration // Okta's clock minus ours
}

func newLogin(base, client, keyID string, key *rsa.PrivateKey) *login {
	return &login{base: base, client: client, keyID: keyID, key: key, http: guarded()}
}

func (l *login) drop() {
	l.mu.Lock()
	l.token = ""
	l.mu.Unlock()
}

func (l *login) sign(ctx context.Context, r *http.Request) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.token == "" || time.Now().After(l.until) {
		if err := l.fetch(ctx, scopes); err != nil {
			if !lacksScope(err) {
				return err
			}
			return l.explain(ctx, err)
		}
	}
	if !l.bound {
		r.Header.Set("Authorization", "Bearer "+l.token)
		return nil
	}
	at := *r.URL
	at.RawQuery, at.Fragment = "", "" // RFC 9449, section 4.2: htu has no query
	sum := sha256.Sum256([]byte(l.token))
	proof, err := l.prove(r.Method, at.String(), map[string]any{"ath": base64.RawURLEncoding.EncodeToString(sum[:])})
	if err != nil {
		return err
	}
	r.Header.Set("Authorization", "DPoP "+l.token)
	r.Header.Set("DPoP", proof)
	return nil
}

// lacksScope says whether Okta refused what we asked for, not who we are.
func lacksScope(err error) bool {
	code := appkit.Code(err)
	return code == "invalid_scope" || code == "consent_required"
}

// explain finds out which scopes are missing, because Okta does not name them.
func (l *login) explain(ctx context.Context, refused error) error {
	defer func() { l.token = "" }() // it holds one scope only
	var missing []string
	for _, one := range scopes {
		err := l.fetch(ctx, []string{one})
		if lacksScope(err) {
			missing = append(missing, one)
		} else if err != nil {
			return err
		}
	}
	if len(missing) == 0 {
		return refused
	}
	return connect.Fatal(fmt.Errorf("the app in Okta was not granted %s", strings.Join(missing, ", ")))
}

// fetch gets a new token. The first answer to a request with a proof is a refusal that brings
// the nonce, which the next request must repeat.
func (l *login) fetch(ctx context.Context, want []string) error {
	at := l.base + "/oauth2/v1/token"
	for n := 1; ; n++ {
		now := time.Now().Add(l.skew)
		header := map[string]any{}
		if l.keyID != "" {
			header["kid"] = l.keyID
		}
		jwt, err := appkit.SignedJWT(l.key, "RS256", header, map[string]any{"aud": at, "iss": l.client, "sub": l.client,
			"jti": uuid.NewString(), "iat": now.Unix(), "exp": now.Add(5 * time.Minute).Unix()})
		if err != nil {
			return err
		}
		form := url.Values{"grant_type": {"client_credentials"}, "scope": {strings.Join(want, " ")},
			"client_assertion_type": {"urn:ietf:params:oauth:client-assertion-type:jwt-bearer"}, "client_assertion": {jwt}}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, at, strings.NewReader(form.Encode()))
		if err != nil {
			return errors.New("Okta: this is not a valid address")
		}
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("Accept", "application/json")
		if l.proof != nil {
			extra := map[string]any{}
			if l.nonce != "" {
				extra["nonce"] = l.nonce
			}
			proof, err := l.prove(http.MethodPost, at, extra)
			if err != nil {
				return err
			}
			req.Header.Set("DPoP", proof)
		}
		res, err := l.http.Do(req)
		if err != nil {
			var outer *url.Error
			if errors.As(err, &outer) {
				err = outer.Err // the outer one repeats the address
			}
			return fmt.Errorf("Okta cannot be reached to sign in: %w", err)
		}
		body, err := io.ReadAll(io.LimitReader(res.Body, 1<<20))
		res.Body.Close()
		if err != nil {
			return errors.New("the sign-in answer of Okta broke off")
		}
		before := l.skew
		if at, err := http.ParseTime(res.Header.Get("Date")); err == nil {
			l.skew = time.Until(at)
		}
		var got struct {
			AccessToken string `json:"access_token"`
			TokenType   string `json:"token_type"`
			ExpiresIn   int64  `json:"expires_in"`
			Error       string `json:"error"`
			ErrorCode   string `json:"errorCode"` // of answers that do not come from the sign-in itself
		}
		bad := json.Unmarshal(body, &got)
		if res.StatusCode == http.StatusOK {
			if bad != nil || got.AccessToken == "" {
				return connect.Fatal(errors.New("the sign-in answer of Okta holds no access token"))
			}
			l.bound = strings.EqualFold(got.TokenType, "DPoP")
			if l.bound && l.proof == nil {
				return connect.Fatal(errors.New("Okta gave a token that needs a proof, but none was sent"))
			}
			life := time.Duration(got.ExpiresIn) * time.Second
			if life <= 0 {
				life = 30 * time.Minute // Okta says one hour, for all service apps
			}
			l.token, l.until = got.AccessToken, time.Now().Add(life-min(life/5, 5*time.Minute))
			return nil
		}
		if n < 4 && res.StatusCode < 500 {
			nonce := res.Header.Get("DPoP-Nonce")
			switch {
			case got.Error == "use_dpop_nonce" && nonce != "" && nonce != l.nonce:
				l.nonce = nonce // Okta changes it every 24 hours
				continue
			case got.Error == "invalid_dpop_proof" && l.proof == nil:
				// This is how Okta says that the app demands proofs, see the client of its Go SDK.
				if l.proof, err = rsa.GenerateKey(rand.Reader, 2048); err != nil {
					return err
				}
				continue
			case (l.skew - before).Abs() > 30*time.Second:
				continue // our clock was wrong, and only now we know by how much
			}
		}
		return &appkit.StatusError{System: "Okta", Method: http.MethodPost, Path: "/oauth2/v1/token", Status: res.StatusCode,
			Code: short(got.Error, got.ErrorCode), Limit: res.StatusCode == http.StatusTooManyRequests}
	}
}

// short keeps a reason only if it is one word, because free text may repeat values.
func short(words ...string) string {
	for _, w := range words {
		if w != "" && len(w) <= 60 && !strings.ContainsFunc(w, func(r rune) bool {
			return r != '_' && (r < '0' || r > '9') && (r < 'a' || r > 'z') && (r < 'A' || r > 'Z')
		}) {
			return w
		}
	}
	return ""
}

func (l *login) prove(method, at string, extra map[string]any) (string, error) {
	claims := map[string]any{"htm": method, "htu": at, "iat": time.Now().Add(l.skew).Unix(), "jti": uuid.NewString()}
	for k, v := range extra {
		claims[k] = v
	}
	jwk := map[string]any{"kty": "RSA", "n": base64.RawURLEncoding.EncodeToString(l.proof.N.Bytes()),
		"e": base64.RawURLEncoding.EncodeToString(big.NewInt(int64(l.proof.E)).Bytes())}
	return appkit.SignedJWT(l.proof, "RS256", map[string]any{"typ": "dpop+jwt", "jwk": jwk}, claims)
}

// guarded is a client for the sign-in alone. The one of appkit does not hand out the headers of
// a refusal, and the nonce is in one of them. It has the same protection: every connection is
// checked when it is made, so no name and no redirect leads into a private network.
func guarded() *http.Client {
	plain := &net.Dialer{Timeout: 15 * time.Second}
	checked := &net.Dialer{Timeout: 15 * time.Second, Control: func(_, address string, _ syscall.RawConn) error {
		at, err := netip.ParseAddrPort(address)
		if err != nil || !appkit.Public(at.Addr()) {
			return appkit.ErrInternal
		}
		return nil
	}}
	return &http.Client{Timeout: time.Minute,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		Transport: &http.Transport{
			Proxy: nil, // a proxy would connect for us, without the check
			DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
				if host, _, err := net.SplitHostPort(addr); err == nil {
					// CheckURL accepts http only for hosts that the operator of this service opened.
					if _, err := appkit.CheckURL("http://" + net.JoinHostPort(host, "80")); err == nil {
						return plain.DialContext(ctx, network, addr)
					}
				}
				return checked.DialContext(ctx, network, addr)
			},
			TLSClientConfig: &tls.Config{MinVersion: tls.VersionTLS12}, ForceAttemptHTTP2: true,
			TLSHandshakeTimeout: 15 * time.Second, IdleConnTimeout: time.Minute,
		}}
}
