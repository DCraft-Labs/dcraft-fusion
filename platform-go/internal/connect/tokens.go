package connect

// The mask token: values are replaced by tokens made with a key of the customer (package keys). See
// cdc-sink-go/tokens.go, which gives the same tokens in the lake.

import (
	"context"
	"encoding/base64"
	"fmt"
	"net/http"
	"time"

	"dcraft/platform/internal/cp"
	"dcraft/platform/internal/keys"
)

// tokenKey is the customer's key for one delivery, for as long as the control plane says.
type tokenKey struct {
	fixed *keys.Fixed
	until time.Time
}

func (t *tokenKey) get(ctx context.Context, c *cp.Client, conn string) (*keys.Fixed, error) {
	if t.fixed != nil && time.Now().Before(t.until) {
		return t.fixed, nil
	}
	t.fixed = nil
	var out struct {
		ValidFor int    `json:"valid_for_seconds"`
		Key      string `json:"key"`
	}
	asked := time.Now()
	_, err := c.Do(ctx, http.MethodPost, "/access/tokens/key", nil, map[string]any{"connection_id": conn}, &out)
	if err == nil {
		var key []byte
		if key, err = base64.StdEncoding.DecodeString(out.Key); err == nil {
			t.fixed, err = keys.NewFixed(key)
		}
	}
	if err != nil {
		t.fixed = nil
		return nil, fmt.Errorf("nothing is written, because the key for the tokens is missing: %w", err)
	}
	t.until = asked.Add(time.Duration(out.ValidFor) * time.Second)
	return t.fixed, nil
}

// withTokens gives the plan of a table the customer's key when one of its steps needs it.
func (d *delivery) withTokens(ctx context.Context, t *table) error {
	if t.plan == nil || !t.plan.NeedsTokens() {
		return nil
	}
	fixed, err := d.tokens.get(ctx, d.w.CP, d.conn)
	if err == nil {
		t.plan.UseTokens(fixed.Token)
	}
	return err
}

// exampleToken is what a preview shows: the form of a token, but not one of the customer.
func exampleToken(text string) string {
	fixed, _ := keys.NewFixed(make([]byte, 32))
	return fixed.Token(text)
}
