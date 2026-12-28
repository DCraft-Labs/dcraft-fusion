// Command dcraft works with an installation from the command line: its connections, its settings as
// files, and a scan of systems that needs no installation at all.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"runtime/debug"
	"strings"
	"syscall"
)

const usage = `dcraft - work with a DCraft installation

  dcraft login ADDRESS [--user NAME]      sign in; the password is asked for, or read from DCRAFT_PASSWORD
  dcraft logout
  dcraft status [CONNECTION]              how the connections do
  dcraft list sources|destinations|connections|types|comparisons
  dcraft create source|destination|connection FILE
  dcraft start CONNECTION                 run a new or a paused connection
  dcraft pause CONNECTION
  dcraft reload CONNECTION TABLE...       copy tables again   [--from KEY --to KEY]
  dcraft compare CONNECTION TABLE         compare source and copy   [--repair] [--wait]

Settings as files (secrets never appear in them):
  dcraft export FOLDER                    write the settings   [--replace]
  dcraft plan FOLDER                      what is different   [--delete] [--json] [--exit-code]
  dcraft apply FOLDER                     make it like the files   [--delete] [--secrets] [--yes]
  dcraft check FOLDER                     try changed tables on sample rows, save nothing   [--json|--markdown]

Look at a system without an installation (reads only, sends nothing anywhere):
  dcraft scan iceberg|postgres|personal|warehouse --help

In a script, set DCRAFT_URL, DCRAFT_USER and DCRAFT_PASSWORD instead of signing in.
`

// errUsage: the command was not understood. errDiffers: --exit-code and there is something to do.
var (
	errUsage   = errors.New("usage")
	errDiffers = errors.New("differs")
)

// app holds what a command needs from outside, so that tests can give it.
type app struct {
	out, err io.Writer
	in       *os.File
	env      func(string) (string, bool)
	home     string // folder of the session file
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	home, err := os.UserConfigDir()
	if err != nil {
		home = "."
	}
	a := &app{out: os.Stdout, err: os.Stderr, in: os.Stdin, env: os.LookupEnv, home: home}
	os.Exit(a.exit(a.run(ctx, os.Args[1:])))
}

func (a *app) exit(err error) int {
	switch {
	case err == nil, errors.Is(err, flag.ErrHelp):
		return 0
	case errors.Is(err, errDiffers):
		return 3
	case errors.Is(err, errUsage):
		if text := strings.TrimSuffix(err.Error(), ": usage"); text != "usage" {
			fmt.Fprintln(a.err, text)
		}
		fmt.Fprintln(a.err, "dcraft help shows the commands")
		return 2
	}
	fmt.Fprintln(a.err, "Error:", err)
	return 1
}

func (a *app) run(ctx context.Context, args []string) error {
	if len(args) == 0 || args[0] == "help" || args[0] == "--help" || args[0] == "-h" {
		fmt.Fprint(a.out, usage)
		return nil
	}
	commands := map[string]func(context.Context, []string) error{
		"login": a.login, "logout": a.logout, "status": a.status, "list": a.list, "create": a.create, "start": a.start, "resume": a.start,
		"pause": a.pause, "reload": a.reload, "compare": a.compare, "export": a.export, "plan": a.plan, "apply": a.apply, "check": a.check,
		"scan": a.scan, "version": a.version,
	}
	f, ok := commands[args[0]]
	if !ok {
		return misused("there is no command %q", args[0])
	}
	return f(ctx, args[1:])
}

func (a *app) version(context.Context, []string) error {
	text := "unknown"
	if info, ok := debug.ReadBuildInfo(); ok {
		for _, s := range info.Settings {
			if s.Key == "vcs.revision" {
				text = s.Value
			}
		}
	}
	fmt.Fprintln(a.out, "dcraft", text)
	return nil
}

func misused(format string, args ...any) error {
	return fmt.Errorf(format+": %w", append(args, errUsage)...)
}

// parse reads flags that stand before, between or after the other words.
func (a *app) parse(f *flag.FlagSet, args []string, atLeast, atMost int) ([]string, error) {
	f.SetOutput(a.err)
	var words []string
	for {
		if err := f.Parse(args); err != nil {
			if errors.Is(err, flag.ErrHelp) {
				return nil, err
			}
			return nil, errUsage
		}
		args = f.Args()
		if len(args) == 0 {
			break
		}
		words, args = append(words, args[0]), args[1:]
	}
	if len(words) < atLeast || atMost >= 0 && len(words) > atMost {
		return nil, misused("dcraft %s: wrong number of words", f.Name())
	}
	return words, nil
}
