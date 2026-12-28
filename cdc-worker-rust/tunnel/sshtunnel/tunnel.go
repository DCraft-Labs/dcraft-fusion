// Package sshtunnel reaches a server through an SSH server (a bastion). The SSH server must show
// the key that a person confirmed; there is no way to switch that off.
//
// This file exists twice, because the capture worker is built from its own folder:
// platform-go/internal/sshtunnel and cdc-worker-rust/tunnel/sshtunnel. A test compares them.
package sshtunnel

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/ssh"
)

const (
	dialTimeout  = 15 * time.Second
	loginTimeout = 20 * time.Second
	keepAlive    = 15 * time.Second // also how long an answer to it may take
	lastWords    = 10 * time.Second // what the server may still send after the client has ended
)

// Settings say how to log in to the SSH server. With a PrivateKey the password is not used.
type Settings struct {
	Host       string `json:"host"`
	Port       int    `json:"port"`
	User       string `json:"user"`
	Password   string `json:"password"`
	PrivateKey string `json:"private_key"`
	Passphrase string `json:"passphrase"`
	HostKey    string `json:"host_key"` // as in known_hosts, without the name: "ssh-ed25519 AAAA…"

	// Dial makes the connection to the SSH server, to check where it leads. Without it any address is allowed.
	Dial func(ctx context.Context, network, address string) (net.Conn, error) `json:"-"`
}

// Refused is an error that a person has to solve. Trying again does not help.
type Refused struct{ reason string }

func (r Refused) Error() string { return r.reason }

func refused(format string, a ...any) error { return Refused{fmt.Sprintf(format, a...)} }

// Tunnel holds one SSH connection, and makes a new one when it broke. Safe for concurrent use.
type Tunnel struct {
	at     string
	dial   func(ctx context.Context, network, address string) (net.Conn, error)
	config ssh.ClientConfig

	mu     sync.Mutex
	client *ssh.Client
	closed bool
}

// Open logs in to the SSH server.
func Open(ctx context.Context, s Settings) (*Tunnel, error) {
	t, err := prepare(s)
	if err != nil {
		return nil, err
	}
	if _, err := t.connection(ctx); err != nil {
		return nil, err
	}
	return t, nil
}

func prepare(s Settings) (*Tunnel, error) {
	if s.Port == 0 {
		s.Port = 22
	}
	if s.Host == "" || s.User == "" || s.Port < 1 || s.Port > 65535 {
		return nil, refused("the SSH tunnel needs a host, a valid port and a user name")
	}
	if strings.TrimSpace(s.HostKey) == "" {
		return nil, refused("nobody has confirmed the key of the SSH server %s yet. Edit the source, read the key of the server and confirm its fingerprint", s.Host)
	}
	known, _, _, _, err := ssh.ParseAuthorizedKey([]byte(s.HostKey))
	if err != nil {
		return nil, refused("the stored key of the SSH server %s cannot be read. Read it from the server again and confirm it", s.Host)
	}
	t := &Tunnel{at: net.JoinHostPort(s.Host, strconv.Itoa(s.Port)), dial: s.Dial}
	if t.dial == nil {
		t.dial = (&net.Dialer{Timeout: dialTimeout}).DialContext
	}
	t.config = ssh.ClientConfig{
		User:              s.User,
		HostKeyAlgorithms: []string{known.Type()},
		HostKeyCallback: func(_ string, _ net.Addr, shown ssh.PublicKey) error {
			if !slices.Equal(shown.Marshal(), known.Marshal()) {
				return refused("the SSH server %s shows another key (%s) than the confirmed one (%s). Either the server was set up again, or somebody else answers. "+
					"Ask the people who run it, and confirm the new key only if they changed it", s.Host, ssh.FingerprintSHA256(shown), ssh.FingerprintSHA256(known))
			}
			return nil
		},
	}
	if known.Type() == ssh.KeyAlgoRSA {
		t.config.HostKeyAlgorithms = []string{ssh.KeyAlgoRSASHA512, ssh.KeyAlgoRSASHA256}
	}
	if strings.TrimSpace(s.PrivateKey) == "" {
		if s.Password == "" {
			return nil, refused("the SSH tunnel needs a password or a private key")
		}
		answer := func(_, _ string, questions []string, _ []bool) ([]string, error) {
			return slices.Repeat([]string{s.Password}, len(questions)), nil
		}
		t.config.Auth = []ssh.AuthMethod{ssh.Password(s.Password), ssh.KeyboardInteractive(answer)}
		return t, nil
	}
	text := []byte(strings.TrimSpace(s.PrivateKey) + "\n")
	var key ssh.Signer
	if s.Passphrase != "" {
		key, err = ssh.ParsePrivateKeyWithPassphrase(text, []byte(s.Passphrase))
	} else {
		key, err = ssh.ParsePrivateKey(text)
	}
	if missing := (*ssh.PassphraseMissingError)(nil); errors.As(err, &missing) {
		return nil, refused("the private key of the SSH tunnel needs its passphrase")
	}
	if err != nil { // the error is left out, because it could describe the key
		return nil, refused("the private key of the SSH tunnel, or its passphrase, cannot be used")
	}
	t.config.Auth = []ssh.AuthMethod{ssh.PublicKeys(key)}
	return t, nil
}

// connection returns the SSH connection, a new one if there is none or it broke.
func (t *Tunnel) connection(ctx context.Context) (*ssh.Client, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.closed {
		return nil, net.ErrClosed
	}
	if t.client != nil {
		return t.client, nil
	}
	conn, err := t.dial(ctx, "tcp", t.at)
	if err != nil {
		return nil, fmt.Errorf("the SSH server cannot be reached: %w", err)
	}
	conn.SetDeadline(time.Now().Add(loginTimeout))
	c, channels, requests, err := ssh.NewClientConn(conn, t.at, &t.config)
	if err != nil {
		conn.Close()
		return nil, t.explain(err)
	}
	conn.SetDeadline(time.Time{})
	t.client = ssh.NewClient(c, channels, requests)
	go t.watch(t.client)
	return t.client, nil
}

func (t *Tunnel) explain(err error) error {
	var known Refused
	var negotiation *ssh.AlgorithmNegotiationError
	switch {
	case errors.As(err, &known):
		return known
	case errors.As(err, &negotiation):
		return refused("the SSH server %s does not offer the confirmed key any more, or no way of encrypting that is known here (%v). Read its key again and confirm it", t.at, negotiation)
	case strings.Contains(err.Error(), "unable to authenticate"):
		return refused("the SSH server %s refused the login of %s. Check the user name and the password or key", t.at, t.config.User)
	}
	return fmt.Errorf("the SSH server %s did not finish the login: %w", t.at, err)
}

// watch notices a connection that broke without a word, and forgets one that has ended.
func (t *Tunnel) watch(c *ssh.Client) {
	ended := make(chan struct{})
	go func() {
		c.Wait()
		close(ended)
	}()
	defer t.forget(c)
	tick := time.NewTicker(keepAlive)
	defer tick.Stop()
	for {
		select {
		case <-ended:
			return
		case <-tick.C:
		}
		answered := make(chan error, 1)
		go func() {
			_, _, err := c.SendRequest("keepalive@openssh.com", true, nil)
			answered <- err
		}()
		select {
		case err := <-answered:
			if err != nil {
				return
			}
		case <-time.After(keepAlive):
			return
		}
	}
}

func (t *Tunnel) forget(c *ssh.Client) {
	c.Close()
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.client == c {
		t.client = nil
	}
}

// Close ends the SSH connection and everything that runs through it.
func (t *Tunnel) Close() error {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.closed = true
	if t.client == nil {
		return nil
	}
	return t.client.Close()
}

// reach opens a connection to a server. The SSH server resolves its name.
func (t *Tunnel) reach(ctx context.Context, address string) (net.Conn, error) {
	for again := false; ; again = true {
		c, err := t.connection(ctx)
		if err != nil {
			return nil, err
		}
		conn, err := c.DialContext(ctx, "tcp", address)
		if err == nil {
			return conn, nil
		}
		var no *ssh.OpenChannelError
		if errors.As(err, &no) {
			if no.Reason == ssh.Prohibited {
				return nil, refused("the SSH server %s does not allow connections to %s (AllowTcpForwarding, PermitOpen)", t.at, address)
			}
			return nil, fmt.Errorf("the SSH server %s cannot reach %s: %s", t.at, address, no.Message)
		}
		if again || ctx.Err() != nil {
			return nil, fmt.Errorf("the SSH tunnel to %s broke: %w", address, err)
		}
		t.forget(c)
	}
}

// Try says why a server cannot be reached through the tunnel.
func (t *Tunnel) Try(ctx context.Context, address string) error {
	conn, err := t.reach(ctx, address)
	if err != nil {
		return err
	}
	return conn.Close()
}

// DialContext connects to a server through the tunnel, for database drivers. They set time
// limits, which an SSH channel does not have, so a pipe stands in between.
func (t *Tunnel) DialContext(ctx context.Context, _, address string) (net.Conn, error) {
	far, err := t.reach(ctx, address)
	if err != nil {
		return nil, err
	}
	near, inner := net.Pipe()
	go join(inner, far)
	return near, nil
}

// Serve connects everybody who comes to the listener with the server, until the listener is closed.
func (t *Tunnel) Serve(l net.Listener, address string, failed func(error)) error {
	for {
		near, err := l.Accept()
		if err != nil {
			return err
		}
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 2*keepAlive+dialTimeout)
			far, err := t.reach(ctx, address)
			cancel()
			if err != nil {
				failed(err)
				near.Close()
				return
			}
			join(near, far)
		}()
	}
}

// join passes on what both sides send, until the server has ended.
func join(near, far net.Conn) {
	defer near.Close()
	defer far.Close()
	go func() {
		io.Copy(far, near)
		if half, ok := far.(interface{ CloseWrite() error }); ok {
			half.CloseWrite()
		}
		time.AfterFunc(lastWords, func() { far.Close() })
	}()
	io.Copy(near, far)
}
