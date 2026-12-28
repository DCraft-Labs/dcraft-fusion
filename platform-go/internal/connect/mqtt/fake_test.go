package mqtt

// A broker written from the MQTT 5 standard, for what a real one cannot be asked to do at will:
// send a message again, forget a session, refuse a topic. TestLive runs against a real one.

import (
	"bufio"
	"encoding/binary"
	"io"
	"net"
	"slices"
	"strings"
	"sync"
	"testing"

	"dcraft/platform/internal/connect/files/feedtest"
)

type fake struct {
	t        *testing.T
	mu       sync.Mutex
	conn     net.Conn
	sessions map[string]bool
	retained map[string]string
	asked    []string // every filter that was subscribed
	refuse   string
	acks     chan uint16
}

func newFake(t *testing.T) (*fake, map[string]any) {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l.Close() })
	b := &fake{t: t, sessions: map[string]bool{}, retained: map[string]string{}, acks: make(chan uint16, 100)}
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			go b.serve(c)
		}
	}()
	return b, map[string]any{"host": "127.0.0.1", "port": l.Addr().(*net.TCPAddr).Port, "tls": false}
}

func packet(c net.Conn, kind byte, body []byte) {
	head := binary.AppendUvarint([]byte{kind << 4}, uint64(len(body)))
	_, _ = c.Write(append(head, body...))
}

func (b *fake) serve(c net.Conn) {
	defer c.Close()
	r := bufio.NewReader(c)
	for {
		head, err := r.ReadByte()
		if err != nil {
			return
		}
		n, err := binary.ReadUvarint(r)
		if err != nil {
			return
		}
		body := make([]byte, n)
		if _, err := io.ReadFull(r, body); err != nil {
			return
		}
		b.mu.Lock()
		switch head >> 4 {
		case pConnect:
			// protocol name (6 bytes), level, flags, keep alive, properties, client ID
			clean, rest := body[7]&2 != 0, body[10:]
			size, used := binary.Uvarint(rest)
			rest = rest[used+int(size):]
			id := string(rest[2 : 2+binary.BigEndian.Uint16(rest)])
			present := byte(0)
			if !clean {
				if b.sessions[id] {
					present = 1
				}
				b.sessions[id], b.conn = true, c
			}
			packet(c, pConnack, []byte{present, 0, 0})
		case pSubscribe:
			rest, codes := body[3:], []byte{body[0], body[1], 0}
			var filters []string
			for len(rest) > 0 {
				n := int(binary.BigEndian.Uint16(rest))
				filter := string(rest[2 : 2+n])
				rest = rest[3+n:]
				filters = append(filters, filter)
				code := byte(1)
				if filter == b.refuse {
					code = 0x87
				}
				codes = append(codes, code)
			}
			b.asked = append(b.asked, filters...)
			packet(c, pSuback, codes)
			for topic, payload := range b.retained {
				for _, filter := range filters {
					if strings.HasPrefix(topic, strings.TrimSuffix(filter, "+")) {
						b.publish(c, topic, payload, 0, 0x01)
					}
				}
			}
		case pPuback:
			b.acks <- binary.BigEndian.Uint16(body)
		case pPingreq:
			packet(c, pPingresp, nil)
		}
		b.mu.Unlock()
	}
}

func (b *fake) publish(c net.Conn, topic, payload string, id uint16, flags byte) {
	body := str(nil, topic)
	if id != 0 {
		flags |= 0x02
		body = binary.BigEndian.AppendUint16(body, id)
	}
	body = append(append(body, 0), payload...)
	head := binary.AppendUvarint([]byte{pPublish<<4 | flags}, uint64(len(body)))
	_, _ = c.Write(append(head, body...))
}

func (b *fake) send(topic, payload string, id uint16, flags byte) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.publish(b.conn, topic, payload, id, flags)
}

func (b *fake) subscribed() []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return slices.Clone(b.asked)
}

func TestSession(t *testing.T) {
	broker, set := newFake(t)
	set["topics"] = "readings = plant/+"
	broker.retained["plant/kept"] = `{"t":1}`
	run := feedtest.New(t, "mqtt", tableSchema, set, "readings")
	run.Start()
	run.Wait("the first load", func() bool { return run.Loads() == 1 && len(run.Rows("readings")) == 1 })

	// The confirmation comes in the order of the messages, and only when the row is stored.
	for i, payload := range []string{`{"t":2}`, `{"t":3}`, `{"t":4}`} {
		broker.send("plant/a", payload, uint16(i+1), 0)
	}
	for want := range uint16(3) {
		if got := <-broker.acks; got != want+1 {
			t.Fatal("confirmed", got, "instead of", want+1)
		}
		if n := len(run.Rows("readings")); n < int(want)+2 {
			t.Fatal("confirmed before the row was stored:", n)
		}
	}
	// A repeat is confirmed and not stored again. The same values as a new message are a new row.
	broker.send("plant/a", `{"t":4}`, 3, 0x08)
	<-broker.acks
	broker.send("plant/a", `{"t":4}`, 4, 0)
	<-broker.acks
	if n := run.Events("readings"); n != 5 {
		t.Fatal("events:", n)
	}

	run.Stop()
	broker.mu.Lock()
	broker.conn = nil
	broker.mu.Unlock()
	run.Start()
	run.Wait("the connection", func() bool {
		broker.mu.Lock()
		defer broker.mu.Unlock()
		return broker.conn != nil
	})
	broker.send("plant/b", `{"t":5}`, 5, 0)
	<-broker.acks
	if got := broker.subscribed(); len(got) != 1 {
		t.Fatal("a kept session must not be subscribed again:", got)
	}
	// The broker forgets the session: subscribe again, and the retained message is not doubled.
	run.Stop()
	broker.mu.Lock()
	clear(broker.sessions)
	broker.mu.Unlock()
	run.Start()
	run.Wait("the new subscription", func() bool { return len(broker.subscribed()) == 2 })
	broker.send("plant/a", `{"t":9}`, 7, 0)
	<-broker.acks
	if n := run.Events("readings"); n != 7 {
		t.Fatal("events:", n)
	}
}

func TestRefusedTopic(t *testing.T) {
	broker, set := newFake(t)
	set["topics"], broker.refuse = "readings = plant/+", "plant/+"
	run := feedtest.New(t, "mqtt", tableSchema, set, "readings")
	run.Start()
	run.Wait("the refusal", func() bool { return strings.Contains(run.Errors(), "does not allow to subscribe to plant/+") })
}
