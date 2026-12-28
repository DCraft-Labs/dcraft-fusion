// Package reader stands before Trino, or QueryFlux with Trino and DuckDB behind it, and opens columns that are stored
// encrypted with a key per person (package keys). It speaks the protocol of Trino's clients, so BI tools and drivers
// need no plugin, only another address and the token of an approved reader:
//
//	X-Trino-Extra-Credential: dcraft.reader=rk_...     (trino --extra-credential dcraft.reader=rk_...)
//
// The control plane decides about the token at each question. Without a token a result goes through as it is, encrypted.
// A value whose key was destroyed comes out as NULL.
//
// The engine itself never sees a clear value. So a filter, a join or a sort inside SQL works on the hash column only:
// WHERE mail_hash = dcraft_hash('anna@example.test'), where this package puts the hash in place of the function.
package reader

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"iter"
	"log/slog"
	"net/http"
	"net/http/httputil"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"dcraft/platform/internal/cp"
	"dcraft/platform/internal/keys"
)

const (
	credential  = "dcraft.reader"
	param       = "dcraft_reader" // carries the token, encrypted, from one page of a result to the next
	mostBody    = 256 << 20
	mostSQL     = 4 << 20
	idsPerAsk   = 5000
	keepFor     = time.Minute // so long a key stays readable here after it was destroyed
	mostKept    = 200_000
	credHeader  = "X-Trino-Extra-Credential"
	statement   = "/v1/statement"
	refusedText = "This reader may not open encrypted columns"
)

var (
	sealedStart = []byte(`"dk1.`)
	hashText    = regexp.MustCompile(`^[0-9a-f]{64}$`)
	hashCall    = regexp.MustCompile(`(?i)\bdcraft_hash\s*\(\s*'((?:[^']|'')*)'\s*\)`)
	addresses   = []string{"nextUri", "infoUri", "partialCancelUri"}
)

type known struct {
	key   *keys.Key // nil: destroyed, or of another customer
	until time.Time
}

// Proxy is the handler. One process can serve any number of clients, and several processes can stand side by side: a
// result needs nothing that one of them remembers.
type Proxy struct {
	cp     *cp.Client
	target *url.URL
	box    cipher.AEAD
	next   *httputil.ReverseProxy

	mu   sync.Mutex
	kept map[string]map[string]known // reader's token (hashed), key ID
	size int
}

// New makes the handler. secret is WORKER_SHARED_SECRET; it protects the token between two pages.
func New(c *cp.Client, target, secret string) (*Proxy, error) {
	u, err := url.Parse(target)
	if err != nil || u.Host == "" || u.Scheme != "http" && u.Scheme != "https" {
		return nil, errors.New("the address of the query engine must look like http://host:port")
	}
	if secret == "" {
		return nil, errors.New("WORKER_SHARED_SECRET is not set")
	}
	key := sha256.Sum256([]byte("dcraft reader 1 " + secret))
	block, err := aes.NewCipher(key[:])
	if err != nil {
		return nil, err
	}
	p := &Proxy{cp: c, target: u, kept: map[string]map[string]known{}}
	if p.box, err = cipher.NewGCM(block); err != nil {
		return nil, err
	}
	p.next = &httputil.ReverseProxy{Rewrite: p.rewrite, ModifyResponse: p.answer, ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
		var no *refused
		if errors.As(err, &no) {
			http.Error(w, no.text, no.code)
			return
		}
		slog.Error("the query engine or the control plane does not answer", "err", err)
		http.Error(w, "The query engine or the control plane does not answer", http.StatusServiceUnavailable) // clients try 503 again
	}}
	return p, nil
}

type refused struct {
	code int
	text string
}

func (r *refused) Error() string { return r.text }

type (
	tokenKey  struct{}
	schemeKey struct{}
)

func (p *Proxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/v1/info" && r.URL.Path != statement && !strings.HasPrefix(r.URL.Path, statement+"/") {
		http.NotFound(w, r)
		return
	}
	token := takeCredential(r.Header)
	if r.Method == http.MethodPost && r.URL.Path == statement && token != "" {
		if err := p.question(r, token); err != nil {
			p.next.ErrorHandler(w, r, err)
			return
		}
	} else if token == "" {
		token = p.takeParam(r.URL)
	}
	ctx := context.WithValue(r.Context(), schemeKey{}, r.Header.Get("X-Forwarded-Proto"))
	p.next.ServeHTTP(w, r.WithContext(context.WithValue(ctx, tokenKey{}, token)))
}

// question checks the reader before the engine starts to work, and puts hashes in place of dcraft_hash('...').
func (p *Proxy) question(r *http.Request, token string) error {
	sql, err := io.ReadAll(io.LimitReader(r.Body, mostSQL+1))
	if err != nil {
		return err
	}
	if len(sql) > mostSQL {
		return &refused{http.StatusRequestEntityTooLarge, "The query is too long"}
	}
	var values []string
	for _, m := range hashCall.FindAllSubmatch(sql, -1) {
		values = append(values, strings.ReplaceAll(string(m[1]), "''", "'"))
	}
	var out struct {
		Hashes []string `json:"hashes"`
	}
	if err := p.ask(r.Context(), "/keys/hashes", map[string]any{"token": token, "values": append([]string{}, values...)}, &out); err != nil {
		return err
	}
	if len(out.Hashes) != len(values) || slices.ContainsFunc(out.Hashes, func(h string) bool { return !hashText.MatchString(h) }) { // they become part of the SQL
		return errors.New("the control plane gave something else than the hashes")
	}
	at := -1
	sql = hashCall.ReplaceAllFunc(sql, func([]byte) []byte { at++; return []byte("'" + out.Hashes[at] + "'") })
	r.Body, r.ContentLength = io.NopCloser(bytes.NewReader(sql)), int64(len(sql))
	r.Header.Set("Content-Length", strconv.Itoa(len(sql)))
	return nil
}

func (p *Proxy) ask(ctx context.Context, path string, in, out any) error {
	code, err := p.cp.Do(ctx, http.MethodPost, path, nil, in, out)
	if code == http.StatusForbidden {
		return &refused{http.StatusForbidden, refusedText}
	}
	if code == http.StatusConflict { // the customer's own key was withdrawn. The text says it
		return &refused{http.StatusForbidden, err.Error()}
	}
	return err
}

func (p *Proxy) rewrite(r *httputil.ProxyRequest) {
	r.SetURL(p.target)
	r.Out.Host = r.In.Host
	// Trino refuses X-Forwarded headers unless it is set up for them. ReverseProxy removes them, and lead corrects the
	// address of the next page.
	// Pages must be readable here: not compressed, and not put aside in a storage that the client reads by itself.
	r.Out.Header.Set("Accept-Encoding", "identity")
	r.Out.Header.Del("X-Trino-Query-Data-Encoding")
}

func (p *Proxy) answer(r *http.Response) error {
	if r.StatusCode != http.StatusOK || r.Body == nil || !strings.HasPrefix(r.Request.URL.Path, p.target.Path+statement) || r.Request.Method == http.MethodDelete {
		return nil
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, mostBody+1))
	_ = r.Body.Close()
	if err != nil {
		return err
	}
	if len(body) > mostBody {
		return errors.New("a page of the result is too large")
	}
	token, _ := r.Request.Context().Value(tokenKey{}).(string)
	if token != "" {
		if body, err = p.open(r.Request.Context(), token, body); err != nil {
			return err
		}
	}
	if body, err = p.lead(body, r.Request, token); err != nil {
		return err
	}
	r.Body, r.ContentLength = io.NopCloser(bytes.NewReader(body)), int64(len(body))
	r.Header.Set("Content-Length", strconv.Itoa(len(body)))
	return nil
}

// open puts clear values in place of encrypted ones. A sealed text has no character that JSON would write in another way,
// so the page need not be taken apart, and numbers stay exactly as the engine wrote them.
func (p *Proxy) open(ctx context.Context, token string, page []byte) ([]byte, error) {
	ids := map[string]struct{}{}
	for from, to := range sealedTexts(page) {
		if id, ok := keys.ID(string(page[from+1 : to-1])); ok {
			ids[id] = struct{}{}
		}
	}
	if len(ids) == 0 {
		return page, nil
	}
	with, err := p.keysFor(ctx, token, ids)
	if err != nil {
		return nil, err
	}
	var out bytes.Buffer
	out.Grow(len(page))
	last := 0
	for from, to := range sealedTexts(page) {
		text := string(page[from+1 : to-1])
		id, ok := keys.ID(text)
		if !ok {
			continue
		}
		out.Write(page[last:from])
		last = to
		clear := []byte("null")
		if k := with[id]; k != nil {
			if value, err := k.Open(text); err == nil {
				if clear, err = json.Marshal(value); err != nil {
					return nil, err
				}
			}
		}
		out.Write(clear)
	}
	out.Write(page[last:])
	return out.Bytes(), nil
}

// sealedTexts gives the places of all texts that look encrypted, with their quotes. One that is part of a longer text,
// such as JSON inside a column, stays as it is: there the quote has a backslash before it.
func sealedTexts(page []byte) iter.Seq2[int, int] {
	return func(yield func(int, int) bool) {
		for at := 0; ; {
			i := bytes.Index(page[at:], sealedStart)
			if i < 0 {
				return
			}
			from := at + i
			n := bytes.IndexByte(page[from+1:], '"')
			if n < 0 {
				return
			}
			if at = from + 1 + n + 1; from > 0 && page[from-1] == '\\' {
				at--
				continue
			}
			if !yield(from, at) {
				return
			}
		}
	}
}

func (p *Proxy) keysFor(ctx context.Context, token string, ids map[string]struct{}) (map[string]*keys.Key, error) {
	sum := sha256.Sum256([]byte(token))
	reader, now, out := string(sum[:]), time.Now(), make(map[string]*keys.Key, len(ids))
	var ask []string
	p.mu.Lock()
	for id := range ids {
		if k, ok := p.kept[reader][id]; ok && now.Before(k.until) {
			out[id] = k.key
		} else {
			ask = append(ask, id)
		}
	}
	p.mu.Unlock()
	for len(ask) > 0 {
		part := ask[:min(len(ask), idsPerAsk)]
		ask = ask[len(part):]
		var in struct {
			Keys map[string][]byte `json:"keys"`
		}
		if err := p.ask(ctx, "/keys/open", map[string]any{"token": token, "ids": part}, &in); err != nil {
			return nil, err
		}
		p.mu.Lock()
		if p.size += len(part); p.size > mostKept {
			p.kept, p.size = map[string]map[string]known{}, len(part)
		}
		if p.kept[reader] == nil {
			p.kept[reader] = map[string]known{}
		}
		for _, id := range part {
			var k *keys.Key
			if raw, ok := in.Keys[id]; ok {
				bin, err := hex.DecodeString(id)
				if err == nil {
					k, err = keys.NewKey(bin, raw)
				}
				if err != nil {
					p.mu.Unlock()
					return nil, err
				}
			}
			out[id], p.kept[reader][id] = k, known{k, now.Add(keepFor)}
		}
		p.mu.Unlock()
	}
	return out, nil
}

// lead makes the client come back here for the next page, with its token.
func (p *Proxy) lead(body []byte, r *http.Request, token string) ([]byte, error) {
	var page struct {
		ID string `json:"id"`
	}
	var fields map[string]json.RawMessage
	if json.Unmarshal(body, &fields) != nil {
		return body, nil
	}
	_ = json.Unmarshal(body, &page)
	for _, name := range addresses {
		var text string
		if json.Unmarshal(fields[name], &text) != nil || text == "" {
			continue
		}
		u, err := url.Parse(text)
		if err != nil {
			continue
		}
		if strings.HasPrefix(u.Path, p.target.Path+statement+"/") { // QueryFlux names a fixed address of its own
			u.Host, u.Scheme = r.Host, scheme(r)
			u.Path = strings.TrimPrefix(u.Path, p.target.Path)
		}
		if token != "" && name != "infoUri" && page.ID != "" {
			q := u.Query()
			q.Set(param, page.ID+"."+p.wrap(token, page.ID))
			u.RawQuery = q.Encode()
		}
		if now := u.String(); now != text {
			old := fields[name]
			fresh, _ := json.Marshal(now)
			at := bytes.Index(body, append([]byte(`"`+name+`":`), old...))
			if at < 0 { // written with spaces: rare enough to write the page again
				fields[name] = fresh
				if body, err = json.Marshal(fields); err != nil {
					return nil, err
				}
				continue
			}
			at += len(name) + 3
			body = append(append(append(make([]byte, 0, len(body)+len(fresh)), body[:at]...), fresh...), body[at+len(old):]...)
		}
	}
	return body, nil
}

// scheme is how the client reaches us: a load balancer before us may have ended TLS.
func scheme(r *http.Request) string {
	if s, _ := r.Context().Value(schemeKey{}).(string); s == "https" {
		return s
	}
	return "http"
}

func (p *Proxy) wrap(token, query string) string {
	nonce := make([]byte, p.box.NonceSize())
	_, _ = rand.Read(nonce) // it never fails: see crypto/rand
	return base64.RawURLEncoding.EncodeToString(p.box.Seal(nonce, nonce, []byte(token), []byte(query)))
}

// takeParam removes our parameter from the address and gives the token in it. It counts only for the query it was made for.
func (p *Proxy) takeParam(u *url.URL) string {
	q := u.Query()
	text := q.Get(param)
	if text == "" {
		return ""
	}
	q.Del(param)
	u.RawQuery = q.Encode()
	at := strings.LastIndexByte(text, '.')
	if at <= 0 || !strings.Contains(u.Path+"/", "/"+text[:at]+"/") {
		return ""
	}
	raw, err := base64.RawURLEncoding.DecodeString(text[at+1:])
	if err != nil || len(raw) < p.box.NonceSize() {
		return ""
	}
	token, err := p.box.Open(nil, raw[:p.box.NonceSize()], raw[p.box.NonceSize():], []byte(text[:at]))
	if err != nil {
		return ""
	}
	return string(token)
}

// takeCredential removes our credential from the headers, so that it does not reach the engine, and gives its value.
func takeCredential(h http.Header) (token string) {
	var rest []string
	for _, line := range h.Values(credHeader) {
		for _, one := range strings.Split(line, ",") {
			name, value, _ := strings.Cut(strings.TrimSpace(one), "=")
			if name != credential {
				rest = append(rest, one)
				continue
			}
			if clear, err := url.QueryUnescape(value); err == nil {
				token = clear
			}
		}
	}
	h.Del(credHeader)
	if len(rest) > 0 {
		h.Set(credHeader, strings.Join(rest, ","))
	}
	return token
}

// Serve runs the proxy until ctx ends.
func Serve(ctx context.Context, c *cp.Client, listen, target, secret string) error {
	p, err := New(c, target, secret)
	if err != nil {
		return err
	}
	s := &http.Server{Addr: listen, Handler: p, ReadHeaderTimeout: 10 * time.Second}
	stopped := make(chan error, 1)
	go func() { stopped <- s.ListenAndServe() }()
	select {
	case err := <-stopped:
		return fmt.Errorf("the reader of encrypted columns stopped: %w", err)
	case <-ctx.Done():
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		return s.Shutdown(ctx)
	}
}
