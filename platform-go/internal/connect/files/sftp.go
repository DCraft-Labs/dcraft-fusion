package files

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"slices"
	"strings"
	"sync"

	"github.com/pkg/sftp"
	"golang.org/x/crypto/ssh"

	"dcraft/platform/internal/connect"
	"dcraft/platform/internal/sshtunnel"
)

// sftpStore is a folder on a server that is reached over SSH. One connection is used for all
// reads; when it breaks, the next call makes a new one.
type sftpStore struct {
	folder string
	login  *sshtunnel.Tunnel // signs in, keeps the connection alive, and checks the confirmed key of the server

	mu   sync.Mutex
	conn *ssh.Client
	cl   *sftp.Client
}

func openSFTP(ctx context.Context, set connect.Settings) (store, error) {
	if err := set.Need("host", "username"); err != nil {
		return nil, connect.Fatal(err)
	}
	login := sshtunnel.Settings{Host: set.Str("host"), Port: set.Int("port", 22), User: set.Str("username"), HostKey: set.Str("host_key"), Dial: connect.Dial}
	if login.Port < 1 || login.Port > 65535 {
		return nil, connect.Fatal(errors.New("the port must be between 1 and 65535"))
	}
	if set.Str("sign_in") == "private key" {
		if login.PrivateKey = set.Str("private_key"); login.PrivateKey == "" {
			return nil, connect.Fatal(errors.New("enter the private key, or choose to sign in with a password"))
		}
		login.Passphrase, _ = set["key_passphrase"].(string)
	} else if login.Password, _ = set["password"].(string); login.Password == "" {
		return nil, connect.Fatal(errors.New("enter the password, or choose to sign in with a private key"))
	}
	if strings.TrimSpace(login.HostKey) == "" {
		return nil, connect.Fatal(errors.New("nobody has confirmed the key of the server yet. Read it from the server and confirm its fingerprint"))
	}
	if err := connect.Reachable(ctx, login.Host, login.Port); err != nil {
		return nil, err
	}
	opened, err := sshtunnel.Open(ctx, login)
	if errors.As(err, &sshtunnel.Refused{}) {
		return nil, connect.Fatal(err)
	}
	if err != nil {
		return nil, err
	}
	return &sftpStore{folder: path.Clean(or(set.Str("folder"), ".")), login: opened}, nil
}

func (s *sftpStore) client(ctx context.Context) (*sftp.Client, error) {
	conn, err := s.login.Client(ctx)
	if errors.As(err, &sshtunnel.Refused{}) {
		return nil, connect.Fatal(err)
	}
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cl != nil && s.conn == conn {
		return s.cl, nil
	}
	cl, err := sftp.NewClient(conn)
	if err != nil {
		return nil, connect.Fatal(errors.New("the server accepted the sign-in but offers no SFTP. Switch on its SFTP subsystem for this user"))
	}
	s.conn, s.cl = conn, cl
	return cl, nil
}

// drop forgets an SFTP session that broke.
func (s *sftpStore) drop() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cl != nil {
		_ = s.cl.Close()
		s.cl, s.conn = nil, nil
	}
}

func (s *sftpStore) Close() error {
	s.drop()
	return s.login.Close()
}

// failed looks at an error of one request: an answer of the server leaves the connection as it is.
func (s *sftpStore) failed(err error) {
	if status := (&sftp.StatusError{}); !errors.As(err, &status) && !errors.Is(err, fs.ErrNotExist) && !errors.Is(err, fs.ErrPermission) {
		s.drop()
	}
}

func (s *sftpStore) list(ctx context.Context, prefix string, each func(object) error) error {
	cl, err := s.client(ctx)
	if err != nil {
		return err
	}
	start := ""
	if i := strings.LastIndexByte(prefix, '/'); i >= 0 {
		start = prefix[:i+1]
	}
	return s.walk(ctx, cl, start, prefix, 0, each)
}

// walk goes through a folder in the order of the whole names, as a bucket lists its files: a folder
// counts with the "/" after its name. Links to folders are not followed, so that no circle is walked.
func (s *sftpStore) walk(ctx context.Context, cl *sftp.Client, dir, prefix string, depth int, each func(object) error) error {
	if depth > 32 {
		return connect.Fatal(errors.New("the folders are more than 32 deep. Choose a folder further down"))
	}
	found, err := cl.ReadDirContext(ctx, path.Join(s.folder, dir))
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) && depth == 0 && dir != "" {
			if _, base := cl.Stat(s.folder); base == nil {
				return nil // the folder of this table is not there yet
			}
		}
		if errors.Is(err, fs.ErrNotExist) && depth > 0 {
			return nil // removed while we looked
		}
		s.failed(err)
		return s.explain("list the files", err)
	}
	sortName := func(i os.FileInfo) string {
		if i.IsDir() {
			return i.Name() + "/"
		}
		return i.Name()
	}
	slices.SortFunc(found, func(a, b os.FileInfo) int { return strings.Compare(sortName(a), sortName(b)) })
	for _, info := range found {
		name := dir + sortName(info)
		if strings.Contains(info.Name(), "/") || info.Name() == ".." || info.Name() == "." {
			continue // a server that lies about names must not lead out of the folder
		}
		if info.IsDir() {
			if strings.HasPrefix(name, prefix) || strings.HasPrefix(prefix, name) {
				if err := s.walk(ctx, cl, name, prefix, depth+1, each); err != nil {
					return err
				}
			}
			continue
		}
		if !strings.HasPrefix(name, prefix) {
			continue
		}
		if info.Mode()&fs.ModeSymlink != 0 {
			if info, err = cl.Stat(path.Join(s.folder, name)); err != nil || !info.Mode().IsRegular() {
				continue
			}
		} else if !info.Mode().IsRegular() {
			continue
		}
		if err := each(object{Name: name, Version: version(info), Size: info.Size(), Modified: info.ModTime()}); err != nil {
			return err
		}
	}
	return nil
}

// version is all that SFTP tells: a file that is written again within the same second with the same
// size cannot be told apart.
func version(i os.FileInfo) string { return fmt.Sprintf("%d-%d", i.ModTime().Unix(), i.Size()) }

func (s *sftpStore) open(ctx context.Context, o object, from, length int64) (io.ReadCloser, error) {
	cl, err := s.client(ctx)
	if err != nil {
		if connect.IsFatal(err) {
			return nil, refusal{err}
		}
		return nil, err
	}
	f, err := cl.Open(path.Join(s.folder, o.Name))
	var info os.FileInfo
	if err == nil {
		if info, err = f.Stat(); err == nil && version(info) == o.Version {
			if _, err = f.Seek(from, io.SeekStart); err == nil {
				return &part{Reader: io.LimitReader(f, length), f: f, s: s}, nil
			}
		}
		_ = f.Close()
	}
	switch {
	case err == nil, errors.Is(err, fs.ErrNotExist):
		return nil, errChanged
	case errors.Is(err, fs.ErrPermission):
		return nil, refusal{s.explain("read "+o.Name, err)}
	}
	s.failed(err)
	return nil, err
}

type part struct {
	io.Reader
	f *sftp.File
	s *sftpStore
}

func (p *part) Read(b []byte) (int, error) {
	n, err := p.Reader.Read(b)
	if err != nil && err != io.EOF {
		p.s.failed(err)
	}
	return n, err
}

func (p *part) Close() error { return p.f.Close() }

func (s *sftpStore) explain(doing string, err error) error {
	switch {
	case connect.IsFatal(err):
		return err
	case errors.Is(err, fs.ErrPermission):
		return connect.Fatal(fmt.Errorf("the server does not allow to %s. Give the user the right to list the folder and to read its files", doing))
	case errors.Is(err, fs.ErrNotExist):
		return connect.Fatal(fmt.Errorf("could not %s: there is no such folder on the server", doing))
	}
	return fmt.Errorf("could not %s: %w", doing, err)
}
