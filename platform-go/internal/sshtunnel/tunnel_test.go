package sshtunnel_test

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"strings"
	"testing"
	"time"

	"dcraft/platform/internal/sshtunnel"
	"dcraft/platform/internal/sshtunnel/sshtest"
)

// echo is a server that sends back every line.
func echo(t *testing.T) string {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			go func() { io.Copy(c, c); c.Close() }()
		}
	}()
	return l.Addr().String()
}

func says(t *testing.T, c net.Conn, text string) error {
	t.Helper()
	c.SetDeadline(time.Now().Add(5 * time.Second))
	if _, err := fmt.Fprintln(c, text); err != nil {
		return err
	}
	line, err := bufio.NewReader(c).ReadString('\n')
	if err == nil && line != text+"\n" {
		t.Fatalf("got %q", line)
	}
	return err
}

func open(t *testing.T, s sshtunnel.Settings) *sshtunnel.Tunnel {
	t.Helper()
	tunnel, err := sshtunnel.Open(t.Context(), s)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { tunnel.Close() })
	return tunnel
}

func TestLogsInAndPassesOn(t *testing.T) {
	server, target := sshtest.Start(t), echo(t)
	withKey := server.Settings
	withKey.Password, withKey.PrivateKey = "", server.Key
	for name, s := range map[string]sshtunnel.Settings{"password": server.Settings, "key": withKey} {
		t.Run(name, func(t *testing.T) {
			c, err := open(t, s).DialContext(t.Context(), "tcp", target)
			if err != nil {
				t.Fatal(err)
			}
			defer c.Close()
			if err := says(t, c, "hello"); err != nil {
				t.Fatal(err)
			}
			c.SetReadDeadline(time.Now().Add(50 * time.Millisecond))
			var late net.Error
			if _, err := c.Read(make([]byte, 1)); !errors.As(err, &late) || !late.Timeout() {
				t.Fatalf("drivers rely on time limits, got %v", err)
			}
		})
	}
}

func TestWhatOnlyAPersonCanSolve(t *testing.T) {
	server := sshtest.Start(t)
	_, other := sshtest.NewKey(t, "")
	locked, _ := sshtest.NewKey(t, "open sesame")
	stranger, _ := sshtest.NewKey(t, "")
	cases := map[string]struct {
		change func(*sshtunnel.Settings)
		says   string
	}{
		"another host key":    {func(s *sshtunnel.Settings) { s.HostKey = sshtest.Line(other.PublicKey()) }, "shows another key"},
		"no confirmed key":    {func(s *sshtunnel.Settings) { s.HostKey = "" }, "nobody has confirmed"},
		"a damaged host key":  {func(s *sshtunnel.Settings) { s.HostKey = "ssh-ed25519 xx" }, "cannot be read"},
		"a wrong password":    {func(s *sshtunnel.Settings) { s.Password = "wrong" }, "refused the login"},
		"an unknown key":      {func(s *sshtunnel.Settings) { s.PrivateKey = stranger }, "refused the login"},
		"a missing phrase":    {func(s *sshtunnel.Settings) { s.PrivateKey = locked }, "needs its passphrase"},
		"a wrong phrase":      {func(s *sshtunnel.Settings) { s.PrivateKey, s.Passphrase = locked, "wrong" }, "cannot be used"},
		"a damaged key":       {func(s *sshtunnel.Settings) { s.PrivateKey = "MIIE-secret" }, "cannot be used"},
		"neither key nor pwd": {func(s *sshtunnel.Settings) { s.Password = "" }, "needs a password or a private key"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			s := server.Settings
			c.change(&s)
			_, err := sshtunnel.Open(t.Context(), s)
			if !errors.As(err, &sshtunnel.Refused{}) || !strings.Contains(err.Error(), c.says) {
				t.Fatalf("got %v", err)
			}
			if strings.Contains(err.Error(), "secret") || strings.Contains(err.Error(), server.Settings.Password) {
				t.Fatalf("the error holds a secret: %v", err)
			}
		})
	}
}

func TestWhatMayWorkLater(t *testing.T) {
	server := sshtest.Start(t)
	tunnel := open(t, server.Settings)
	if err := tunnel.Try(t.Context(), "127.0.0.1:1"); err == nil || errors.As(err, &sshtunnel.Refused{}) || !strings.Contains(err.Error(), "cannot reach") {
		t.Fatalf("a database that is down: %v", err)
	}
	server.Refuse = true
	if err := tunnel.Try(t.Context(), "127.0.0.1:1"); !errors.As(err, &sshtunnel.Refused{}) {
		t.Fatalf("a server that forbids it: %v", err)
	}
	gone := server.Settings
	gone.Port = 1
	if _, err := sshtunnel.Open(t.Context(), gone); err == nil || errors.As(err, &sshtunnel.Refused{}) {
		t.Fatalf("an SSH server that is down: %v", err)
	}
}

func TestABrokenTunnelIsBuiltAgain(t *testing.T) {
	server, target := sshtest.Start(t), echo(t)
	tunnel := open(t, server.Settings)
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	go tunnel.Serve(l, target, func(err error) { t.Log(err) })
	for range 3 {
		c, err := net.Dial("tcp", l.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		if err := says(t, c, "hello"); err != nil {
			t.Fatal(err)
		}
		server.Break()
		if err := says(t, c, "again"); err == nil {
			t.Fatal("the reader must see that its connection broke")
		}
		c.Close()
	}
}

func TestLargeAnswersArriveWhole(t *testing.T) {
	const size = 20 << 20
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	go func() {
		c, _ := l.Accept()
		io.CopyN(c, zeros{}, size)
		c.Close()
	}()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	c, err := open(t, sshtest.Start(t).Settings).DialContext(ctx, "tcp", l.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	if n, err := io.Copy(io.Discard, c); n != size || err != nil {
		t.Fatal(n, err)
	}
}

type zeros struct{}

func (zeros) Read(p []byte) (int, error) { clear(p); return len(p), nil }

func TestTheCaptureWorkerHasTheSameTunnel(t *testing.T) {
	other, err := os.ReadFile("../../../cdc-worker-rust/tunnel/sshtunnel/tunnel.go")
	if err != nil {
		t.Skip("the capture worker is not next to this module")
	}
	own, err := os.ReadFile("tunnel.go")
	if err != nil || string(own) != string(other) {
		t.Fatal("copy platform-go/internal/sshtunnel/tunnel.go to cdc-worker-rust/tunnel/sshtunnel/tunnel.go")
	}
}
