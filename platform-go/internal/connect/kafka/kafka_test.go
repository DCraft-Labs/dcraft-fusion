package kafka

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/twmb/franz-go/pkg/kadm"
	"github.com/twmb/franz-go/pkg/kfake"
	"github.com/twmb/franz-go/pkg/kgo"

	"dcraft/platform/internal/connect"
	"dcraft/platform/internal/connect/files/feedtest"
	_ "dcraft/platform/internal/connect/localtest"
	"dcraft/platform/internal/netguard"
)

type broker struct {
	t   *testing.T
	cl  *kgo.Client
	adm *kadm.Client
	set map[string]any
}

func newBroker(t *testing.T, partitions int32, topic string) *broker {
	t.Helper()
	c, err := kfake.NewCluster(kfake.NumBrokers(1), kfake.SeedTopics(partitions, topic))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(c.Close)
	cl, err := kgo.NewClient(kgo.SeedBrokers(c.ListenAddrs()...), kgo.RecordPartitioner(kgo.ManualPartitioner()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cl.Close)
	return &broker{t: t, cl: cl, adm: kadm.NewClient(cl), set: map[string]any{"brokers": strings.Join(c.ListenAddrs(), ","), "tls": false}}
}

// put writes one message. An empty value is a tombstone.
func (b *broker) put(topic string, p int32, at int64, key, value string) {
	b.t.Helper()
	r := &kgo.Record{Topic: topic, Partition: p, Timestamp: time.UnixMilli(1_798_000_000_000 + at)}
	if key != "" {
		r.Key = []byte(key)
	}
	if value != "" {
		r.Value = []byte(value)
	}
	if err := b.cl.ProduceSync(context.Background(), r).FirstErr(); err != nil {
		b.t.Fatal(err)
	}
}

func TestRestartAndTombstones(t *testing.T) {
	b := newBroker(t, 1, "orders")
	b.put("orders", 0, 1, `{"id":1}`, `{"id":1,"price":1}`)
	b.put("orders", 0, 2, `{"id":2}`, `{"id":2,"price":2.5,"tags":["x"]}`)
	b.put("orders", 0, 3, `{"id":1}`, "")
	b.set["group"] = "dcraft-test"
	run := feedtest.New(t, "kafka", tableSchema, b.set, "orders")
	run.Start()
	run.Wait("the first load", func() bool { return run.Loads() == 1 })
	if rows := run.Rows("orders"); len(rows) != 1 || rows[`{"id":2}`] != `{"id":2,"price":2.5,"tags":["x"]}` {
		t.Fatal(rows)
	}
	run.Stop()

	b.put("orders", 0, 4, `{"id":3}`, `{"id":3,"note":"new column"}`)
	b.put("orders", 0, 5, `{"id":3}`, `{"id":3,"note":"second"}`)
	run.Start()
	run.Wait("new messages", func() bool { return strings.Contains(run.Rows("orders")[`{"id":3}`], "second") })
	run.Crash()
	b.put("orders", 0, 6, `{"id":3}`, "")
	run.Start()
	run.Wait("the deletion", func() bool { return len(run.Rows("orders")) == 1 }) // Rows also checks the positions
	if e := run.Errors(); e != "" {
		t.Fatal(e)
	}
	committed, err := b.adm.FetchOffsets(context.Background(), "dcraft-test")
	if o, ok := committed.Lookup("orders", 0); err != nil || !ok || o.At < 3 {
		t.Fatalf("the consumer group does not show the progress: %v %v", o, err)
	}
}

// A key that moves to another partition keeps its order, in a backlog and while running.
func TestKeyMovesToNewPartition(t *testing.T) {
	lookEvery = 300 * time.Millisecond
	b := newBroker(t, 2, "moves")
	for i := range 300 {
		b.put("moves", 0, int64(i), "k", fmt.Sprintf(`{"n":%d}`, i))
	}
	b.put("moves", 1, 1000, "k", `{"n":1000}`) // a smaller offset than the older messages
	run := feedtest.New(t, "kafka", tableSchema, b.set, "moves")
	run.Start()
	run.Wait("the first load", func() bool { return run.Loads() == 1 })
	if got := run.Rows("moves")[`{"_key":"k"}`]; got != `{"_key":"k","n":1000}` {
		t.Fatal(got)
	}
	res, err := b.adm.CreatePartitions(context.Background(), 1, "moves")
	if err == nil {
		err = res.Error()
	}
	if err != nil {
		t.Fatal(err)
	}
	b.cl.ForceMetadataRefresh()
	time.Sleep(200 * time.Millisecond)
	b.put("moves", 2, 2000, "k", `{"n":2000}`)
	run.Wait("the new partition", func() bool { return strings.Contains(run.Rows("moves")[`{"_key":"k"}`], "2000") })
}

func TestRetentionStopsTheSource(t *testing.T) {
	b := newBroker(t, 1, "short")
	for i := range 3 {
		b.put("short", 0, int64(i), "", fmt.Sprintf(`{"n":%d}`, i))
	}
	run := feedtest.New(t, "kafka", tableSchema, b.set, "short")
	run.Start()
	run.Wait("the first load", func() bool { return run.Loads() == 1 })
	if rows := run.Rows("short"); len(rows) != 3 || rows[`{"_offset":0,"_partition":0,"_topic":"short"}`] == "" {
		t.Fatal(rows)
	}
	run.Stop()
	for i := range 5 {
		b.put("short", 0, int64(10+i), "", `{"n":9}`)
	}
	var cut kadm.Offsets
	cut.Add(kadm.Offset{Topic: "short", Partition: 0, At: 6})
	if _, err := b.adm.DeleteRecords(context.Background(), cut); err != nil {
		t.Fatal(err)
	}
	run.Start()
	run.Wait("an error", func() bool { return run.Errors() != "" })
	if e := run.Errors(); !strings.Contains(e, "removed from the topic before they were read") || !strings.Contains(e, "Missing: 3") {
		t.Fatal(e)
	}
	if n := run.Events("short"); n != 3 {
		t.Fatalf("%d messages were sent after some were lost", n)
	}
}

func TestUnreadableMessageStops(t *testing.T) {
	b := newBroker(t, 1, "bad")
	b.put("bad", 0, 1, "a", `{"n":1}`)
	run := feedtest.New(t, "kafka", tableSchema, b.set, "bad")
	run.Start()
	run.Wait("the first load", func() bool { return run.Loads() == 1 })
	b.put("bad", 0, 2, "b", `{"n":2}`)
	b.put("bad", 0, 3, "c", `secretvalue`)
	b.put("bad", 0, 4, "d", `{"n":4}`)
	run.Wait("an error", func() bool { return run.Errors() != "" })
	if e := run.Errors(); !strings.Contains(e, "bad/0/2") || strings.Contains(e, "secretvalue") {
		t.Fatal(e)
	}
	if rows := run.Rows("bad"); len(rows) != 2 {
		t.Fatal(rows)
	}
	run.Stop()
	run.Set("leave_out", "bad/0/2")
	run.Start()
	run.Wait("what follows", func() bool { return len(run.Rows("bad")) == 3 })
}

func change(t *testing.T, l *layout, s *source, key, value string) string {
	t.Helper()
	r := &kgo.Record{Topic: "t", Timestamp: time.UnixMilli(5)}
	if key != "" {
		r.Key = []byte(key)
	}
	if value != "" {
		r.Value = []byte(value)
	}
	m, err := s.read(context.Background(), r)
	if err != nil {
		return err.Error()
	}
	if l.Mode == "" {
		if err := l.decide(s.o, "t", []*message{m}); err != nil {
			return err.Error()
		}
	}
	c, _, err := l.change(m)
	if err != nil {
		return err.Error()
	}
	raw, _ := json.Marshal([]any{c.Op, c.Key, c.Row, c.TS})
	return string(raw)
}

func TestDebezium(t *testing.T) {
	s := &source{o: &options{debezium: true}}
	l := &layout{}
	schema := `{"type":"struct","fields":[{"field":"before","optional":true,"type":"struct","fields":[{"field":"id","type":"int32"},{"field":"price","type":"bytes","name":"org.apache.kafka.connect.data.Decimal","parameters":{"scale":"2","connect.decimal.precision":"9"}},{"field":"at","type":"int64","name":"io.debezium.time.MicroTimestamp"},{"field":"doc","type":"string","optional":true}]},
	 {"field":"after","optional":true,"type":"struct","fields":[{"field":"id","type":"int32"},{"field":"price","type":"bytes","name":"org.apache.kafka.connect.data.Decimal","parameters":{"scale":"2","connect.decimal.precision":"9"}},{"field":"at","type":"int64","name":"io.debezium.time.MicroTimestamp"},{"field":"doc","type":"string","optional":true}]},
	 {"field":"source","type":"struct","fields":[{"field":"ts_ms","type":"int64"}]},{"field":"op","type":"string"}]}`
	event := func(before, after, op string) string {
		return `{"schema":` + schema + `,"payload":{"before":` + before + `,"after":` + after + `,"source":{"ts_ms":77},"op":"` + op + `"}}`
	}
	key := `{"schema":{"type":"struct","fields":[{"field":"id","type":"int32"}]},"payload":{"id":1}}`
	row := `{"id":1,"price":"B8Y=","at":1529507596945104,"doc":"x"}` // 0x07c6 = 1990
	for _, one := range []struct{ value, want string }{
		{event("null", row, "c"), `["INSERT",{"id":1},{"at":"2018-06-20T15:13:16.945104","doc":"x","id":1,"price":"19.90"},77]`},
		{event("null", row, "u"), `["UPDATE",{"id":1},{"at":"2018-06-20T15:13:16.945104","doc":"x","id":1,"price":"19.90"},77]`},
		{event(row, "null", "d"), `["DELETE",{"id":1},null,77]`},
		{"", `["DELETE",{"id":1},null,5]`},
		{event("null", strings.Replace(row, `"x"`, `"`+unavailable+`"`, 1), "u"), "REPLICA IDENTITY FULL"},
		{event(row, strings.Replace(row, `"x"`, `"`+unavailable+`"`, 1), "u"), `"doc":"x"`},
	} {
		if got := change(t, l, s, key, one.value); !strings.Contains(got, one.want) {
			t.Errorf("got  %s\nwant %s", got, one.want)
		}
	}
	if c, _ := l.columns().Find("price"); *c.Precision != 9 || *c.Scale != 2 {
		t.Error("the decimal column lost its size")
	}
}

// A named key field and a message key with the same value: a tombstone deletes the right row.
// When they differ, it must stop instead of deleting nothing.
func TestNamedKeyTombstone(t *testing.T) {
	s := &source{o: &options{keyFields: map[string][]string{"t": {"id"}}}}
	l := &layout{}
	change(t, l, s, "7", `{"id":7}`)
	if got := change(t, l, s, "7", ""); got != `["DELETE",{"id":7},null,5]` {
		t.Error(got)
	}
	l = &layout{}
	change(t, l, s, "customer-1", `{"id":7}`)
	if got := change(t, l, s, "customer-1", ""); !strings.Contains(got, "does not say which one") {
		t.Error(got)
	}
}

func TestDecimalText(t *testing.T) {
	for want, in := range map[string]struct {
		b     []byte
		scale int
	}{"19.90": {[]byte{7, 198}, 2}, "-0.01": {[]byte{255}, 2}, "-128": {[]byte{128}, 0}, "500": {[]byte{5}, -2}, "0.00": {nil, 2}} {
		if got := decimalText(in.b, in.scale); got != want {
			t.Errorf("got %s, want %s", got, want)
		}
	}
}

// The brokers name their own addresses, which are not the one that was entered.
func TestAnnouncedBrokersAreCheckedToo(t *testing.T) {
	c, err := kfake.NewCluster(kfake.NumBrokers(1), kfake.SeedTopics(1, "orders"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(c.Close)
	_, port, err := net.SplitHostPort(c.ListenAddrs()[0])
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("ALLOWED_INTERNAL_HOSTS", "localhost:"+port) // the entered name, not the announced 127.0.0.1
	s, err := open(t.Context(), connect.Settings{"brokers": "localhost:" + port, "tls": false, "topics": "orders"})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := s.Check(t.Context()); err == nil || !errors.Is(err, netguard.ErrInternal) || !connect.IsFatal(err) || !strings.Contains(err.Error(), "advertised.listeners") {
		t.Fatal("the announced address was called, or the reason is not told:", err)
	}
}
