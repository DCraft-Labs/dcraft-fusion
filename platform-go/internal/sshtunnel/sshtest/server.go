// Package sshtest is a small SSH server for tests. It only passes connections on.
package sshtest

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/pem"
	"errors"
	"io"
	"net"
	"strconv"
	"strings"
	"sync"
	"testing"

	"golang.org/x/crypto/ssh"

	"dcraft/platform/internal/sshtunnel"
)

const user = "tunnel"

type Server struct {
	Settings sshtunnel.Settings // logs in with the password
	Key      string             // a private key that is accepted, too
	Refuse   bool               // allow no connections to other servers

	l     net.Listener
	mu    sync.Mutex
	open  []net.Conn
	Dials []string // where the clients wanted to go
}

// NewKey makes a private key, and its public part as in known_hosts.
func NewKey(t testing.TB, passphrase string) (string, ssh.Signer) {
	t.Helper()
	_, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	block, err := ssh.MarshalPrivateKey(private, "")
	if passphrase != "" {
		block, err = ssh.MarshalPrivateKeyWithPassphrase(private, "", []byte(passphrase))
	}
	if err != nil {
		t.Fatal(err)
	}
	signer, err := ssh.NewSignerFromKey(private)
	if err != nil {
		t.Fatal(err)
	}
	return string(pem.EncodeToMemory(block)), signer
}

// Line is a public key as in known_hosts, without the name.
func Line(k ssh.PublicKey) string { return strings.TrimSpace(string(ssh.MarshalAuthorizedKey(k))) }

func Start(t testing.TB) *Server {
	t.Helper()
	_, host := NewKey(t, "")
	private, login := NewKey(t, "")
	password := rand.Text()
	config := &ssh.ServerConfig{
		PasswordCallback: func(c ssh.ConnMetadata, given []byte) (*ssh.Permissions, error) {
			if c.User() == user && string(given) == password {
				return nil, nil
			}
			return nil, errors.New("wrong")
		},
		PublicKeyCallback: func(c ssh.ConnMetadata, k ssh.PublicKey) (*ssh.Permissions, error) {
			if c.User() == user && string(k.Marshal()) == string(login.PublicKey().Marshal()) {
				return nil, nil
			}
			return nil, errors.New("wrong")
		},
	}
	config.AddHostKey(host)
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	s := &Server{l: l, Key: private}
	s.Settings = sshtunnel.Settings{Host: "127.0.0.1", Port: l.Addr().(*net.TCPAddr).Port, User: user, Password: password, HostKey: Line(host.PublicKey())}
	t.Cleanup(func() { l.Close(); s.Break() })
	go func() {
		for {
			conn, err := l.Accept()
			if err != nil {
				return
			}
			s.mu.Lock()
			s.open = append(s.open, conn)
			s.mu.Unlock()
			go s.serve(conn, config)
		}
	}()
	return s
}

// Break ends all connections that are open now.
func (s *Server) Break() {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, c := range s.open {
		c.Close()
	}
	s.open = nil
}

func (s *Server) serve(conn net.Conn, config *ssh.ServerConfig) {
	defer conn.Close()
	_, channels, requests, err := ssh.NewServerConn(conn, config)
	if err != nil {
		return
	}
	go ssh.DiscardRequests(requests)
	for c := range channels {
		var to struct {
			Host       string
			Port       uint32
			OriginHost string
			OriginPort uint32
		}
		if c.ChannelType() != "direct-tcpip" || ssh.Unmarshal(c.ExtraData(), &to) != nil || s.Refuse {
			c.Reject(ssh.Prohibited, "not allowed")
			continue
		}
		address := net.JoinHostPort(to.Host, strconv.Itoa(int(to.Port)))
		s.mu.Lock()
		s.Dials = append(s.Dials, address)
		s.mu.Unlock()
		target, err := net.Dial("tcp", address)
		if err != nil {
			c.Reject(ssh.ConnectionFailed, "Connection refused")
			continue
		}
		channel, more, err := c.Accept()
		if err != nil {
			target.Close()
			continue
		}
		go ssh.DiscardRequests(more)
		go func() { io.Copy(target, channel); target.Close() }()
		go func() { io.Copy(channel, target); channel.Close() }()
	}
}
