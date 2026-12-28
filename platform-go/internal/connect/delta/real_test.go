package delta

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/google/uuid"
	"gocloud.dev/blob"

	"dcraft/platform/internal/connect"
	_ "dcraft/platform/internal/connect/localtest"
	"dcraft/platform/internal/connect/warehouse/trial"
)

// TestRealStorage needs a bucket: CONNECT_TEST_DELTA is a file with the settings as JSON. The
// tables are made in a new folder. With CONNECT_TEST_DELTA_COPY, a local folder, they are copied
// there, so that another program can read them. The objects in the bucket are deleted at the end.
func TestRealStorage(t *testing.T) {
	path := os.Getenv("CONNECT_TEST_DELTA")
	if path == "" {
		t.Skip("CONNECT_TEST_DELTA is not set")
	}
	raw, err := os.ReadFile(path)
	ok(t, err)
	var set connect.Settings
	ok(t, json.Unmarshal(raw, &set))
	set["folder"], set["seconds_between_versions"] = "connect-trial-"+uuid.NewString(), 0
	ctx := context.Background()
	open1 := func() *destination {
		d, err := open(ctx, set)
		if err != nil {
			t.Fatal(err)
		}
		return d.(*destination)
	}
	look := open1()
	defer look.Close()
	defer func() {
		b, err := look.bucket()
		ok(t, err)
		if to := os.Getenv("CONNECT_TEST_DELTA_COPY"); to != "" {
			each(t, b, func(key string) {
				body, err := b.ReadAll(ctx, key)
				ok(t, err)
				file := filepath.Join(to, filepath.FromSlash(key))
				ok(t, os.MkdirAll(filepath.Dir(file), 0o755))
				ok(t, os.WriteFile(file, body, 0o644))
			})
		}
		each(t, b, func(key string) { ok(t, b.Delete(ctx, key)) })
	}()
	trial.Run(t, func() connect.Destination { return open1() }, "dw", "kunden", func(t *testing.T, target *connect.Target) map[string]map[string]string {
		return byID(t, rows(t, look, target))
	}, want)
	manyWriters(t, open1, 8)

	// A table for other readers: all types, hidden rows, joined files, a checkpoint, removed files.
	d, target := open1(), trial.Target("dw", "types")
	defer d.Close()
	ok(t, d.Prepare(ctx, target))
	for n := 1; n <= 38; n++ { // leaves 19 to 38, and only 19 is "half"
		ok(t, d.Apply(ctx, target, []connect.Row{trial.Row(n, fmt.Sprint("m", n)), trial.Row(n/2, "half"), trial.Gone(n - 20)}))
	}
	if got := byID(t, rows(t, look, target)); len(got) != 20 || got["19"]["mail"] != "half" || got["38"]["mail"] != "m38" {
		t.Errorf("there is %v", got)
	}
	var large []connect.Row
	for n := range 200_000 {
		large = append(large, row(n, fmt.Sprintf("%064d@example.com", n)))
	}
	big := simple("big")
	ok(t, d.Prepare(ctx, big))
	ok(t, d.Apply(ctx, big, large))
	for n := range 200_000 {
		large[n] = gone1(n)
	}
	ok(t, d.Apply(ctx, big, large[1000:150_000]))
	if n := len(rows(t, look, big)); n != 51_000 {
		t.Errorf("the large table has %d rows", n)
	}
}

func each(t *testing.T, b *blob.Bucket, do func(key string)) {
	var keys []string
	for it := b.List(nil); ; {
		o, err := it.Next(context.Background())
		if err != nil {
			break
		}
		keys = append(keys, o.Key)
	}
	for _, k := range keys {
		do(k)
	}
}
