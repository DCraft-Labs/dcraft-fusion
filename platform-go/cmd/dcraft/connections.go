package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"slices"
	"strings"
	"text/tabwriter"
	"time"

	"dcraft/platform/internal/setup"
)

func (a *app) table(head string) *tabwriter.Writer {
	w := tabwriter.NewWriter(a.out, 2, 4, 2, ' ', 0)
	fmt.Fprintln(w, head)
	return w
}

func known[T any](v *T, unit string) string {
	if v == nil {
		return "not known"
	}
	return fmt.Sprint(*v) + unit
}

func (a *app) status(ctx context.Context, args []string) error {
	f := flag.NewFlagSet("status", flag.ContinueOnError)
	words, err := a.parse(f, args, 0, 1)
	if err != nil {
		return err
	}
	c, err := a.client(ctx)
	if err != nil {
		return err
	}
	list, err := c.Connections(ctx)
	if err != nil {
		return err
	}
	if len(words) == 1 {
		one, err := setup.Named(list, words[0])
		if err != nil {
			return err
		}
		list = []setup.Listed{one}
	}
	if len(list) == 0 {
		fmt.Fprintln(a.out, "There are no connections.")
		return nil
	}
	w := a.table("CONNECTION\tSTATUS\tTABLES\tBEHIND\tWAITING\tLAST COMMIT\tPROBLEM")
	bad := 0
	for _, one := range list {
		s, err := c.Stats(ctx, one.ID)
		if err != nil {
			return fmt.Errorf("%s: %w", one.Name, err)
		}
		problem := s.Problem()
		if problem != "" {
			bad++
		}
		last := "not known"
		if s.LastCommit != nil {
			last = s.LastCommit.Local().Format(time.DateTime)
		}
		fmt.Fprintf(w, "%s\t%s\t%d\t%s\t%s\t%s\t%s\n", one.Name, one.Status, s.Tables, known(s.Lag, " s"), known(s.Waiting, ""), last, problem)
	}
	if err := w.Flush(); err != nil {
		return err
	}
	if bad > 0 {
		return fmt.Errorf("%d of %d connections have a problem", bad, len(list))
	}
	return nil
}

func (a *app) list(ctx context.Context, args []string) error {
	f := flag.NewFlagSet("list", flag.ContinueOnError)
	asJSON := f.Bool("json", false, "as JSON")
	words, err := a.parse(f, args, 1, 1)
	if err != nil {
		return err
	}
	c, err := a.client(ctx)
	if err != nil {
		return err
	}
	var rows [][]string
	head := "NAME\tTYPE"
	switch words[0] {
	case "sources", "destinations":
		list, _, err := c.Systems(ctx, strings.TrimSuffix(words[0], "s"))
		if err != nil {
			return err
		}
		for _, s := range list {
			rows = append(rows, []string{s.Name, s.Type})
		}
	case "connections":
		head = "NAME\tSTATUS"
		list, err := c.Connections(ctx)
		if err != nil {
			return err
		}
		for _, s := range list {
			rows = append(rows, []string{s.Name, s.Status})
		}
	case "types":
		head = "TYPE\tFOR\tNAME"
		if rows, err = c.Types(ctx); err != nil {
			return err
		}
	case "comparisons":
		head = "CONNECTION\tTABLE\tRESULT\tSTARTED\tREASON"
		list, err := c.Runs(ctx)
		if err != nil {
			return err
		}
		for _, r := range list {
			rows = append(rows, []string{r.Connection, r.Table, r.Result(), r.Started, r.Reason})
		}
	default:
		return misused("dcraft list knows sources, destinations, connections, types and comparisons")
	}
	if *asJSON {
		names, out := strings.Split(strings.ToLower(head), "\t"), []map[string]string{}
		for _, r := range rows {
			one := map[string]string{}
			for i, n := range names {
				one[n] = r[i]
			}
			out = append(out, one)
		}
		return a.json(out)
	}
	w := a.table(head)
	for _, r := range rows {
		fmt.Fprintln(w, strings.Join(r, "\t"))
	}
	return w.Flush()
}

func (a *app) json(v any) error {
	e := json.NewEncoder(a.out)
	e.SetIndent("", "  ")
	return e.Encode(v)
}

// named signs in and finds a connection.
func (a *app) named(ctx context.Context, name string) (*setup.Client, setup.Listed, error) {
	c, err := a.client(ctx)
	if err != nil {
		return nil, setup.Listed{}, err
	}
	list, err := c.Connections(ctx)
	if err != nil {
		return nil, setup.Listed{}, err
	}
	one, err := setup.Named(list, name)
	return c, one, err
}

func (a *app) start(ctx context.Context, args []string) error {
	words, err := a.parse(flag.NewFlagSet("start", flag.ContinueOnError), args, 1, 1)
	if err != nil {
		return err
	}
	c, one, err := a.named(ctx, words[0])
	if err != nil {
		return err
	}
	if one.Status == "active" {
		fmt.Fprintf(a.out, "%s runs already.\n", one.Name)
		return nil
	}
	if err := c.Start(ctx, one.ID, one.Status); err != nil {
		return err
	}
	fmt.Fprintf(a.out, "%s runs.\n", one.Name)
	return nil
}

func (a *app) pause(ctx context.Context, args []string) error {
	words, err := a.parse(flag.NewFlagSet("pause", flag.ContinueOnError), args, 1, 1)
	if err != nil {
		return err
	}
	c, one, err := a.named(ctx, words[0])
	if err != nil {
		return err
	}
	if one.Status == "paused" {
		fmt.Fprintf(a.out, "%s is paused already.\n", one.Name)
		return nil
	}
	if err := c.Pause(ctx, one.ID); err != nil {
		return err
	}
	fmt.Fprintf(a.out, "%s is paused. The source keeps its changes for it, which takes space there.\n", one.Name)
	return nil
}

func (a *app) reload(ctx context.Context, args []string) error {
	f := flag.NewFlagSet("reload", flag.ContinueOnError)
	from := f.String("from", "", "first key; only this part of the table is copied again")
	to := f.String("to", "", "last key")
	words, err := a.parse(f, args, 2, -1)
	if err != nil {
		return err
	}
	c, one, err := a.named(ctx, words[0])
	if err != nil {
		return err
	}
	if err := c.Reload(ctx, one.ID, words[1:], *from, *to); err != nil {
		return err
	}
	fmt.Fprintf(a.out, "%s is copied again.\n", strings.Join(words[1:], ", "))
	return nil
}

func (a *app) compare(ctx context.Context, args []string) error {
	f := flag.NewFlagSet("compare", flag.ContinueOnError)
	repair := f.Bool("repair", false, "load rows that differ again")
	wait := f.Bool("wait", false, "wait for the result; it is an error when the copy differs")
	limit := f.Duration("timeout", time.Hour, "how long to wait")
	words, err := a.parse(f, args, 2, 2)
	if err != nil {
		return err
	}
	c, one, err := a.named(ctx, words[0])
	if err != nil {
		return err
	}
	run, err := c.Compare(ctx, one.ID, words[1], *repair)
	if err != nil {
		return err
	}
	if !*wait {
		fmt.Fprintf(a.out, "The comparison of %s has begun. dcraft list comparisons shows its result.\n", run.Table)
		return nil
	}
	ctx, stop := context.WithTimeout(ctx, *limit)
	defer stop()
	for run.Verdict == "" {
		select {
		case <-ctx.Done():
			return errors.New("the comparison is not finished yet. It goes on without this command")
		case <-time.After(2 * time.Second):
		}
		if run, err = c.Run(ctx, run.ID); err != nil {
			return err
		}
	}
	fmt.Fprintf(a.out, "%s: %s\n", run.Table, run.Result())
	if run.Reason != "" {
		fmt.Fprintln(a.out, run.Reason)
	}
	if !slices.Contains([]string{"same", "repaired"}, run.Verdict) {
		return fmt.Errorf("the result is %q", run.Verdict)
	}
	return nil
}
