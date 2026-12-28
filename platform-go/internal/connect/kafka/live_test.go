package kafka

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/twmb/franz-go/pkg/kadm"
	"github.com/twmb/franz-go/pkg/kgo"
	"github.com/twmb/franz-go/pkg/sasl/scram"
	"github.com/twmb/franz-go/pkg/sr"

	"dcraft/platform/internal/connect/files/feedtest"
)

type live struct {
	t    *testing.T
	opts []kgo.Opt
	cl   *kgo.Client
	adm  *kadm.Client
	set  map[string]any
	tail string // makes the names of this run its own
}

// newLive needs a throwaway Redpanda or Kafka with sign-in: LIVE_KAFKA is its address, "root" a
// superuser (SCRAM-SHA-512) and "reader" a user without rights (SCRAM-SHA-256), both with
// LIVE_KAFKA_PASSWORD. LIVE_REGISTRY is the address of its schema registry.
func newLive(t *testing.T) *live {
	at, password := os.Getenv("LIVE_KAFKA"), os.Getenv("LIVE_KAFKA_PASSWORD")
	if at == "" {
		t.Skip("LIVE_KAFKA is not set")
	}
	l := &live{t: t, tail: fmt.Sprint(time.Now().UnixNano())}
	l.opts = []kgo.Opt{kgo.SeedBrokers(at), kgo.SASL(scram.Auth{User: "root", Pass: password}.AsSha512Mechanism()), kgo.MetadataMinAge(100 * time.Millisecond)}
	l.cl = l.client(kgo.RecordPartitioner(kgo.ManualPartitioner()))
	l.adm = kadm.NewClient(l.cl)
	l.set = map[string]any{"brokers": at, "tls": false, "sign_in": "user name and password", "mechanism": "SCRAM-SHA-256", "username": "reader", "password": password}
	return l
}

func (l *live) client(more ...kgo.Opt) *kgo.Client {
	l.t.Helper()
	cl, err := kgo.NewClient(append(more, l.opts...)...)
	l.ok(err)
	l.t.Cleanup(cl.Close)
	return cl
}

func (l *live) ok(err error) {
	l.t.Helper()
	if err != nil {
		l.t.Fatal(err)
	}
}

func (l *live) topic(name string, partitions int32) string {
	l.t.Helper()
	name += "-" + l.tail
	_, err := l.adm.CreateTopic(context.Background(), partitions, 1, nil, name)
	l.ok(err)
	return name
}

func (l *live) allow(b *kadm.ACLBuilder) {
	l.t.Helper()
	res, err := l.adm.CreateACLs(context.Background(), b.ResourcePatternType(kadm.ACLPatternLiteral).Allow("User:reader").AllowHosts())
	l.ok(err)
	for _, r := range res {
		l.ok(r.Err)
	}
}

func rec(topic string, p int32, key, value string) *kgo.Record {
	r := &kgo.Record{Topic: topic, Partition: p, Key: []byte(key)}
	if value != "" {
		r.Value = []byte(value)
	}
	return r
}

func (l *live) put(all ...*kgo.Record) {
	l.t.Helper()
	l.ok(l.cl.ProduceSync(context.Background(), all...).FirstErr())
}

func TestLiveRights(t *testing.T) {
	l := newLive(t)
	name, group := l.topic("rights", 1), "group-"+l.tail
	l.put(rec(name, 0, "a", `{"n":1}`))
	l.set["topics"] = name
	check := func(change map[string]any, want string) {
		t.Helper()
		with := maps.Clone(l.set)
		maps.Copy(with, change)
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		src, err := open(ctx, with)
		if err == nil {
			err = src.Check(ctx)
			_ = src.Close()
		}
		if want == "" && err != nil || want != "" && (err == nil || !strings.Contains(err.Error(), want)) {
			t.Errorf("got %v, want %q", err, want)
		}
	}
	check(map[string]any{"password": "wrong"}, "refused the user name or password")
	check(map[string]any{"mechanism": "PLAIN"}, "Kafka")
	check(map[string]any{"tls": true}, "TLS and the sign-in")
	check(map[string]any{"sign_in": "nothing"}, "sign-in")
	check(nil, "right")
	l.allow(kadm.NewACLs().Topics(name).Operations(kadm.OpDescribe))
	check(nil, "rights Read and Describe on the topic")
	l.allow(kadm.NewACLs().Topics(name).Operations(kadm.OpRead))
	check(nil, "")
	check(map[string]any{"group": group}, "rights Read and Describe on the consumer group")
	l.allow(kadm.NewACLs().Groups(group).Operations(kadm.OpRead, kadm.OpDescribe))
	check(map[string]any{"group": group}, "")
	check(map[string]any{"registry_url": os.Getenv("LIVE_REGISTRY")}, "")
}

func TestLiveChanges(t *testing.T) {
	l := newLive(t)
	lookEvery = time.Second
	ctx := context.Background()
	name, group := l.topic("changes", 3), "group-"+l.tail
	l.allow(kadm.NewACLs().Topics(name).Operations(kadm.OpRead, kadm.OpDescribe))
	l.allow(kadm.NewACLs().Groups(group).Operations(kadm.OpRead, kadm.OpDescribe))
	const messages, keys = 90_000, 1000
	var all []*kgo.Record
	for i := range messages {
		all = append(all, rec(name, int32(i%keys%3), fmt.Sprint("k", i%keys), fmt.Sprintf(`{"n":%d}`, i)))
	}
	l.put(all...)
	l.put(rec(name, 0, "k0", ""))
	tx := l.client(kgo.RecordPartitioner(kgo.ManualPartitioner()), kgo.TransactionalID("tx-"+l.tail))
	transaction := func(how kgo.TransactionEndTry, key, value string) {
		t.Helper()
		l.ok(tx.BeginTransaction())
		l.ok(tx.ProduceSync(ctx, rec(name, 1, key, value)).FirstErr())
		l.ok(tx.EndTransaction(ctx, how))
	}
	transaction(kgo.TryCommit, "committed", `{"n":1}`)
	transaction(kgo.TryAbort, "aborted", `{"n":2}`) // the last thing in its partition

	l.set["topics"], l.set["group"] = name, group
	run := feedtest.New(t, "kafka", tableSchema, l.set, name)
	begin := time.Now()
	run.Start()
	run.Wait("the first load", func() bool { return run.Loads() == 1 })
	t.Logf("%d messages loaded in %s", messages, time.Since(begin).Round(time.Millisecond))
	good := func(what string, want map[string]string) {
		t.Helper()
		rows := run.Rows(name)
		for k, n := range want {
			got := rows[fmt.Sprintf(`{"_key":%q}`, k)]
			if n == "" && got != "" || n != "" && got != fmt.Sprintf(`{"_key":%q,"n":%s}`, k, n) {
				t.Errorf("%s: %s is %q, want n=%s", what, k, got, n)
			}
		}
		if len(rows) != keys {
			t.Errorf("%s: %d rows, want %d", what, len(rows), keys)
		}
	}
	good("load", map[string]string{"k0": "", "k1": "89001", "k999": "89999", "committed": "1", "aborted": ""})

	// The topic grows, and a key moves to a new partition where its offset is small.
	_, err := l.adm.CreatePartitions(ctx, 2, name)
	l.ok(err)
	time.Sleep(500 * time.Millisecond)
	l.cl.ForceMetadataRefresh()
	time.Sleep(500 * time.Millisecond)
	l.put(rec(name, 4, "k1", `{"n":100001}`))
	run.Wait("the new partition", func() bool { return strings.Contains(run.Rows(name)[`{"_key":"k1"}`], "100001") })
	run.Crash()
	transaction(kgo.TryAbort, "k2", `{"n":-1}`)
	l.put(rec(name, 4, "k1", `{"n":100002}`), rec(name, 3, "k3", ""), rec(name, 0, "k0", `{"n":7}`))
	run.Start()
	run.Wait("what came while it was stopped", func() bool {
		rows := run.Rows(name)
		return strings.Contains(rows[`{"_key":"k1"}`], "100002") && rows[`{"_key":"k3"}`] == "" && rows[`{"_key":"k0"}`] != ""
	})
	good("restart", map[string]string{"k0": "7", "k1": "100002", "k2": "89002", "k3": ""})
	run.Wait("the offsets in Kafka", func() bool {
		o, err := l.adm.FetchOffsets(ctx, group)
		at, ok := o.Lookup(name, 4)
		return err == nil && ok && at.At == 2
	})
	run.Stop()
	if e := run.Errors(); e != "" {
		t.Error(e)
	}

	// Removed before they were read: this must stop the source.
	l.put(rec(name, 0, "k0", `{"n":8}`), rec(name, 0, "k0", `{"n":9}`))
	ends, err := l.adm.ListEndOffsets(ctx, name)
	l.ok(err)
	end, _ := ends.Lookup(name, 0)
	cut := kadm.Offsets{}
	cut.AddOffset(name, 0, end.Offset, -1)
	_, err = l.adm.DeleteRecords(ctx, cut)
	l.ok(err)
	run.Start()
	run.Wait("the stop", func() bool { return strings.Contains(run.Errors(), "removed from the topic before they were read") })
}

func TestLiveRegistry(t *testing.T) {
	l := newLive(t)
	at := os.Getenv("LIVE_REGISTRY")
	if at == "" {
		t.Skip("LIVE_REGISTRY is not set")
	}
	ctx := context.Background()
	reg, err := sr.NewClient(sr.URLs(at))
	l.ok(err)
	create := func(subject string, s sr.Schema) uint32 {
		t.Helper()
		out, err := reg.CreateSchema(ctx, subject, s)
		if res := (*sr.ResponseError)(nil); errors.As(err, &res) {
			t.Fatalf("%s: %s", subject, res.Message)
		}
		l.ok(err)
		return uint32(out.ID)
	}
	one, two := l.topic("avro", 1), l.topic("proto", 1)
	l.allow(kadm.NewACLs().Topics(one, two).Operations(kadm.OpRead, kadm.OpDescribe))
	id := create(one+"-value", sr.Schema{Schema: avroText})
	b := append([]byte{0, 2, 14, 2, 4, 0x07, 0xc6}, 0, 1, 2, 0xff, 2, 2, 'c') // see TestAvro
	l.put(rec(one, 0, `{"id":7}`, withID(id, b)))
	create("kind"+l.tail, sr.Schema{Schema: protoText2, Type: sr.TypeProtobuf})
	// Redpanda does not know Confluent's own types.
	text := strings.NewReplacer(`import "confluent/type/decimal.proto";`, "", "confluent.type.Decimal price = 6;", "").Replace(protoText1)
	id = create(two+"-value", sr.Schema{Schema: text, Type: sr.TypeProtobuf, References: []sr.SchemaReference{{Name: "shop/kind.proto", Subject: "kind" + l.tail, Version: 1}}})
	l.put(rec(two, 0, "k", withID(id, []byte{2, 2, 8, 5, 16, 1})))

	l.set["registry_url"], l.set["topics"] = at, "avro-"+l.tail+",proto-"+l.tail
	run := feedtest.New(t, "kafka", tableSchema, l.set, one, two)
	run.Start()
	run.Wait("both topics", func() bool { return run.Loads() >= 2 || run.Errors() != "" })
	if got := run.Rows(one)[`{"id":7}`]; got != `{"amount":"19.90","at":"1970-01-01T00:00:00","day":"1969-12-31","id":7,"raw":"/w=="}` {
		t.Errorf("avro: %s %s", got, run.Errors())
	}
	if got := run.Rows(two)[`{"_key":"k"}`]; !strings.Contains(got, `"id":5,"kind":"FAST"`) {
		t.Errorf("protobuf: %s %s", got, run.Errors())
	}
}
