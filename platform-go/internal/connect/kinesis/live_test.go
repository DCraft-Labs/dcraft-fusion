package kinesis

// Against Moto, a stand-in for AWS that others wrote:
//
//	docker run -d --rm --name wtst-moto --memory 512m -p 127.0.0.1:18850:5000 motoserver/moto:5.2.7
//	KINESIS_TEST_ENDPOINT=http://127.0.0.1:18850 go test ./internal/connect/kinesis -run Live

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"math/big"
	"os"
	"strings"
	"testing"
	"time"

	"dcraft/platform/internal/connect"
	"dcraft/platform/internal/connect/files/feedtest"
)

func TestLive(t *testing.T) {
	endpoint := os.Getenv("KINESIS_TEST_ENDPOINT")
	if endpoint == "" {
		t.Skip("KINESIS_TEST_ENDPOINT is not set")
	}
	ctx := context.Background()
	name := fmt.Sprintf("orders-%d", time.Now().UnixNano()%1e8)
	set := map[string]any{"region": "eu-central-1", "endpoint": endpoint, "sign_in": "access key", "access_key_id": "test", "secret_access_key": "test",
		"streams": name, "rows": "one row per partition key"}
	src, err := open(ctx, connect.Settings(set))
	if err != nil {
		t.Fatal(err)
	}
	api := src.(*source).api
	call := func(op string, in map[string]any) map[string]any {
		t.Helper()
		out := map[string]any{}
		for try := 0; ; try++ {
			err := api.call(ctx, op, in, &out)
			if err == nil {
				return out
			}
			if try > 50 || code(err) != "ResourceInUseException" {
				if strings.Contains(err.Error(), "EOF") || strings.Contains(err.Error(), "JSON") {
					return out // an answer without a body
				}
				t.Fatal(op, err)
			}
			time.Sleep(100 * time.Millisecond)
		}
	}
	call("CreateStream", map[string]any{"StreamName": name, "ShardCount": 2})

	version := map[string]int{}
	put := func(keys int) {
		t.Helper()
		for i := range keys {
			key := fmt.Sprintf("k%d", i)
			version[key]++
			call("PutRecord", map[string]any{"StreamName": name, "PartitionKey": key,
				"Data": base64.StdEncoding.EncodeToString(fmt.Appendf(nil, `{"v":%d}`, version[key]))})
		}
	}
	// open shards, with their ranges of hash keys
	shards := func() (ids []string, ranges [][2]string) {
		var listed struct {
			Shards []struct {
				ShardID             string `json:"ShardId"`
				HashKeyRange        struct{ StartingHashKey, EndingHashKey string }
				SequenceNumberRange struct{ EndingSequenceNumber string }
			}
		}
		if err := api.call(ctx, "ListShards", map[string]any{"StreamName": name}, &listed); err != nil {
			t.Fatal(err)
		}
		for _, sh := range listed.Shards {
			if sh.SequenceNumberRange.EndingSequenceNumber == "" {
				ids = append(ids, sh.ShardID)
				ranges = append(ranges, [2]string{sh.HashKeyRange.StartingHashKey, sh.HashKeyRange.EndingHashKey})
			}
		}
		return ids, ranges
	}

	put(40)
	run := feedtest.New(t, "kinesis", tableSchema, set, name)
	current := func() bool {
		rows := run.Rows(name)
		if len(rows) != len(version) {
			return false
		}
		for _, text := range rows {
			var row struct {
				Key string `json:"_key"`
				V   int    `json:"v"`
			}
			if json.Unmarshal([]byte(text), &row) != nil || row.V != version[row.Key] {
				return false
			}
		}
		return true
	}
	run.Start()
	run.Wait("the first load", func() bool { return run.Loads() == 1 && current() })

	put(40)
	run.Wait("new records", current)

	ids, ranges := shards()
	low, _ := new(big.Int).SetString(ranges[0][0], 10)
	high, _ := new(big.Int).SetString(ranges[0][1], 10)
	middle := new(big.Int).Rsh(new(big.Int).Add(low, high), 1)
	call("SplitShard", map[string]any{"StreamName": name, "ShardToSplit": ids[0], "NewStartingHashKey": middle.String()})
	put(40)
	run.Wait("records after a split", current)

	ids, ranges = shards()
	var first, second string
	for i := range ids {
		end, _ := new(big.Int).SetString(ranges[i][1], 10)
		for j := range ids {
			start, _ := new(big.Int).SetString(ranges[j][0], 10)
			if new(big.Int).Add(end, big.NewInt(1)).Cmp(start) == 0 {
				first, second = ids[i], ids[j]
			}
		}
	}
	call("MergeShards", map[string]any{"StreamName": name, "ShardToMerge": first, "AdjacentShardToMerge": second})
	put(40)
	run.Wait("records after a merge", current)

	run.Stop()
	put(50)
	before := run.Events(name)
	run.Start()
	run.Wait("what arrived while the source did not read", current)
	time.Sleep(time.Second)
	if got := run.Events(name) - before; got != 50 {
		t.Fatal("records read after the restart:", got)
	}
	if errs := run.Errors(); errs != "" {
		t.Fatal(errs)
	}

	if err := src.Check(ctx); err != nil {
		t.Fatal(err)
	}
	tables, err := src.Discover(ctx)
	if out, _ := json.Marshal(tables); err != nil || !strings.Contains(string(out), `"name":"v"`) {
		t.Fatal(string(out), err)
	}
}
