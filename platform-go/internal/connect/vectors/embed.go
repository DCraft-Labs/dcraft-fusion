package vectors

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"unicode/utf8"

	"golang.org/x/sync/errgroup"
	"golang.org/x/time/rate"

	"dcraft/platform/internal/connect"
)

// maxChars keeps one request below the token limits of the known services.
const maxChars = 200_000

// Embedder asks an OpenAI-compatible server for embeddings.
type Embedder struct {
	api      *API
	model    string
	dims     int
	ask      bool // send the wanted number of dimensions
	batch    atomic.Int64
	parallel int
	limit    *rate.Limiter
}

func newEmbedder(s connect.Settings, c Config) (*Embedder, error) {
	head := http.Header{}
	if key := s.Str("embed_api_key"); key != "" {
		if s.Str("embed_auth") == "api-key" { // Azure
			head.Set("api-key", key)
		} else {
			head.Set("Authorization", "Bearer "+key)
		}
	}
	tlsConfig, err := TLS(s.Str("ca_certificate"), true)
	if err != nil {
		return nil, err
	}
	address := strings.TrimRight(s.Str("embed_url"), "/")
	api, err := NewAPI("the embedding server", address, s.Bool("allow_http", false), head, tlsConfig)
	if err != nil {
		return nil, err
	}
	if !strings.HasSuffix(api.base.Path, "/embeddings") {
		api.base = api.base.JoinPath("embeddings")
	}
	e := &Embedder{api: api, model: c.Model, dims: c.Dims, ask: s.Bool("embed_send_dimensions", false),
		parallel: min(max(s.Int("embed_parallel", 4), 1), 32), limit: rate.NewLimiter(rate.Inf, 1)}
	e.batch.Store(int64(min(max(s.Int("embed_batch", 64), 1), 2048)))
	if n := s.Int("embed_requests_per_minute", 0); n > 0 {
		e.limit = rate.NewLimiter(rate.Limit(float64(n)/60), 1)
	}
	return e, nil
}

// Probe checks address, key, model and dimensions with a harmless text.
func (e *Embedder) Probe(ctx context.Context) error {
	_, err := e.call(ctx, []string{"test"})
	if s := Status(err); s >= 400 && s < 500 && s != http.StatusTooManyRequests {
		return connect.Fatal(fmt.Errorf("the model %s cannot be used: %w", clip(e.model, 100), Explain(err))) // it was sent only "test"
	}
	return err
}

// All returns one embedding per text. A text that the server refuses has none, and refused says
// why; err means that nothing can be said about the texts.
func (e *Embedder) All(ctx context.Context, texts []string) (out [][]float32, refused, err error) {
	out = make([][]float32, len(texts))
	first := map[string]int{} // equal texts are sent once
	var send []int
	for i, t := range texts {
		if _, seen := first[t]; !seen {
			first[t] = i
			send = append(send, i)
		}
	}
	var mu sync.Mutex
	work, gctx := errgroup.WithContext(ctx)
	work.SetLimit(e.parallel)
	for len(send) > 0 {
		n, chars := 0, 0
		for n < len(send) && n < int(e.batch.Load()) && (n == 0 || chars+utf8.RuneCountInString(texts[send[n]]) <= maxChars) {
			chars += utf8.RuneCountInString(texts[send[n]])
			n++
		}
		part := send[:n]
		send = send[n:]
		work.Go(func() error {
			no, err := e.some(gctx, texts, part, out)
			if no != nil {
				mu.Lock()
				refused = no
				mu.Unlock()
			}
			return err
		})
	}
	if err := work.Wait(); err != nil {
		return nil, nil, err
	}
	for i, t := range texts {
		out[i] = out[first[t]]
	}
	return out, refused, nil
}

// some embeds a batch. When the server refuses it, the batch is halved until the text at fault is found.
func (e *Embedder) some(ctx context.Context, texts []string, part []int, out [][]float32) (refused, err error) {
	in := make([]string, len(part))
	for i, at := range part {
		in[i] = texts[at]
	}
	vecs, err := e.call(ctx, in)
	if err == nil {
		for i, at := range part {
			out[at] = vecs[i]
		}
		return nil, nil
	}
	if s := Status(err); !errors.Is(err, errZero) && s != http.StatusBadRequest && s != http.StatusRequestEntityTooLarge && s != http.StatusUnprocessableEntity {
		return nil, err
	}
	if len(part) == 1 {
		// Is it this text, or does the server refuse everything now? Then no row is to blame.
		if probe := e.Probe(ctx); probe != nil {
			return nil, probe
		}
		return fmt.Errorf("the text was refused: %w", err), nil
	}
	half := len(part) / 2
	a, err := e.some(ctx, texts, part[:half], out)
	if err != nil {
		return nil, err
	}
	b, err := e.some(ctx, texts, part[half:], out)
	if err != nil {
		return nil, err
	}
	if a == nil && b == nil { // the batch was too large, not its content
		e.batch.Store(min(e.batch.Load(), int64(max(half, 1))))
	}
	return errors.Join(a, b), nil
}

var errZero = errors.New("the embedding has no usable numbers")

func (e *Embedder) call(ctx context.Context, texts []string) ([][]float32, error) {
	if err := e.limit.Wait(ctx); err != nil {
		return nil, err
	}
	in := map[string]any{"model": e.model, "input": texts, "encoding_format": "float"}
	if e.ask {
		in["dimensions"] = e.dims
	}
	var res struct {
		Data []struct {
			Index     *int      `json:"index"`
			Embedding []float32 `json:"embedding"`
		} `json:"data"`
	}
	if _, err := e.api.Do(ctx, http.MethodPost, "", nil, in, &res); err != nil {
		return nil, err
	}
	if len(res.Data) != len(texts) {
		return nil, fmt.Errorf("the embedding server returned %d results for %d texts", len(res.Data), len(texts))
	}
	out := make([][]float32, len(texts))
	for i, d := range res.Data {
		at := i
		if d.Index != nil {
			at = *d.Index
		}
		if at < 0 || at >= len(out) || out[at] != nil {
			return nil, errors.New("the embedding server mixed up the order of its results")
		}
		if len(d.Embedding) != e.dims {
			return nil, connect.Fatal(fmt.Errorf("the model %s returns %d dimensions, but %d are set for this destination", clip(e.model, 100), len(d.Embedding), e.dims))
		}
		out[at] = d.Embedding
	}
	for _, v := range out {
		sum := 0.0
		for _, x := range v {
			sum += float64(x) * float64(x)
		}
		if sum < 1e-15 || math.IsNaN(sum) || math.IsInf(sum, 0) {
			return nil, errZero
		}
	}
	return out, nil
}
