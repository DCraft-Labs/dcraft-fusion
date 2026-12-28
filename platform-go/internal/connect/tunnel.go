package connect

import (
	"context"
	"errors"
	"net"
	"strconv"

	"dcraft/platform/internal/sshtunnel"
)

// Tunnel is how a source is reached whose database is behind an SSH server. It is what database
// drivers call a dialer.
type Tunnel struct {
	*sshtunnel.Tunnel
	host string
}

// HostName tells go-mssqldb that the SSH server resolves names, not this machine.
func (t *Tunnel) HostName() string { return t.host }

// Close may be called without a tunnel.
func (t *Tunnel) Close() error {
	if t == nil {
		return nil
	}
	return t.Tunnel.Close()
}

// OpenTunnel returns nil when the settings ask for none. It has reached the database once.
func OpenTunnel(ctx context.Context, s Settings, host string, port int) (*Tunnel, error) {
	if !s.Bool("ssh", false) {
		return nil, nil
	}
	login := sshtunnel.Settings{Host: s.Str("ssh_host"), Port: s.Int("ssh_port", 22), User: s.Str("ssh_username"), HostKey: s.Str("ssh_host_key"), Dial: Dial}
	if s.Str("ssh_auth") == "Password" {
		login.Password, _ = s["ssh_password"].(string)
	} else {
		login.PrivateKey = s.Str("ssh_private_key")
		login.Passphrase, _ = s["ssh_passphrase"].(string)
		if login.PrivateKey == "" {
			return nil, Fatal(errors.New("the SSH tunnel needs a private key"))
		}
	}
	if err := Reachable(ctx, login.Host, login.Port); err != nil {
		return nil, err
	}
	opened, err := sshtunnel.Open(ctx, login)
	if err == nil {
		if err = opened.Try(ctx, net.JoinHostPort(host, strconv.Itoa(port))); err != nil {
			opened.Close()
		}
	}
	if errors.As(err, &sshtunnel.Refused{}) {
		return nil, Fatal(err)
	}
	if err != nil {
		return nil, err
	}
	return &Tunnel{opened, host}, nil
}
