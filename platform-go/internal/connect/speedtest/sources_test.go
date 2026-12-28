package speedtest

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pkg/sftp"
	"github.com/twmb/franz-go/pkg/kadm"
	"github.com/twmb/franz-go/pkg/kgo"
	"golang.org/x/crypto/ssh"

	"dcraft/platform/internal/sshtunnel/sshtest"
)

func rowOf(i int) string {
	return fmt.Sprintf(`{"id":%d,"name":"customer %d x","price":"%d.25","note":"note %d"}`, i, i, i, i)
}

func ok(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func number(text string) int { n, _ := strconv.Atoi(text); return n }

// TestSpeedKafka needs a broker without sign-in: SPEED_KAFKA=127.0.0.1:19092
func TestSpeedKafka(t *testing.T) {
	n, at := wanted(t), os.Getenv("SPEED_KAFKA")
	if at == "" {
		t.Skip("SPEED_KAFKA is not set")
	}
	ctx, name := context.Background(), fmt.Sprint("speed-", time.Now().UnixNano())
	cl, err := kgo.NewClient(kgo.SeedBrokers(at), kgo.MaxBufferedRecords(100_000), kgo.ProducerLinger(20*time.Millisecond))
	ok(t, err)
	defer cl.Close()
	_, err = kadm.NewClient(cl).CreateTopic(ctx, 3, 1, nil, name)
	ok(t, err)
	for i := 1; i <= n; i++ {
		cl.Produce(ctx, &kgo.Record{Topic: name, Key: fmt.Appendf(nil, `{"id":%d}`, i), Value: []byte(rowOf(i))}, func(_ *kgo.Record, err error) {
			if err != nil {
				t.Error(err)
			}
		})
	}
	ok(t, cl.Flush(ctx))
	run(t, "kafka", "kafka", name, n, map[string]any{"brokers": at, "tls": false, "topics": name, "key_fields": name + ": id"}, nil)
}

func csvOf(n int) []byte {
	var b bytes.Buffer
	b.WriteString("id,name,price,note\n")
	for i := 1; i <= n; i++ {
		fmt.Fprintf(&b, "%d,customer %d x,%d.25,note %d\n", i, i, i, i)
	}
	return b.Bytes()
}

// TestSpeedSFTP reads one large CSV file from an SFTP server in this process.
func TestSpeedSFTP(t *testing.T) {
	n, folder := wanted(t), t.TempDir()
	ok(t, os.WriteFile(filepath.Join(folder, "rows.csv"), csvOf(n), 0o600))
	_, key, err := ed25519.GenerateKey(rand.Reader)
	ok(t, err)
	host, err := ssh.NewSignerFromKey(key)
	ok(t, err)
	config := &ssh.ServerConfig{PasswordCallback: func(ssh.ConnMetadata, []byte) (*ssh.Permissions, error) { return nil, nil }}
	config.AddHostKey(host)
	l, err := net.Listen("tcp", "127.0.0.1:0")
	ok(t, err)
	defer l.Close()
	go func() {
		for {
			raw, err := l.Accept()
			if err != nil {
				return
			}
			go serveSFTP(raw, config, folder)
		}
	}()
	address, port, _ := net.SplitHostPort(l.Addr().String())
	run(t, "files_sftp", "files", "t", n, map[string]any{"host": address, "port": number(port), "username": "reader", "password": "any", "host_key": sshtest.Line(host.PublicKey()),
		"tables": "t = *.csv", "column_types": "t: id long, price decimal(12,2)"}, nil)
}

func serveSFTP(raw net.Conn, config *ssh.ServerConfig, folder string) {
	_, channels, requests, err := ssh.NewServerConn(raw, config)
	if err != nil {
		return
	}
	go ssh.DiscardRequests(requests)
	for c := range channels {
		ch, asked, err := c.Accept()
		if err != nil {
			return
		}
		go func() {
			for r := range asked {
				_ = r.Reply(r.Type == "subsystem", nil)
				if r.Type == "subsystem" {
					if server, err := sftp.NewServer(ch, sftp.WithServerWorkingDirectory(folder), sftp.ReadOnly()); err == nil {
						_ = server.Serve()
					}
					_ = ch.Close()
				}
			}
		}()
	}
}

// TestSpeedS3 needs a bucket that holds sp/rows.csv: SPEED_S3 is a JSON file with the settings of the source.
func TestSpeedS3(t *testing.T) {
	n, path := wanted(t), os.Getenv("SPEED_S3")
	if path == "" {
		t.Skip("SPEED_S3 is not set")
	}
	raw, err := os.ReadFile(path)
	ok(t, err)
	set := map[string]any{}
	ok(t, json.Unmarshal(raw, &set))
	set["tables"], set["column_types"] = "t = sp/rows.csv", "t: id long, price decimal(12,2)"
	run(t, "files_s3", "files", "t", n, set, nil)
}

// pages answers with rows from (page-1)*size on.
func pages(b *bytes.Buffer, first, size, n int) {
	b.WriteString(`{"data":[`)
	for i := first; i < min(first+size, n+1); i++ {
		if i > first {
			b.WriteByte(',')
		}
		b.WriteString(rowOf(i))
	}
	b.WriteByte(']')
}

// delay is how long a stand-in for a web service thinks about an answer.
const delay = 5 * time.Millisecond

func TestSpeedREST(t *testing.T) {
	n := wanted(t)
	for _, way := range []struct{ name, paging, rest string }{
		{"pages, remembered", `{"type":"page","param":"page"}`, `,"complete":true`},
		{"pages, by time", `{"type":"page","param":"page"}`, `,"cursor":{"field":"id","param":"since","format":"number"}`},
		{"next, by time", `{"type":"cursor","param":"next","next":"next"}`, `,"cursor":{"field":"id","param":"since","format":"number"}`},
	} {
		t.Run(way.name, func(t *testing.T) {
			rows := n
			if strings.Contains(way.name, "remembered") {
				rows = min(n, 300_000)
			}
			const size = 1000
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				time.Sleep(delay)
				page := max(1, number(r.URL.Query().Get("page"))+number(r.URL.Query().Get("next")))
				var b bytes.Buffer
				pages(&b, (page-1)*size+1, size, rows)
				if page*size < rows {
					fmt.Fprintf(&b, `,"next":"%d"`, page+1)
				}
				b.WriteByte('}')
				_, _ = w.Write(b.Bytes())
			}))
			defer server.Close()
			run(t, "rest", "rest", "t", rows, map[string]any{"url": server.URL, "auth": "none", "requests_per_second": 1000, "requests_at_once": 8, "poll_seconds": 600,
				"tables": `[{"name":"t","path":"/rows","items":"data","key":"id","paging":` + way.paging + way.rest + `}]`}, nil)
		})
	}
}

func TestSpeedMCP(t *testing.T) {
	n := wanted(t)
	for _, complete := range []bool{true, false} {
		t.Run(fmt.Sprint("remembered ", complete), func(t *testing.T) {
			rows := n
			if complete {
				rows = min(n, 300_000)
			}
			const size = 1000
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var ask struct {
					ID     int
					Method string
					Params struct{ Arguments struct{ Cursor string } }
				}
				_ = json.NewDecoder(r.Body).Decode(&ask)
				w.Header().Set("Content-Type", "application/json")
				if ask.Method == "tools/list" {
					fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%d,"result":{"tools":[{"name":"rows","annotations":{"readOnlyHint":true}}]}}`, ask.ID)
					return
				}
				time.Sleep(delay)
				page := max(1, number(ask.Params.Arguments.Cursor))
				var b bytes.Buffer
				pages(&b, (page-1)*size+1, size, rows)
				if page*size < rows {
					fmt.Fprintf(&b, `,"next":"%d"`, page+1)
				}
				b.WriteByte('}')
				text, _ := json.Marshal(b.String())
				fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%d,"result":{"resultType":"complete","content":[{"type":"text","text":%s}]}}`, ask.ID, text)
			}))
			defer server.Close()
			run(t, "mcp_tool", "mcp_tool", "t", rows, map[string]any{"url": server.URL + "/mcp", "auth": "none", "requests_per_second": 1000, "poll_seconds": 600,
				"tables": fmt.Sprintf(`[{"name":"t","tool":"rows","items":"data","key":"id","complete":%v,"page":{"argument":"cursor","next":"next"}}]`, complete)}, nil)
		})
	}
}

// TestSpeedKinesis has eight shards that give 10,000 records at a time, as fast as they are asked.
func TestSpeedKinesis(t *testing.T) {
	n := wanted(t)
	const shards, most = 8, 10_000
	each, now := n/shards, float64(time.Now().UnixMilli())/1000
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var in struct{ ShardIterator, ShardID, StartingSequenceNumber string }
		_ = json.NewDecoder(r.Body).Decode(&in)
		var b bytes.Buffer
		switch _, op, _ := strings.Cut(r.Header.Get("X-Amz-Target"), "."); op {
		case "DescribeStreamSummary":
			fmt.Fprintf(&b, `{"StreamDescriptionSummary":{"RetentionPeriodHours":24,"StreamCreationTimestamp":%f}}`, now)
		case "ListShards":
			b.WriteString(`{"Shards":[`)
			for i := range shards {
				fmt.Fprintf(&b, `%s{"ShardId":"%d"}`, strings.Repeat(",", min(i, 1)), i)
			}
			b.WriteString(`]}`)
		case "GetShardIterator":
			fmt.Fprintf(&b, `{"ShardIterator":"%s|0"}`, in.ShardID)
		case "GetRecords":
			shard, from, _ := strings.Cut(in.ShardIterator, "|")
			first := number(from)
			last := min(first+most, each)
			b.WriteString(`{"Records":[`)
			for i := first; i < last; i++ {
				raw, _ := json.Marshal([]byte(rowOf(number(shard)*each + i + 1)))
				fmt.Fprintf(&b, `%s{"SequenceNumber":"%d","PartitionKey":"%d","ApproximateArrivalTimestamp":%f,"Data":%s}`, strings.Repeat(",", min(i-first, 1)), i+1, i, now, raw)
			}
			fmt.Fprintf(&b, `],"NextShardIterator":"%s|%d","MillisBehindLatest":%d}`, shard, last, (each-last)*10)
		}
		_, _ = w.Write(b.Bytes())
	}))
	defer server.Close()
	run(t, "kinesis", "kinesis", "sp", each*shards, map[string]any{"region": "eu-central-1", "endpoint": server.URL, "sign_in": "access key", "access_key_id": "test",
		"secret_access_key": "test", "streams": "sp", "key_fields": "sp: id"}, nil)
}

// TestSpeedMQTT needs a broker that takes the user "sensor" with the password "secret" and lets
// many messages wait for their confirmation: SPEED_MQTT=127.0.0.1:18830
func TestSpeedMQTT(t *testing.T) {
	n, broker := wanted(t), os.Getenv("SPEED_MQTT")
	if broker == "" {
		t.Skip("SPEED_MQTT is not set")
	}
	host, port, _ := net.SplitHostPort(broker)
	for _, version := range []string{"3.1.1", "5"} {
		t.Run(version, func(t *testing.T) {
			root := fmt.Sprint("sp", time.Now().UnixNano())
			run(t, "mqtt", "mqtt", "t", n, map[string]any{"host": host, "port": number(port), "tls": false, "username": "sensor", "password": "secret", "version": version,
				"client_id": root, "topics": "t = " + root + "/#", "key_fields": "t: id"}, func() {
				const senders = 4
				for s := range senders {
					go publish(t, broker, fmt.Sprint(root, "-", s), root+"/a", s, senders, n)
				}
			})
		})
	}
}

// publish sends rows first+1, first+1+by, ... at quality 1, with 5,000 on their way at most.
func publish(t *testing.T, broker, id, topic string, first, by, n int) {
	con, err := net.Dial("tcp", broker)
	if err != nil {
		t.Error(err)
		return
	}
	defer con.Close()
	text := func(b []byte, s string) []byte {
		return append(binary.BigEndian.AppendUint16(b, uint16(len(s))), s...)
	}
	packet := func(out []byte, kind byte, body []byte) []byte {
		return append(binary.AppendUvarint(append(out, kind), uint64(len(body))), body...)
	}
	hello := text(text(text(append(text(nil, "MQTT"), 4, 0xC2, 2, 88), id), "sensor"), "secret")
	_, _ = con.Write(packet(nil, 0x10, hello))
	head := make([]byte, 4)
	if _, err := io.ReadFull(con, head); err != nil || head[3] != 0 {
		t.Error("the broker refused the sender", err)
		return
	}
	room, all := make(chan struct{}, 5000), (n-first+by-1)/by
	confirmed := make(chan struct{})
	go func() {
		defer close(confirmed)
		ack := make([]byte, 4)
		for range all {
			if _, err := io.ReadFull(con, ack); err != nil {
				return
			}
			<-room
		}
	}()
	var out []byte
	for k := range all {
		select {
		case room <- struct{}{}:
		default:
			_, _ = con.Write(out)
			out = nil
			room <- struct{}{}
		}
		out = packet(out, 0x32, append(binary.BigEndian.AppendUint16(text(nil, topic), uint16(k%60000+1)), rowOf(first+1+k*by)...))
		if len(out) > 1<<16 {
			_, _ = con.Write(out)
			out = nil
		}
	}
	_, _ = con.Write(out)
	<-confirmed
}

// TestSpeedWebhook sends signed events over connections that stay open.
func TestSpeedWebhook(t *testing.T) {
	n := wanted(t)
	t.Setenv("CONNECT_WEBHOOK_LISTEN", "127.0.0.1:18184")
	for _, way := range []struct{ senders, entries int }{{200, 1}, {2000, 1}, {20, 1000}} {
		t.Run(fmt.Sprintf("%d senders, %d in a request", way.senders, way.entries), func(t *testing.T) {
			run(t, "webhook", "webhook", "events", n, map[string]any{"endpoint": "speed", "address": "a1", "scheme": "generic",
				"signature_header": "X-Signature", "secret": "speed-secret-of-a-test", "split_lists": way.entries > 1}, func() {
				cl := &http.Client{Transport: &http.Transport{MaxIdleConnsPerHost: way.senders}}
				var next atomic.Int64
				for range way.senders {
					go func() {
						for {
							at := int(next.Add(int64(way.entries))) - way.entries + 1
							if at > n {
								return
							}
							deliver(cl, at, min(way.entries, n-at+1), way.entries > 1)
						}
					}()
				}
			})
		})
	}
}

func deliver(cl *http.Client, first, count int, list bool) {
	body := rowOf(first)
	if list {
		all := make([]string, count)
		for i := range all {
			all[i] = rowOf(first + i)
		}
		body = "[" + strings.Join(all, ",") + "]"
	}
	h := hmac.New(sha256.New, []byte("speed-secret-of-a-test"))
	h.Write([]byte(body))
	for {
		r, _ := http.NewRequest(http.MethodPost, "http://127.0.0.1:18184/hooks/a1/speed", strings.NewReader(body))
		r.Header.Set("X-Signature", hex.EncodeToString(h.Sum(nil)))
		res, err := cl.Do(r)
		if err != nil {
			time.Sleep(20 * time.Millisecond)
			continue
		}
		_, _ = io.Copy(io.Discard, res.Body)
		_ = res.Body.Close()
		if res.StatusCode == http.StatusOK {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
}
