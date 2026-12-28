package outside

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/twmb/franz-go/pkg/kadm"
	"github.com/twmb/franz-go/pkg/kgo"

	"dcraft/platform/internal/connect"
)

// Against a real Kafka without sign-in: LIVE_ERASE_KAFKA=127.0.0.1:29092
func TestLiveKafka(t *testing.T) {
	at := os.Getenv("LIVE_ERASE_KAFKA")
	if at == "" {
		t.Skip("LIVE_ERASE_KAFKA is not set")
	}
	ctx := context.Background()
	cl, err := kgo.NewClient(kgo.SeedBrokers(at))
	if err != nil {
		t.Fatal(err)
	}
	defer cl.Close()
	adm, tail := kadm.NewClient(cl), "-"+time.Now().Format("150405.000")
	text := func(s string) *string { return &s }
	make := func(name string, partitions int32, configs map[string]*string) string {
		name += tail
		if _, err := adm.CreateTopic(ctx, partitions, 1, configs, name); err != nil {
			t.Fatal(err)
		}
		return name
	}
	compact := make("compact", 3, map[string]*string{"cleanup.policy": text("compact"), "segment.ms": text("1000"), "min.cleanable.dirty.ratio": text("0.01"), "delete.retention.ms": text("0")})
	values := make("values", 1, map[string]*string{"cleanup.policy": text("compact")})
	timed := make("timed", 2, map[string]*string{"retention.ms": text("3600000"), "segment.ms": text("3600000")})
	forever := make("forever", 1, map[string]*string{"retention.ms": text("-1"), "retention.bytes": text("1000000")})
	empty := make("empty", 1, nil)
	send := func(topic, key, value string) {
		t.Helper()
		r := &kgo.Record{Topic: topic, Value: []byte(value)}
		if key != "" {
			r.Key = []byte(key)
		}
		if value == "" {
			r.Value = nil
		}
		if err := cl.ProduceSync(ctx, r).FirstErr(); err != nil {
			t.Fatal(err)
		}
	}
	for _, k := range []string{"Anna@x", "anna@x", "ben@x", "annas@x"} {
		send(compact, k, `{"n":1}`)
		send(compact, k, `{"n":2}`)
	}
	send(values, "order-1", `{"customer":{"mail":"anna@x"}}`)
	send(values, "order-2", `{"customer":{"mail":"anna@x"}}`)
	send(values, "order-2", `{"customer":{"mail":"ben@x"}}`) // the order went to somebody else
	send(values, "order-3", `{"op":"u","source":{"ts_ms":1},"before":null,"after":{"customer":{"mail":"ANNA@x"}}}`)
	send(timed, "", `{"mail":"anna@x"}`)
	send(forever, "", `{"mail":"anna@x"}`)
	send(forever, "", "not JSON")

	p := &place{Way: "kafka", Now: time.Now().UTC(), Settings: connect.Settings{"brokers": at, "tls": false}, Items: []item{{Name: compact},
		{Name: values, Column: "customer.mail", InValue: true}, {Name: timed, Column: "mail", InValue: true}, {Name: forever, Column: "mail", InValue: true}, {Name: empty}}}
	s, err := open(ctx, p)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	r, err := s.Check(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Log(strings.Join(r.Notes, "\n"))
	who := somebody(t, "anna@x")
	r, err = s.Erase(ctx, who)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("%+v", r)
	for i, want := range []struct {
		rows   int64
		effect string
		until  bool
		stuck  string
	}{{4, "tombstone", false, ""}, {3, "tombstone", false, ""}, {1, "expires", true, ""}, {1, "none", false, "could not be read"}, {0, "none", false, ""}} {
		got := r.Parts[i]
		if got.Rows != want.rows || got.Effect != want.effect || (got.Until != nil) != want.until || (want.stuck == "") != (got.Stuck == "") || !strings.Contains(got.Stuck, want.stuck) {
			t.Errorf("%d: %+v", i, got)
		}
	}
	if d := time.Until(*r.Parts[2].Until); d < 2*time.Hour || d > 2*time.Hour+20*time.Minute {
		t.Errorf("gone in %s", d)
	}
	if !strings.Contains(r.Notes[0], "2 tombstone") || !strings.Contains(r.Notes[1], "2 tombstone") {
		t.Errorf("%v", r.Notes)
	}
	if r, err = s.Erase(ctx, who); err != nil || !strings.Contains(strings.Join(r.Notes, ""), ": 0 tombstone") {
		t.Fatalf("a second time: %+v %v", r, err)
	}
	// Kafka closes a file only when another message comes, and then cleans up.
	each, err := kgo.NewClient(kgo.SeedBrokers(at), kgo.RecordPartitioner(kgo.ManualPartitioner()))
	if err != nil {
		t.Fatal(err)
	}
	defer each.Close()
	until := time.Now().Add(90 * time.Second)
	for p.Items = p.Items[:1]; ; {
		for n := range int32(3) {
			if err := each.ProduceSync(ctx, &kgo.Record{Topic: compact, Partition: n, Key: []byte("tick"), Value: []byte("1")}).FirstErr(); err != nil {
				t.Fatal(err)
			}
		}
		if r, err = s.Look(ctx, who); err != nil {
			t.Fatal(err)
		}
		if r.Left == 0 {
			break
		}
		if time.Now().After(until) {
			t.Fatalf("still there: %+v", r)
		}
		time.Sleep(3 * time.Second)
	}
}
