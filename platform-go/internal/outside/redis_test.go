package outside

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"os"
	"slices"
	"testing"

	"dcraft/platform/internal/connect"
)

// feast builds a key as Feast does, version 3.
func feast(project string, names []string, values ...any) string {
	var b []byte
	put := func(kind uint32, v []byte) {
		b = binary.LittleEndian.AppendUint32(binary.LittleEndian.AppendUint32(b, kind), uint32(len(v)))
		b = append(b, v...)
	}
	b = binary.LittleEndian.AppendUint32(b, uint32(len(names)))
	for _, n := range names {
		put(feastString, []byte(n))
	}
	for _, v := range values {
		switch x := v.(type) {
		case string:
			put(feastString, []byte(x))
		case int64:
			put(feastInt64, binary.LittleEndian.AppendUint64(nil, uint64(x)))
		case int32:
			put(feastInt32, binary.LittleEndian.AppendUint32(nil, uint32(x)))
		}
	}
	return string(b) + project
}

func TestKeysOfFeast(t *testing.T) {
	// serialize_entity_key(EntityKey(join_keys=["id"], entity_values=[Value(int64_val=7)]), 3) + b"shop"
	if got := feast("shop", []string{"id"}, int64(7)); got != "\x01\x00\x00\x00\x02\x00\x00\x00\x02\x00\x00\x00id\x04\x00\x00\x00\x08\x00\x00\x00\x07\x00\x00\x00\x00\x00\x00\x00shop" {
		t.Fatalf("%q", got)
	}
	r := &redisSystem{project: "shop"}
	seven, anna := somebody(t, "7"), somebody(t, "Anna@x")
	for i, c := range []struct {
		key  string
		who  string
		want bool
	}{
		{feast("shop", []string{"id"}, int64(7)), "7", true}, {feast("shop", []string{"id"}, int32(7)), "7", true}, {feast("shop", []string{"id"}, "7"), "7", true},
		{feast("shop", []string{"id"}, int64(8)), "7", false}, {feast("other", []string{"id"}, int64(7)), "7", false}, {feast("shop", []string{"driver"}, int64(7)), "7", false},
		{feast("shop", []string{"city", "id"}, "7", "anna@X"), "anna", true}, {feast("shop", []string{"city", "id"}, "anna@x", "7"), "anna", false},
		{"seq:shop:clicks:" + feast("shop", []string{"id"}, int64(7)), "7", true}, {"seq:shop:7", "7", false}, {"", "7", false}, {"\xff\xff\xff\xffshop", "7", false},
	} {
		who := seven
		if c.who == "anna" {
			who = anna
		}
		if got := r.feastKey(c.key, "id", who); got != c.want {
			t.Errorf("%d: %v", i, got)
		}
	}
}

func TestLiveRedis(t *testing.T) {
	raw := os.Getenv("LIVE_ERASE_REDIS") // the settings of a Redis, whose database is emptied
	if raw == "" {
		t.Skip("LIVE_ERASE_REDIS is not set")
	}
	ctx := context.Background()
	p := &place{Way: "redis", Settings: connect.Settings{}, Items: []item{{Name: "session:{person}:*", Type: "key"}, {Name: "a*b[1]?:{person}", Type: "key"},
		{Name: "customers", Type: "hash"}, {Name: "active", Type: "set"}, {Name: "scores", Type: "sorted set"}}}
	if err := json.Unmarshal([]byte(raw), &p.Settings); err != nil {
		t.Fatal(err)
	}
	s, err := open(ctx, p)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	c := s.(*redisSystem).client
	if err := c.FlushDB(ctx).Err(); err != nil {
		t.Fatal(err)
	}
	mine := []string{"session:Anna@x:1", "session:anna@x:a:b", "session:anna@x:", "aXXb[1]?:ANNA@x", "ab[1]?:anna@x"}
	others := []string{"session:anna@xy:1", "session:xanna@x:1", "sessions:anna@x:1", "aXXb1?:anna@x", "ab[1]!:anna@x", "session:ben:anna@x", "session:anna@x"}
	for _, key := range append(slices.Clone(mine), others...) {
		c.Set(ctx, key, "1", 0)
	}
	c.HSet(ctx, "customers", "Anna@X", "a", "ben@x", "b")
	c.SAdd(ctx, "active", " anna@x", "ben@x")
	c.ZIncrBy(ctx, "scores", 1, "anna@x")
	c.ZIncrBy(ctx, "scores", 1, "ben@x")
	who := somebody(t, "anna@x")
	if _, err := s.Check(ctx); err != nil {
		t.Fatal(err)
	}
	for _, step := range []struct {
		do   func() (*report, error)
		want []int64
	}{
		{func() (*report, error) { return s.Look(ctx, who) }, []int64{3, 2, 1, 1, 1}},
		{func() (*report, error) { return s.Erase(ctx, who) }, []int64{3, 2, 1, 1, 1}},
		{func() (*report, error) { return s.Look(ctx, who) }, []int64{0, 0, 0, 0, 0}},
	} {
		r, err := step.do()
		if err != nil {
			t.Fatal(err)
		}
		for i, want := range step.want {
			if r.Parts[i].Rows != want {
				t.Errorf("%s: %d, want %d", r.Parts[i].Name, r.Parts[i].Rows, want)
			}
		}
	}
	if n := c.Exists(ctx, others...).Val(); n != int64(len(others)) {
		t.Errorf("%d of %d other keys are left", n, len(others))
	}
	if c.HLen(ctx, "customers").Val() != 1 || c.SCard(ctx, "active").Val() != 1 || c.ZCard(ctx, "scores").Val() != 1 {
		t.Error("somebody else was removed")
	}

	p.Way, p.Items = "feast", []item{{Name: "id"}}
	p.Settings["project"] = "shop"
	f, err := open(ctx, p)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	for _, v := range []any{"anna@x", "ben@x", int64(7)} {
		c.HSet(ctx, feast("shop", []string{"id"}, v), "\x01\x02", "x")
	}
	if r, err := f.Erase(ctx, who); err != nil || r.Parts[0].Rows != 1 {
		t.Fatalf("%+v %v", r, err)
	}
	if n := c.Exists(ctx, feast("shop", []string{"id"}, "ben@x"), feast("shop", []string{"id"}, int64(7))).Val(); n != 2 {
		t.Error("somebody else was removed from Feast")
	}
	p.Settings["password"] = "wrong"
	if w, err := open(ctx, p); err == nil {
		_, err = w.Check(ctx)
		t.Log(err)
	}
}
