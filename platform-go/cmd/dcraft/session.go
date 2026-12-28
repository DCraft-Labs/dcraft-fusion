package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/term"

	"dcraft/platform/internal/setup"
)

func (a *app) file() string { return filepath.Join(a.home, "dcraft", "session.json") }

// keep writes the session where only this user can read it.
func (a *app) keep(s setup.Session) error {
	if err := os.MkdirAll(filepath.Dir(a.file()), 0o700); err != nil {
		return err
	}
	raw, err := json.Marshal(s)
	if err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(a.file()), ".session-*") // made with 0600
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if _, err := f.Write(raw); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Rename(f.Name(), a.file())
}

func (a *app) value(name string) string {
	v, _ := a.env(name)
	return v
}

// client signs in with the environment, or uses the kept session.
func (a *app) client(ctx context.Context) (*setup.Client, error) {
	if address := a.value("DCRAFT_URL"); address != "" {
		address, err := setup.Address(address, a.value("DCRAFT_INSECURE") == "yes")
		if err != nil {
			return nil, err
		}
		user, password := a.value("DCRAFT_USER"), a.value("DCRAFT_PASSWORD")
		if user == "" || password == "" {
			return nil, errors.New("DCRAFT_URL is set, so DCRAFT_USER and DCRAFT_PASSWORD are needed too")
		}
		return setup.Login(ctx, address, user, password)
	}
	raw, err := os.ReadFile(a.file())
	if errors.Is(err, fs.ErrNotExist) {
		return nil, errors.New("you are not signed in. Use dcraft login ADDRESS")
	}
	if err != nil {
		return nil, err
	}
	var s setup.Session
	if json.Unmarshal(raw, &s) != nil || s.URL == "" {
		return nil, errors.New("the kept session cannot be read. Sign in again")
	}
	c := setup.New(s)
	c.Changed = func(s setup.Session) {
		if err := a.keep(s); err != nil {
			fmt.Fprintln(a.err, "The renewed session could not be kept:", err)
		}
	}
	return c, nil
}

func (a *app) login(ctx context.Context, args []string) error {
	f := flag.NewFlagSet("login", flag.ContinueOnError)
	user := f.String("user", a.value("DCRAFT_USER"), "user name")
	insecure := f.Bool("insecure", false, "allow an address without encryption (http)")
	words, err := a.parse(f, args, 1, 1)
	if err != nil {
		return err
	}
	address, err := setup.Address(words[0], *insecure)
	if err != nil {
		return err
	}
	lines := bufio.NewReader(a.in)
	if *user == "" {
		fmt.Fprint(a.err, "User name: ")
		line, _ := lines.ReadString('\n')
		*user = strings.TrimSpace(line)
	}
	password := a.value("DCRAFT_PASSWORD")
	if password == "" {
		if term.IsTerminal(int(a.in.Fd())) {
			fmt.Fprint(a.err, "Password: ")
			raw, err := term.ReadPassword(int(a.in.Fd()))
			fmt.Fprintln(a.err)
			if err != nil {
				return err
			}
			password = string(raw)
		} else {
			line, _ := lines.ReadString('\n')
			password = strings.TrimRight(line, "\r\n")
		}
	}
	if *user == "" || password == "" {
		return errors.New("a user name and a password are needed")
	}
	c, err := setup.Login(ctx, address, *user, password)
	if err != nil {
		return err
	}
	if err := a.keep(c.Session()); err != nil {
		return err
	}
	fmt.Fprintf(a.out, "Signed in to %s as %s. The session is in %s, readable only by you.\n", address, *user, a.file())
	return nil
}

func (a *app) logout(ctx context.Context, _ []string) error {
	raw, err := os.ReadFile(a.file())
	if errors.Is(err, fs.ErrNotExist) {
		fmt.Fprintln(a.out, "You were not signed in.")
		return nil
	}
	if err != nil {
		return err
	}
	var s setup.Session
	if json.Unmarshal(raw, &s) == nil && s.URL != "" {
		if err := setup.New(s).Logout(ctx); err != nil {
			fmt.Fprintln(a.err, "The installation did not end the session, it ends by itself after its time:", err)
		}
	}
	if err := os.Remove(a.file()); err != nil {
		return err
	}
	fmt.Fprintln(a.out, "Signed out.")
	return nil
}
