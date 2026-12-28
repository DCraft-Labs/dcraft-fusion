// Package mqtt reads the messages of sensors and machines from an MQTT broker, one table per topic filter.
//
// The client is written from the MQTT 3.1.1 and 5 standards and does only what a subscriber needs.
// It confirms a message (PUBACK) after its row is stored, so that the broker sends it again after a
// crash. OPC UA is not spoken: it needs a gateway that publishes to MQTT.
package mqtt

import (
	"bufio"
	"context"
	"crypto/tls"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"sync"
	"time"

	"dcraft/platform/internal/connect"
)

const (
	pConnect    = 1
	pConnack    = 2
	pPublish    = 3
	pPuback     = 4
	pSubscribe  = 8
	pSuback     = 9
	pPingreq    = 12
	pPingresp   = 13
	pDisconnect = 14

	maxPacket = 4 << 20 // larger messages are refused; sensors send small ones
	inFlight  = 5000    // messages the broker may send before one is confirmed (MQTT 5)
)

var keepAlive = 30 * time.Second // a variable for the tests

type login struct {
	address            string
	tls                *tls.Config // nil: without encryption
	v5                 bool
	clientID           string
	username, password string
	clean              bool   // forget what the broker kept for this client id
	keepSeconds        uint32 // how long the broker keeps the session after the connection ends (MQTT 5)
}

type publish struct {
	topic       string
	payload     []byte
	id          uint16 // 0: sent once, nothing to confirm
	dup, retain bool
}

type client struct {
	conn    net.Conn
	r       *bufio.Reader
	v5      bool
	session bool // the broker still knew this client id
	in      chan publish
	subacks chan []byte
	done    chan struct{}

	mu     sync.Mutex // writing
	err    error
	once   sync.Once
	nextID uint16
}

func dial(ctx context.Context, l login) (*client, error) {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	conn, err := connect.Dial(ctx, "tcp", l.address)
	if err != nil {
		return nil, err
	}
	_ = conn.SetDeadline(time.Now().Add(20 * time.Second))
	if l.tls != nil {
		secured := tls.Client(conn, l.tls)
		if err := secured.HandshakeContext(ctx); err != nil {
			_ = conn.Close()
			var cert *tls.CertificateVerificationError
			if errors.As(err, &cert) {
				return nil, connect.Fatal(fmt.Errorf("the certificate of the broker is not trusted: %w. Enter its CA certificate", cert.Err))
			}
			return nil, fmt.Errorf("the encrypted connection to the broker failed. Check whether this port speaks TLS: %w", err)
		}
		conn = secured
	}
	c := &client{conn: conn, r: bufio.NewReaderSize(conn, 64<<10), v5: l.v5, in: make(chan publish, inFlight), subacks: make(chan []byte, 1), done: make(chan struct{})}
	if err := c.hello(l); err != nil {
		_ = conn.Close()
		return nil, err
	}
	_ = conn.SetDeadline(time.Time{})
	go c.read()
	go c.ping()
	return c, nil
}

func str(b []byte, s string) []byte {
	return append(binary.BigEndian.AppendUint16(b, uint16(len(s))), s...)
}

func (c *client) send(kind, flags byte, body []byte) error {
	out := []byte{kind<<4 | flags}
	for n := len(body); ; {
		digit := byte(n % 128)
		if n /= 128; n > 0 {
			digit |= 0x80
		}
		out = append(out, digit)
		if n == 0 {
			break
		}
	}
	return c.write(append(out, body...))
}

func (c *client) write(packets []byte) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	_ = c.conn.SetWriteDeadline(time.Now().Add(keepAlive))
	_, err := c.conn.Write(packets)
	return err
}

func (c *client) packet() (kind, flags byte, body []byte, err error) {
	head, err := c.r.ReadByte()
	if err != nil {
		return 0, 0, nil, err
	}
	n, err := binary.ReadUvarint(c.r) // the same encoding as MQTT's variable byte integer
	if err != nil {
		return 0, 0, nil, err
	}
	if n > maxPacket {
		return 0, 0, nil, connect.Fatal(fmt.Errorf("the broker sent a message of %d bytes, and at most %d are read", n, maxPacket))
	}
	body = make([]byte, n)
	_, err = io.ReadFull(c.r, body)
	return head >> 4, head & 0x0f, body, err
}

func (c *client) hello(l login) error {
	level := byte(4)
	if l.v5 {
		level = 5
	}
	var flags byte
	if l.clean {
		flags |= 0x02
	}
	if l.username != "" {
		flags |= 0x80
	}
	if l.password != "" {
		flags |= 0x40
	}
	b := append(str(nil, "MQTT"), level, flags)
	b = binary.BigEndian.AppendUint16(b, uint16(keepAlive/time.Second))
	if l.v5 {
		props := binary.BigEndian.AppendUint32([]byte{0x11}, l.keepSeconds)   // session expiry interval
		props = binary.BigEndian.AppendUint16(append(props, 0x21), inFlight)  // receive maximum
		props = binary.BigEndian.AppendUint32(append(props, 0x27), maxPacket) // maximum packet size
		b = append(append(b, byte(len(props))), props...)
	}
	b = str(b, l.clientID)
	if l.username != "" {
		b = str(b, l.username)
	}
	if l.password != "" {
		b = str(b, l.password)
	}
	if err := c.send(pConnect, 0, b); err != nil {
		return fmt.Errorf("could not greet the broker: %w", err)
	}
	kind, _, body, err := c.packet()
	if err != nil || kind != pConnack || len(body) < 2 {
		return fmt.Errorf("the broker did not answer as an MQTT broker does. Check the port, TLS and the protocol version: %v", err)
	}
	c.session = body[0]&1 == 1
	switch code := body[1]; {
	case code == 0:
		return nil
	case code == 4, code == 5, code == 0x86, code == 0x87:
		return connect.Fatal(errors.New("the broker did not accept the user name and password, or does not allow this client"))
	case code == 1, code == 0x84:
		return connect.Fatal(errors.New("the broker does not speak this version of MQTT. Choose the other one"))
	case code == 2, code == 0x85:
		return connect.Fatal(errors.New("the broker did not accept the client ID"))
	default:
		return fmt.Errorf("the broker refused the connection (code %d)", code)
	}
}

// fail keeps the first reason and ends the connection.
func (c *client) fail(err error) {
	c.once.Do(func() {
		c.err = err
		close(c.done)
		_ = c.conn.Close()
	})
}

func (c *client) reason() error {
	<-c.done
	return c.err
}

func (c *client) read() {
	for {
		_ = c.conn.SetReadDeadline(time.Now().Add(keepAlive + keepAlive/2))
		kind, flags, body, err := c.packet()
		if err != nil {
			c.fail(fmt.Errorf("the connection to the broker broke: %w", err))
			return
		}
		switch kind {
		case pPublish:
			m, err := c.publication(flags, body)
			if err != nil {
				c.fail(err)
				return
			}
			select {
			case c.in <- m:
			case <-c.done:
				return
			}
		case pSuback:
			select {
			case c.subacks <- body:
			default:
			}
		case pPingresp:
		case pDisconnect:
			c.fail(disconnected(body))
			return
		default:
			c.fail(fmt.Errorf("the broker sent a packet that was not asked for (type %d)", kind))
			return
		}
	}
}

func disconnected(body []byte) error {
	code := byte(0)
	if len(body) > 0 {
		code = body[0]
	}
	if code == 0x8e {
		return connect.Fatal(errors.New("another client connected with the same client ID, so the broker ended this connection. Give every source its own client ID"))
	}
	return fmt.Errorf("the broker ended the connection (code %d)", code)
}

var errShort = errors.New("the broker sent a message that is cut off")

func (c *client) publication(flags byte, b []byte) (publish, error) {
	m := publish{dup: flags&0x08 != 0, retain: flags&0x01 != 0}
	if len(b) < 2 || len(b) < 2+int(binary.BigEndian.Uint16(b)) {
		return m, errShort
	}
	n := int(binary.BigEndian.Uint16(b))
	m.topic, b = string(b[2:2+n]), b[2+n:]
	if flags&0x06 != 0 {
		if len(b) < 2 {
			return m, errShort
		}
		m.id, b = binary.BigEndian.Uint16(b), b[2:]
	}
	if c.v5 { // properties, none of which changes what a subscriber does
		size, used := binary.Uvarint(b)
		if used <= 0 || size > uint64(len(b)-used) {
			return m, errShort
		}
		b = b[used+int(size):]
	}
	m.payload = b
	return m, nil
}

func (c *client) ping() {
	tick := time.NewTicker(keepAlive / 2)
	defer tick.Stop()
	for {
		select {
		case <-c.done:
			return
		case <-tick.C:
			if err := c.send(pPingreq, 0, nil); err != nil {
				c.fail(fmt.Errorf("the connection to the broker broke: %w", err))
				return
			}
		}
	}
}

// subscribe asks for the filters at quality 1 and returns once the broker accepted them.
func (c *client) subscribe(ctx context.Context, filters []string) error {
	c.nextID++
	b := binary.BigEndian.AppendUint16(nil, c.nextID)
	if c.v5 {
		b = append(b, 0) // no properties
	}
	for _, f := range filters {
		b = append(str(b, f), 1)
	}
	if err := c.send(pSubscribe, 0x02, b); err != nil {
		return fmt.Errorf("could not subscribe: %w", err)
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-c.done:
		return c.err
	case <-time.After(20 * time.Second):
		return errors.New("the broker did not answer the subscription")
	case ack := <-c.subacks:
		if len(ack) < 2 {
			return errShort
		}
		codes := ack[2:]
		if c.v5 {
			size, used := binary.Uvarint(codes)
			if used <= 0 || size > uint64(len(codes)-used) {
				return errShort
			}
			codes = codes[used+int(size):]
		}
		if len(codes) != len(filters) {
			return errShort
		}
		for i, code := range codes {
			if code >= 0x80 {
				return connect.Fatal(fmt.Errorf("the broker does not allow to subscribe to %s. Give the user the right to read this topic", filters[i]))
			}
		}
		return nil
	}
}

// confirm tells the broker that these messages are stored, all in one write.
func (c *client) confirm(ids []uint16) error {
	if len(ids) == 0 {
		return nil
	}
	out := make([]byte, 0, 4*len(ids))
	for _, id := range ids {
		out = binary.BigEndian.AppendUint16(append(out, pPuback<<4, 2), id)
	}
	return c.write(out)
}

func (c *client) close() {
	_ = c.send(pDisconnect, 0, nil)
	c.fail(errors.New("closed"))
}
