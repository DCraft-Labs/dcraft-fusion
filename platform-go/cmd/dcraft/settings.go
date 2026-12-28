package main

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"strings"

	"golang.org/x/term"

	"dcraft/platform/internal/setup"
)

func (a *app) export(ctx context.Context, args []string) error {
	f := flag.NewFlagSet("export", flag.ContinueOnError)
	replace := f.Bool("replace", false, "write over files that are there")
	words, err := a.parse(f, args, 1, 1)
	if err != nil {
		return err
	}
	c, err := a.client(ctx)
	if err != nil {
		return err
	}
	now, err := setup.Read(ctx, c)
	if err != nil {
		return err
	}
	files, needed, err := setup.Write(words[0], &now.Installation, *replace)
	if err != nil {
		return err
	}
	fmt.Fprintf(a.out, "Wrote %d files to %s.\n", len(files), words[0])
	if len(needed) > 0 {
		fmt.Fprintf(a.out, "Secrets are not in them. To create these systems elsewhere, set:\n  %s\n", strings.Join(needed, "\n  "))
	}
	fmt.Fprintf(a.out, "Not included: %s.\n", setup.NotIncluded)
	return nil
}

func (a *app) compared(ctx context.Context, folder string, o setup.Options) (*setup.Client, *setup.State, *setup.Plan, error) {
	want, err := setup.Load(folder)
	if err != nil {
		return nil, nil, nil, err
	}
	c, err := a.client(ctx)
	if err != nil {
		return nil, nil, nil, err
	}
	now, err := setup.Read(ctx, c)
	if err != nil {
		return nil, nil, nil, err
	}
	p, err := setup.Compare(want, now, o)
	return c, now, p, err
}

func (a *app) plan(ctx context.Context, args []string) error {
	f := flag.NewFlagSet("plan", flag.ContinueOnError)
	del := f.Bool("delete", false, "also delete what has no file")
	secrets := f.Bool("secrets", false, "send every secret again")
	asJSON := f.Bool("json", false, "as JSON")
	code := f.Bool("exit-code", false, "end with 3 when there is something to do")
	words, err := a.parse(f, args, 1, 1)
	if err != nil {
		return err
	}
	_, _, p, err := a.compared(ctx, words[0], setup.Options{Delete: *del, Secrets: *secrets, Env: a.env})
	if err != nil {
		return err
	}
	if *asJSON {
		if err := a.json(p); err != nil {
			return err
		}
	} else {
		a.show(p)
	}
	if *code && !p.Empty() {
		return errDiffers
	}
	return nil
}

func (a *app) show(p *setup.Plan) {
	for _, c := range p.Changes {
		fmt.Fprintln(a.out, c)
	}
	for _, n := range p.Notes {
		fmt.Fprintln(a.out, "Note:", n)
	}
	if p.Empty() {
		fmt.Fprintln(a.out, "The installation is like the files.")
	} else {
		fmt.Fprintf(a.out, "%d changes.\n", len(p.Changes))
	}
}

func (a *app) apply(ctx context.Context, args []string) error {
	f := flag.NewFlagSet("apply", flag.ContinueOnError)
	del := f.Bool("delete", false, "also delete what has no file")
	secrets := f.Bool("secrets", false, "send every secret again")
	yes := f.Bool("yes", false, "do not ask")
	words, err := a.parse(f, args, 1, 1)
	if err != nil {
		return err
	}
	c, now, p, err := a.compared(ctx, words[0], setup.Options{Delete: *del, Secrets: *secrets, Env: a.env})
	if err != nil {
		return err
	}
	a.show(p)
	if p.Empty() {
		return nil
	}
	return a.do(ctx, c, now, p, *yes)
}

func (a *app) do(ctx context.Context, c *setup.Client, now *setup.State, p *setup.Plan, yes bool) error {
	if blocked := p.Blocked(); len(blocked) > 0 {
		return errors.New("nothing was changed:\n" + strings.Join(blocked, "\n"))
	}
	person := term.IsTerminal(int(a.in.Fd()))
	lines := bufio.NewReader(a.in)
	ask := func(question string) bool {
		fmt.Fprint(a.err, question+" [yes/no] ")
		line, _ := lines.ReadString('\n')
		return strings.TrimSpace(line) == "yes"
	}
	if !yes {
		if !person {
			return errors.New("nobody is there to say yes. Use --yes")
		}
		if !ask("Make these changes?") {
			return errors.New("nothing was changed")
		}
	}
	work := &setup.Applier{C: c, Now: now, Env: a.env, Say: func(text string) {
		first, _, _ := strings.Cut(text, "\n")
		fmt.Fprintln(a.out, "done:", first)
	}}
	if person { // --yes does not agree to what a check finds on the rows
		work.Agree = func(table string, found []setup.Finding) bool {
			fmt.Fprintf(a.err, "A check of the change of %s on sample rows found:\n", table)
			for _, one := range found {
				fmt.Fprintln(a.err, "  -", one.Text)
			}
			return ask("Save it all the same?")
		}
	}
	if err := work.Apply(ctx, p); err != nil {
		return fmt.Errorf("stopped: %w\nWhat is marked as done stays. Run the same command again for the rest", err)
	}
	return nil
}

func (a *app) create(ctx context.Context, args []string) error {
	f := flag.NewFlagSet("create", flag.ContinueOnError)
	words, err := a.parse(f, args, 2, 2)
	if err != nil {
		return err
	}
	want, err := setup.LoadOne(words[1], words[0])
	if err != nil {
		return err
	}
	c, err := a.client(ctx)
	if err != nil {
		return err
	}
	now, err := setup.Read(ctx, c)
	if err != nil {
		return err
	}
	p, err := setup.Compare(want, now, setup.Options{Env: a.env})
	if err != nil {
		return err
	}
	if len(p.Changes) != 1 || p.Changes[0].Action != setup.Create {
		return fmt.Errorf("there is a %s with this name already. Use plan and apply to change it", words[0])
	}
	return a.do(ctx, c, now, p, true)
}

func (a *app) check(ctx context.Context, args []string) error {
	f := flag.NewFlagSet("check", flag.ContinueOnError)
	asJSON := f.Bool("json", false, "as JSON")
	markdown := f.Bool("markdown", false, "as a table for a pull request")
	strict := f.Bool("strict", false, "also fail when a person has to decide")
	words, err := a.parse(f, args, 1, 1)
	if err != nil {
		return err
	}
	c, now, p, err := a.compared(ctx, words[0], setup.Options{})
	if err != nil {
		return err
	}
	found := setup.Checks(ctx, c, p, now)
	switch {
	case *asJSON:
		if err := a.json(map[string]any{"changes": p.Changes, "notes": p.Notes, "checks": found}); err != nil {
			return err
		}
	case *markdown:
		fmt.Fprint(a.out, setup.Markdown(p, found))
	default:
		a.show(p)
		for _, one := range found {
			fmt.Fprintln(a.out, one)
		}
	}
	bad := len(p.Blocked())
	for _, one := range found {
		if one.Bad(*strict) {
			bad++
		}
	}
	if bad > 0 {
		return fmt.Errorf("%d changes cannot be saved like this", bad)
	}
	return nil
}
