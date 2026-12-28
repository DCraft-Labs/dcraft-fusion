package webhook

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// The ways of signing. All use HMAC with SHA-256.
const (
	standard = "standard" // https://www.standardwebhooks.com
	github   = "github"   // https://docs.github.com/en/webhooks/using-webhooks/validating-webhook-deliveries
	stripe   = "stripe"   // https://docs.stripe.com/webhooks/signature
	slack    = "slack"    // https://docs.slack.dev/authentication/verifying-requests-from-slack
	shopify  = "shopify"  // https://shopify.dev/docs/apps/build/webhooks/subscribe/https
	generic  = "generic"  // a header with the signature of the body as hex, with or without "sha256="
)

const tolerance = 5 * time.Minute

var errRefused = errors.New("the signature is missing, wrong or too old")

func mac(secret []byte, parts ...string) []byte {
	h := hmac.New(sha256.New, secret)
	for _, p := range parts {
		h.Write([]byte(p))
	}
	return h.Sum(nil)
}

func fresh(seconds string, now time.Time) bool {
	n, err := strconv.ParseInt(seconds, 10, 64)
	if err != nil || n < 0 || n > 1<<40 {
		return false
	}
	away := now.Sub(time.Unix(n, 0))
	return away <= tolerance && away >= -tolerance
}

// secretBytes prepares the secret as the sender uses it.
func secretBytes(scheme, secret string) ([]byte, error) {
	if len(secret) < 16 {
		return nil, errors.New("the signing secret is too short: use at least 16 characters")
	}
	if scheme != standard {
		return []byte(secret), nil
	}
	key, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(secret, "whsec_"))
	if err != nil || len(key) < 16 {
		return nil, errors.New("the signing secret must be the base64 text that the sender shows, usually starting with whsec_")
	}
	return key, nil
}

// verify checks one request against each secret. It returns the ID of the event if the sender
// signed one.
func (e *endpoint) verify(h http.Header, body string, now time.Time) (string, error) {
	for _, secret := range e.secrets {
		if id, ok := check(e.scheme, e.header, secret, h, body, now); ok {
			return id, nil
		}
	}
	return "", errRefused
}

func check(scheme, header string, secret []byte, h http.Header, body string, now time.Time) (string, bool) {
	hexIs := func(got string, want []byte) bool {
		raw, err := hex.DecodeString(got)
		return err == nil && hmac.Equal(raw, want)
	}
	switch scheme {
	case standard:
		id, at := h.Get("webhook-id"), h.Get("webhook-timestamp")
		if id == "" || len(id) > 256 || !fresh(at, now) {
			return "", false
		}
		want := mac(secret, id, ".", at, ".", body)
		for _, one := range strings.Fields(h.Get("webhook-signature")) {
			kind, text, _ := strings.Cut(one, ",")
			raw, err := base64.StdEncoding.DecodeString(text)
			if kind == "v1" && err == nil && hmac.Equal(raw, want) {
				return id, true
			}
		}
	case github:
		got, ok := strings.CutPrefix(h.Get("X-Hub-Signature-256"), "sha256=")
		return "", ok && hexIs(got, mac(secret, body))
	case stripe:
		var at string
		var given []string
		for _, part := range strings.Split(h.Get("Stripe-Signature"), ",") {
			switch k, v, _ := strings.Cut(strings.TrimSpace(part), "="); k {
			case "t":
				at = v
			case "v1":
				given = append(given, v)
			}
		}
		if !fresh(at, now) {
			return "", false
		}
		want := mac(secret, at, ".", body)
		for _, one := range given {
			if hexIs(one, want) {
				return "", true
			}
		}
	case slack:
		at := h.Get("X-Slack-Request-Timestamp")
		got, ok := strings.CutPrefix(h.Get("X-Slack-Signature"), "v0=")
		return "", ok && fresh(at, now) && hexIs(got, mac(secret, "v0:", at, ":", body))
	case shopify:
		raw, err := base64.StdEncoding.DecodeString(h.Get("X-Shopify-Hmac-Sha256"))
		return "", err == nil && hmac.Equal(raw, mac(secret, body))
	case generic:
		return "", hexIs(strings.TrimPrefix(h.Get(header), "sha256="), mac(secret, body))
	}
	return "", false
}
