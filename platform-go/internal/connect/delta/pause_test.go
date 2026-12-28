package delta

import (
	"context"
	"encoding/json"
	"os"
	"testing"

	"github.com/google/uuid"

	"dcraft/platform/internal/connect"
	"dcraft/platform/internal/connect/pausetest"
)

// Needs CONNECT_TEST_DELTA (see TestRealStorage) and CONNECT_TEST_REDIS.
func TestPause(t *testing.T) {
	raw, err := os.ReadFile(os.Getenv("CONNECT_TEST_DELTA"))
	if err != nil {
		t.Skip("CONNECT_TEST_DELTA is not set")
	}
	var set connect.Settings
	ok(t, json.Unmarshal(raw, &set))
	set["folder"], set["seconds_between_versions"] = "connect-pause-"+uuid.NewString(), 0
	ctx := context.Background()
	one, err := open(ctx, set)
	ok(t, err)
	look := one.(*destination)
	defer look.Close()
	if os.Getenv("PAUSETEST_PLANE") == "" {
		defer func() {
			b, err := look.bucket()
			ok(t, err)
			each(t, b, func(key string) { ok(t, b.Delete(ctx, key)) })
		}()
	}
	pausetest.Run(t, "delta", set, func(t *testing.T, target *connect.Target) map[string]map[string]string {
		b, err := look.folder(target.Schema + "/" + target.Name + "/")
		ok(t, err)
		x := &table{b: b}
		if ok(t, x.refresh(ctx)); x.snap == nil || x.snap.version < 0 {
			return nil
		}
		return byID(t, rows(t, look, target))
	})
}
