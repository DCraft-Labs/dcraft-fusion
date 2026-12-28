package appkit

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"net/http"
	"net/url"
	"sync"
	"time"

	"dcraft/platform/internal/connect"
)

// Token keeps a bearer token until shortly before it ends.
type Token struct {
	Fetch func(ctx context.Context) (string, time.Duration, error)

	mu    sync.Mutex
	value string
	until time.Time
}

func (t *Token) Get(ctx context.Context) (string, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.value != "" && time.Now().Before(t.until) {
		return t.value, nil
	}
	value, life, err := t.Fetch(ctx)
	if err != nil {
		return "", err
	}
	if value == "" {
		return "", connect.Fatal(errors.New("the sign-in answer holds no access token"))
	}
	if life <= 0 {
		life = 30 * time.Minute
	}
	t.value, t.until = value, time.Now().Add(life-min(life/5, 5*time.Minute))
	return value, nil
}

func (t *Token) Drop() {
	t.mu.Lock()
	t.value = ""
	t.mu.Unlock()
}

// Use signs the client's requests with this token.
func (t *Token) Use(c *Client) {
	c.Refused = t.Drop
	c.Sign = func(ctx context.Context, r *http.Request) error {
		value, err := t.Get(ctx)
		if err == nil {
			r.Header.Set("Authorization", "Bearer "+value)
		}
		return err
	}
}

// Granted is the answer of an OAuth token endpoint.
type Granted struct {
	AccessToken string      `json:"access_token"`
	ExpiresIn   json.Number `json:"expires_in"`
	InstanceURL string      `json:"instance_url"` // Salesforce
	ID          string      `json:"id"`           // Salesforce: an address that ends with the organisation and the user
}

func (g Granted) Life() time.Duration {
	s, _ := g.ExpiresIn.Int64()
	return time.Duration(s) * time.Second
}

// Grant posts a form to an OAuth token endpoint. basic sends the client's name and secret in a
// header instead of the form.
func Grant(ctx context.Context, c *Client, endpoint string, form url.Values, basicID, basicSecret string) (Granted, error) {
	h := http.Header{"Content-Type": {"application/x-www-form-urlencoded"}, "Accept": {"application/json"}}
	if basicID != "" {
		h.Set("Authorization", "Basic "+base64.StdEncoding.EncodeToString([]byte(url.QueryEscape(basicID)+":"+url.QueryEscape(basicSecret))))
	}
	var out Granted
	_, body, err := c.Do(ctx, Req{Method: http.MethodPost, URL: endpoint, Header: h, Body: []byte(form.Encode()), Plain: true, Limit: 1 << 20})
	if err != nil {
		return out, Explain(err)
	}
	return out, c.Decode(body, &out)
}

// PrivateKey reads an RSA key in PEM form.
func PrivateKey(text string) (*rsa.PrivateKey, error) {
	wrong := connect.Fatal(errors.New("the private key is not an RSA key in PEM form"))
	for rest := []byte(text); ; {
		var block *pem.Block
		if block, rest = pem.Decode(rest); block == nil {
			return nil, wrong
		}
		if key, err := x509.ParsePKCS1PrivateKey(block.Bytes); err == nil {
			return key, nil
		}
		if any, err := x509.ParsePKCS8PrivateKey(block.Bytes); err == nil {
			if key, ok := any.(*rsa.PrivateKey); ok {
				return key, nil
			}
			return nil, wrong
		}
	}
}

// Thumbprint returns the x5t#S256 value of the first certificate in a PEM text.
func Thumbprint(text string) (string, error) {
	for rest := []byte(text); ; {
		var block *pem.Block
		if block, rest = pem.Decode(rest); block == nil {
			return "", connect.Fatal(errors.New("the certificate is not in PEM form"))
		}
		if block.Type == "CERTIFICATE" {
			sum := sha256.Sum256(block.Bytes)
			return base64.RawURLEncoding.EncodeToString(sum[:]), nil
		}
	}
}

// SignedJWT makes an RS256 or PS256 token.
func SignedJWT(key *rsa.PrivateKey, alg string, header, claims map[string]any) (string, error) {
	h := map[string]any{"typ": "JWT", "alg": alg}
	for k, v := range header {
		h[k] = v
	}
	first, err := json.Marshal(h)
	if err != nil {
		return "", err
	}
	second, err := json.Marshal(claims)
	if err != nil {
		return "", err
	}
	text := base64.RawURLEncoding.EncodeToString(first) + "." + base64.RawURLEncoding.EncodeToString(second)
	sum := sha256.Sum256([]byte(text))
	var sig []byte
	if alg == "PS256" {
		sig, err = rsa.SignPSS(rand.Reader, key, crypto.SHA256, sum[:], &rsa.PSSOptions{SaltLength: rsa.PSSSaltLengthEqualsHash})
	} else {
		sig, err = rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, sum[:])
	}
	return text + "." + base64.RawURLEncoding.EncodeToString(sig), err
}
