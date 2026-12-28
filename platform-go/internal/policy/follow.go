package policy

import (
	"context"
	"log/slog"
	"time"

	"dcraft/platform/internal/cp"
)

// Follow keeps the rules in memory up to date until ctx ends. If the control plane is away, the
// last rules stay in use until the engine's MaxAge.
func Follow(ctx context.Context, client *cp.Client, e *Engine, bank string, every time.Duration) {
	etag := ""
	for {
		b, err := client.Bundle(ctx, bank, etag)
		switch {
		case err != nil:
			if ctx.Err() == nil {
				slog.Error("could not refresh rules", "err", err)
			}
		case b != nil:
			etag = b.ETag
			e.Load(*b)
			slog.Info("rules loaded", "policies", len(b.Policies), "tables", len(b.Tables))
		default:
			e.Confirm()
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(every):
		}
	}
}
