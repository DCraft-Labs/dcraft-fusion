package vectors

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"dcraft/platform/internal/connect"
	"dcraft/platform/internal/netguard"
)

// API calls one HTTP service. Everything the stores send can be sent twice, so it tries again
// when the service is busy or away.
type API struct {
	Name   string // for errors
	base   *url.URL
	head   http.Header
	client *http.Client
}

// Raw is a body of any other kind, such as a form with a file.
type Raw struct {
	Kind string
	Body []byte
}

// NDJSON is a body that is already written, one JSON value per line.
type NDJSON []byte

// NewAPI checks the address. Redirects are refused: they could take the text, and the key, to a
// place that nobody agreed to.
func NewAPI(name, address string, plain bool, head http.Header, tlsConfig *tls.Config) (*API, error) {
	u, err := url.Parse(strings.TrimSpace(address))
	if err != nil || u.Host == "" || u.Scheme != "http" && u.Scheme != "https" {
		return nil, connect.Fatal(fmt.Errorf("the address of %s must look like https://name", name))
	}
	if u.User != nil {
		return nil, connect.Fatal(fmt.Errorf("the address of %s must not hold a login", name))
	}
	if u.Scheme == "http" && !plain {
		return nil, connect.Fatal(fmt.Errorf("the address of %s is not encrypted. Use https, or allow addresses without encryption", name))
	}
	client, transport := connect.HTTP(2 * time.Minute)
	transport.TLSClientConfig = tlsConfig
	return &API{Name: name, base: u, head: head, client: client}, nil
}

// TLS returns the settings for an encrypted connection. ca may hold the company's own certificates.
func TLS(ca string, verify bool) (*tls.Config, error) {
	c := &tls.Config{MinVersion: tls.VersionTLS12, InsecureSkipVerify: !verify}
	if strings.TrimSpace(ca) == "" {
		return c, nil
	}
	pool, err := x509.SystemCertPool()
	if err != nil {
		pool = x509.NewCertPool()
	}
	if !pool.AppendCertsFromPEM([]byte(ca)) {
		return nil, connect.Fatal(errors.New("the certificate of the authority is not in PEM format"))
	}
	c.RootCAs = pool
	return c, nil
}

func (a *API) Close() { a.client.CloseIdleConnections() }

// Refused is an answer that is not a success. Its text never holds what the service said,
// because services like to quote the values they were sent.
type Refused struct {
	Name   string
	Status int
	Kind   string // the service's own short name for the error
	said   string
}

func (r *Refused) Error() string {
	text := fmt.Sprintf("%s answered %d", r.Name, r.Status)
	if r.Kind != "" {
		text += " (" + r.Kind + ")"
	}
	return text
}

// Status returns the HTTP status of an error, or 0.
func Status(err error) int {
	var r *Refused
	if errors.As(err, &r) {
		return r.Status
	}
	return 0
}

// Reason is the service's own short name for what is wrong, or "". It never holds contents.
func Reason(err error) string {
	var r *Refused
	if errors.As(err, &r) {
		return r.Kind
	}
	return ""
}

// Explain adds what the service said. Only for calls that carry no rows. A refused login is
// left as it is, because the service could quote the key.
func Explain(err error) error {
	var r *Refused
	if errors.As(err, &r) && r.said != "" && r.Status != http.StatusUnauthorized && r.Status != http.StatusForbidden {
		return fmt.Errorf("%w: %s", err, r.said)
	}
	return err
}

const tries = 6

// Do sends one request. in may be nil, NDJSON, or a value to write as JSON.
func (a *API) Do(ctx context.Context, method, path string, query url.Values, in, out any) (http.Header, error) {
	var body []byte
	kind := "application/json"
	switch v := in.(type) {
	case nil:
	case Raw:
		body, kind = v.Body, v.Kind
	case NDJSON:
		body, kind = v, "application/x-ndjson"
	default:
		var err error
		if body, err = json.Marshal(in); err != nil {
			return nil, fmt.Errorf("a request to %s cannot be written: %w", a.Name, err)
		}
	}
	at := *a.base
	if path != "" {
		at = *a.base.JoinPath(path)
	}
	if len(query) > 0 {
		at.RawQuery = query.Encode()
	}
	for n := 1; ; n++ {
		head, wait, err := a.once(ctx, method, at.String(), kind, body, out)
		if err == nil || wait < 0 || n == tries || ctx.Err() != nil {
			return head, err
		}
		if wait == 0 {
			wait = min(time.Second<<(n-1), 20*time.Second)
			wait = wait/2 + rand.N(wait/2+1)
		}
		select {
		case <-ctx.Done():
			return head, err
		case <-time.After(min(wait, time.Minute)):
		}
	}
}

// once returns how long to wait before the next try: 0 for "you choose", below 0 for "do not".
func (a *API) once(ctx context.Context, method, at, kind string, body []byte, out any) (http.Header, time.Duration, error) {
	req, err := http.NewRequestWithContext(ctx, method, at, bytes.NewReader(body))
	if err != nil {
		return nil, -1, fmt.Errorf("the address of %s cannot be used", a.Name)
	}
	for k, v := range a.head {
		req.Header[k] = v
	}
	if body != nil {
		req.Header.Set("Content-Type", kind)
	}
	res, err := a.client.Do(req)
	if err != nil {
		var u *url.Error
		if errors.As(err, &u) {
			err = u.Err // without the address
		}
		err = fmt.Errorf("%s cannot be reached: %w", a.Name, err)
		var cert *tls.CertificateVerificationError
		if errors.As(err, &cert) || errors.Is(err, netguard.ErrInternal) {
			return nil, -1, connect.Fatal(err)
		}
		return nil, 0, err
	}
	defer res.Body.Close()
	if res.StatusCode < 300 {
		if out != nil {
			if err := json.NewDecoder(io.LimitReader(res.Body, 512<<20)).Decode(out); err != nil {
				return res.Header, 0, fmt.Errorf("the answer of %s cannot be read", a.Name)
			}
		}
		_, _ = io.Copy(io.Discard, io.LimitReader(res.Body, 1<<20))
		return res.Header, 0, nil
	}
	raw, _ := io.ReadAll(io.LimitReader(res.Body, 64<<10))
	r := &Refused{Name: a.Name, Status: res.StatusCode}
	r.Kind, r.said = readError(raw)
	switch res.StatusCode {
	case http.StatusUnauthorized, http.StatusForbidden, http.StatusPaymentRequired:
		return res.Header, -1, connect.Fatal(r)
	case http.StatusTooManyRequests:
		if r.Kind == "insufficient_quota" { // the account is empty; asking again does not help
			return res.Header, -1, connect.Fatal(r)
		}
	case http.StatusRequestTimeout, http.StatusInternalServerError, http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
	default:
		if res.StatusCode < 400 {
			return res.Header, -1, connect.Fatal(fmt.Errorf("%w: it points to another address, which is not followed", r))
		}
		return res.Header, -1, r
	}
	if s, err := strconv.ParseFloat(res.Header.Get("Retry-After"), 64); err == nil && s > 0 {
		return res.Header, time.Duration(min(s, 60) * float64(time.Second)), r
	}
	return res.Header, 0, r
}

var short = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,60}$`)

// readError understands the error formats of OpenAI, OpenSearch, Qdrant and Pinecone.
func readError(raw []byte) (kind, said string) {
	var e struct {
		Error   json.RawMessage `json:"error"`
		Status  json.RawMessage `json:"status"`
		Message string          `json:"message"`
	}
	if json.Unmarshal(raw, &e) != nil {
		return "", clip(string(raw), 300)
	}
	said = e.Message
	var inner struct {
		Type    string `json:"type"`
		Code    any    `json:"code"`
		Reason  string `json:"reason"`
		Message string `json:"message"`
		Error   string `json:"error"` // Qdrant writes {"status": {"error": "..."}}
	}
	for _, part := range []json.RawMessage{e.Error, e.Status} {
		if json.Unmarshal(part, &inner) != nil {
			var text string
			if json.Unmarshal(part, &text) == nil && said == "" {
				said = text
			}
		}
	}
	for _, v := range []string{inner.Message, inner.Error, inner.Reason} {
		if said == "" {
			said = v
		}
	}
	code, _ := inner.Code.(string)
	for _, v := range []string{code, inner.Type} {
		if kind == "" && short.MatchString(v) {
			kind = v
		}
	}
	return kind, clip(said, 300)
}

func clip(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n]) + "…"
	}
	return s
}
