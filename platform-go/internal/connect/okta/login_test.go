package okta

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
	"fmt"
	"math/big"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"dcraft/platform/internal/connect"
	"dcraft/platform/internal/connect/appkit/apptest"
)

// open1 checks a signature and returns header and claims.
func open1(token string, key *rsa.PublicKey) (h, c M, err error) {
	p := strings.Split(token, ".")
	if len(p) != 3 {
		return nil, nil, fmt.Errorf("%d parts", len(p))
	}
	for i, to := range []*M{&h, &c} {
		raw, _ := base64.RawURLEncoding.DecodeString(p[i])
		if err := json.Unmarshal(raw, to); err != nil {
			return nil, nil, err
		}
	}
	if key == nil {
		jwk := h["jwk"].(M)
		n, _ := base64.RawURLEncoding.DecodeString(jwk["n"].(string))
		key = &rsa.PublicKey{N: new(big.Int).SetBytes(n), E: 65537}
		if jwk["e"] != "AQAB" || jwk["d"] != nil || h["typ"] != "dpop+jwt" {
			return nil, nil, fmt.Errorf("the header of a proof is %v", h)
		}
	}
	sig, _ := base64.RawURLEncoding.DecodeString(p[2])
	sum := sha256.Sum256([]byte(p[0] + "." + p[1]))
	return h, c, rsa.VerifyPKCS1v15(key, crypto.SHA256, sum[:], sig)
}

func service(t *testing.T) (*rsa.PrivateKey, connect.Settings) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	raw := pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)})
	return key, connect.Settings{"auth": "private key", "client_id": "0oa1", "key_id": "k1", "private_key": string(raw)}
}

func refuse(w http.ResponseWriter, code string) {
	w.WriteHeader(http.StatusBadRequest)
	fmt.Fprintf(w, `{"error":%q,"error_description":"secret text"}`, code)
}

// https://developer.okta.com/docs/guides/dpop/oktaresourceserver/main/
func TestLoginWithProof(t *testing.T) {
	f := newFake(t)
	key, s := service(t)
	seen, nonce, tokens := map[any]bool{}, "n1", 0
	once := func(c M) error {
		if seen[c["jti"]] || c["jti"] == nil {
			return fmt.Errorf("a proof was used twice")
		}
		seen[c["jti"]] = true
		return nil
	}
	f.extra = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		h, c, err := open1(r.Form.Get("client_assertion"), &key.PublicKey)
		if err != nil || h["kid"] != "k1" || c["aud"] != f.url+"/oauth2/v1/token" || c["iss"] != "0oa1" || c["sub"] != "0oa1" || once(c) != nil {
			t.Errorf("the assertion: %v %v %v", h, c, err)
		}
		if life := c["exp"].(float64) - float64(time.Now().Unix()); life <= 0 || life > 3600 {
			t.Errorf("it lives %v seconds", life)
		}
		if r.Form.Get("grant_type") != "client_credentials" || r.Form.Get("scope") != "okta.users.read okta.groups.read okta.logs.read" {
			t.Errorf("the form: %v", r.Form.Get("scope"))
		}
		if r.Header.Get("DPoP") == "" {
			refuse(w, "invalid_dpop_proof")
			return
		}
		_, p, err := open1(r.Header.Get("DPoP"), nil)
		if err != nil || once(p) != nil || p["htm"] != "POST" || p["htu"] != f.url+"/oauth2/v1/token" {
			t.Errorf("the proof: %v %v", p, err)
		}
		if p["nonce"] != nonce {
			w.Header().Set("dpop-nonce", nonce)
			refuse(w, "use_dpop_nonce")
			return
		}
		tokens++
		apptest.JSON(w, M{"token_type": "DPoP", "expires_in": 3600, "access_token": fmt.Sprint("t", tokens)})
	})
	f.check = func(r *http.Request) error {
		token := fmt.Sprint("t", tokens)
		if r.Header.Get("Authorization") != "DPoP "+token {
			return fmt.Errorf("the login is %q", r.Header.Get("Authorization"))
		}
		_, p, err := open1(r.Header.Get("DPoP"), nil)
		if err != nil {
			return err
		}
		sum := sha256.Sum256([]byte(token))
		if p["ath"] != base64.RawURLEncoding.EncodeToString(sum[:]) || p["htm"] != "GET" || p["htu"] != f.url+r.URL.Path {
			return fmt.Errorf("the proof is %v", p)
		}
		return once(p)
	}
	g := f.open(s)
	same(t, "dev", look1(t, g).Members["dev"], "ann", "bob", "cat")
	nonce = "n2" // a day later
	g.api.c.Refused()
	look1(t, g)
	if tokens != 2 {
		t.Errorf("%d tokens", tokens)
	}
}

func TestLoginWithoutProofAndMissingScope(t *testing.T) {
	f := newFake(t)
	_, s := service(t)
	granted := []string{"okta.users.read", "okta.groups.read"}
	f.extra = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		for _, one := range strings.Fields(r.Form.Get("scope")) {
			if !slices.Contains(granted, one) {
				refuse(w, "invalid_scope")
				return
			}
		}
		apptest.JSON(w, M{"token_type": "Bearer", "expires_in": 3600, "access_token": "all:" + r.Form.Get("scope")})
	})
	f.check = func(r *http.Request) error {
		if r.Header.Get("Authorization") != "Bearer all:"+strings.Join(scopes, " ") {
			return fmt.Errorf("the login is %q", r.Header.Get("Authorization"))
		}
		return nil
	}
	g := f.open(s)
	err := g.Check(context.Background())
	if err == nil || !strings.HasSuffix(err.Error(), "was not granted okta.logs.read") || !connect.IsFatal(err) {
		t.Errorf("the missing scope: %v", err)
	}
	granted = scopes
	if err := g.Check(context.Background()); err != nil {
		t.Error(err)
	}
}

// Everything that the sign-in connects to is checked like the other calls.
func TestSignInStaysOutside(t *testing.T) {
	f := newFake(t)
	key, _ := service(t)
	f.extra = http.HandlerFunc(func(http.ResponseWriter, *http.Request) { t.Error("an internal address was reached") })
	l := newLogin(strings.Replace(f.url, "127.0.0.1", "localhost", 1), "c", "", key)
	if err := l.fetch(context.Background(), scopes); err == nil || !strings.Contains(err.Error(), "private network") {
		t.Errorf("%v", err)
	}
}
