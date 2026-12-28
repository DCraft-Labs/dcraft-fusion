package connect

import (
	"net"
	"strings"
	"testing"

	_ "dcraft/platform/internal/connect/localtest"
	"dcraft/platform/internal/sshtunnel/sshtest"
)

func TestTunnelSettings(t *testing.T) {
	server := sshtest.Start(t)
	database, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()
	port := database.Addr().(*net.TCPAddr).Port
	good := func() Settings {
		return Settings{"ssh": true, "ssh_host": "127.0.0.1", "ssh_port": float64(server.Settings.Port), "ssh_username": server.Settings.User,
			"ssh_auth": "Password", "ssh_password": server.Settings.Password, "ssh_host_key": server.Settings.HostKey}
	}
	if tunnel, err := OpenTunnel(t.Context(), Settings{"ssh_host": "x"}, "db", 1); tunnel != nil || err != nil || tunnel.Close() != nil {
		t.Fatal("switched off, there is no tunnel", err)
	}
	tunnel, err := OpenTunnel(t.Context(), good(), "localhost", port)
	if err != nil {
		t.Fatal(err)
	}
	tunnel.Close()
	if !strings.HasPrefix(server.Dials[0], "localhost:") {
		t.Fatal("the SSH server resolves the name of the database", server.Dials)
	}
	for key, bad := range map[string]any{"ssh_host_key": "", "ssh_password": "wrong", "ssh_auth": "Private key"} {
		s := good()
		s[key] = bad
		if _, err := OpenTunnel(t.Context(), s, "localhost", port); !isFatal(err) {
			t.Errorf("%s: only a person can solve this, got %v", key, err)
		}
	}
	database.Close()
	if _, err := OpenTunnel(t.Context(), good(), "localhost", port); err == nil || isFatal(err) {
		t.Errorf("a database that is down comes back, got %v", err)
	}
}
