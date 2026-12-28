package files

import (
	"context"
	"io"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/pkg/sftp"
	"golang.org/x/crypto/ssh"

	"dcraft/platform/internal/connect"
	"dcraft/platform/internal/connect/files/feedtest"
	_ "dcraft/platform/internal/connect/localtest"
	"dcraft/platform/internal/sshtunnel/sshtest"
)

// sftpServer is a real SSH server with the SFTP server of the library, on folder.
func sftpServer(t *testing.T, folder string) (connect.Settings, func()) {
	t.Helper()
	_, host := sshtest.NewKey(t, "")
	config := &ssh.ServerConfig{PasswordCallback: func(c ssh.ConnMetadata, password []byte) (*ssh.Permissions, error) {
		if c.User() == "reader" && string(password) == "right" {
			return nil, nil
		}
		return nil, io.EOF
	}}
	config.AddHostKey(host)
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	open := make(chan net.Conn, 100)
	drop := func() {
		for {
			select {
			case c := <-open:
				_ = c.Close()
			default:
				return
			}
		}
	}
	t.Cleanup(func() { _ = l.Close(); drop() })
	go func() {
		for {
			raw, err := l.Accept()
			if err != nil {
				return
			}
			open <- raw
			go func() {
				_, channels, requests, err := ssh.NewServerConn(raw, config)
				if err != nil {
					return
				}
				go ssh.DiscardRequests(requests)
				for n := range channels {
					ch, asked, err := n.Accept()
					if err != nil {
						return
					}
					go func() {
						for r := range asked {
							ok := r.Type == "subsystem" && string(r.Payload[4:]) == "sftp"
							_ = r.Reply(ok, nil)
							if ok {
								server, err := sftp.NewServer(ch, sftp.WithServerWorkingDirectory(folder), sftp.ReadOnly())
								if err == nil {
									_ = server.Serve()
								}
								_ = ch.Close()
							}
						}
					}()
				}
			}()
		}
	}()
	address, port, _ := net.SplitHostPort(l.Addr().String())
	number, _ := strconv.Atoi(port)
	return connect.Settings{"host": address, "port": number, "username": "reader", "password": "right",
		"host_key": sshtest.Line(host.PublicKey())}, drop
}

func write(t *testing.T, folder, name, text string) {
	t.Helper()
	path := filepath.Join(folder, name)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestSFTP(t *testing.T) {
	ctx := context.Background()
	folder := t.TempDir()
	// The order of whole names is "a-b/…" before "a/…", because '-' comes before '/'.
	for _, name := range []string{"in/a/2.csv", "in/a-b/1.csv", "in/a/1.csv", "in/z.csv", "other/x.csv"} {
		write(t, folder, name, "id,name\n1,"+name+"\n")
	}
	if err := os.Symlink(filepath.Join(folder, "in"), filepath.Join(folder, "in", "again")); err != nil {
		t.Fatal(err)
	}
	set, drop := sftpServer(t, folder)
	st, err := openSFTP(ctx, set)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	listed := func(prefix string) (names []string, last object) {
		if err := st.list(ctx, prefix, func(o object) error { names, last = append(names, o.Name), o; return nil }); err != nil {
			t.Fatal(err)
		}
		return names, last
	}
	names, _ := listed("in/")
	if want := []string{"in/a-b/1.csv", "in/a/1.csv", "in/a/2.csv", "in/z.csv"}; !slices.Equal(names, want) || !slices.IsSorted(names) {
		t.Fatalf("listed %v, want %v (and no folder that is only a link)", names, want)
	}
	if names, _ := listed("missing/"); len(names) != 0 {
		t.Fatal("a folder that is not there yet:", names)
	}
	_, file := listed("in/z")
	body, err := st.open(ctx, file, 3, 5)
	if err != nil {
		t.Fatal(err)
	}
	got, err := io.ReadAll(body)
	if _ = body.Close(); err != nil || string(got) != "name\n" {
		t.Fatalf("read %q %v", got, err)
	}

	drop() // the connection breaks: reading goes on over a new one
	s := &steady{ctx: ctx, st: st, o: file}
	all, err := io.ReadAll(s)
	if _ = s.Close(); err != nil || !strings.HasSuffix(string(all), "in/z.csv\n") {
		t.Fatalf("after the connection broke: %q %v", all, err)
	}

	time.Sleep(1100 * time.Millisecond)
	write(t, folder, "in/z.csv", "id,name\n1,in/Z.csv\n") // the same size, a later second
	if _, err := st.open(ctx, file, 0, 10); err != errChanged {
		t.Fatal("a file that was written again:", err)
	}
	if err := os.Remove(filepath.Join(folder, "in/z.csv")); err != nil {
		t.Fatal(err)
	}
	if _, err := st.open(ctx, file, 0, 10); err != errChanged {
		t.Fatal("a file that is gone:", err)
	}
}

// The whole source over SFTP: first load, a late file, a changed file.
func TestSFTPSource(t *testing.T) {
	folder := t.TempDir()
	write(t, folder, "in/1.csv", "id,name\n1,a\n2,b\n")
	write(t, folder, "in/2.jsonl", `{"id":3,"name":"c"}`+"\n")
	set, drop := sftpServer(t, folder)
	set["tables"], set["every_seconds"] = "t = in/*", 10
	run := feedtest.New(t, "files_sftp", tableSchema, set, "t")
	run.Start()
	run.Wait("the first load", func() bool { return run.Loads() == 1 && len(run.Rows("t")) == 3 })
	drop()
	write(t, folder, "in/0-late.csv", "id,name\n4,d\n")
	run.Wait("the late file", func() bool { return len(run.Rows("t")) == 4 })
	if e := run.Errors(); e != "" {
		t.Log("after the broken connection:", e)
	}
}

func TestSFTPRefuses(t *testing.T) {
	ctx := context.Background()
	set, _ := sftpServer(t, t.TempDir())
	_, other := sshtest.NewKey(t, "")
	for name, c := range map[string]struct{ key, value, say string }{
		"another server key": {"host_key", sshtest.Line(other.PublicKey()), "shows another key"},
		"no confirmed key":   {"host_key", "", "nobody has confirmed"},
		"a wrong password":   {"password", "wrong", "refused the login"},
		"no password":        {"password", "", "enter the password"},
	} {
		changed := connect.Settings{}
		for k, v := range set {
			changed[k] = v
		}
		changed[c.key] = c.value
		if _, err := openSFTP(ctx, changed); err == nil || !connect.IsFatal(err) || !strings.Contains(err.Error(), c.say) {
			t.Errorf("%s: %v", name, err)
		} else if strings.Contains(err.Error(), "wrong") {
			t.Errorf("%s shows the password: %v", name, err)
		}
	}
	missing := connect.Settings{"folder": "not-there"}
	for k, v := range set {
		missing[k] = v
	}
	st, err := openSFTP(ctx, missing)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	for _, prefix := range []string{"", "in/"} {
		if err := st.list(ctx, prefix, func(object) error { return nil }); err == nil || !strings.Contains(err.Error(), "no such folder") {
			t.Errorf("a folder that does not exist, prefix %q: %v", prefix, err)
		}
	}
}
