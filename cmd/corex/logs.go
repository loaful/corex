package main

import (
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/loaful/corex/internal/cli"
	"github.com/loaful/corex/internal/logs"
	"github.com/loaful/corex/internal/out"
	"github.com/loaful/corex/internal/store"
)

// The logs commands read <state>/logs and write nothing under the state
// directory: they resolve its path only, never an Env (which would make
// directories or take locks).

func logsList(c *cli.Ctx, in cli.Input) (cli.Result, error) {
	paths, err := store.DefaultPaths()
	if err != nil {
		return cli.Result{}, err
	}
	d, err := logs.OpenDir(paths.Logs())
	if err != nil {
		return cli.Result{}, err
	}
	defer d.Close()
	files, err := d.List()
	if err != nil {
		return cli.Result{}, err
	}
	page, err := cli.Page(files, in, "logs list")
	if err != nil {
		return cli.Result{}, err
	}
	return cli.Result{Data: page, Human: func(w io.Writer) error {
		if len(page.Items) == 0 {
			_, err := fmt.Fprintln(w, "No logs.")
			return err
		}
		tw := tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
		fmt.Fprintln(tw, "NAME\tKIND\tFOR\tSIZE\tMODIFIED")
		for _, f := range page.Items {
			who := cmpOr(f.Handle, f.Session, "-")
			fmt.Fprintf(tw, "%s\t%s\t%s\t%d\t%s\n", out.Visible(f.Name), f.Kind, out.Visible(who), f.Size, f.Modified.Local().Format("2006-01-02 15:04:05"))
		}
		return tw.Flush()
	}}, nil
}

func cmpOr(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}

func logsShow(c *cli.Ctx, in cli.Input) (cli.Result, error) {
	paths, err := store.DefaultPaths()
	if err != nil {
		return cli.Result{}, err
	}
	q, err := logsQuery(c, in, time.Now())
	if err != nil {
		return cli.Result{}, err
	}
	q.Grep, q.Tail = in.Str("grep"), in.Int("tail")
	d, err := logs.OpenDir(paths.Logs())
	if err != nil {
		return cli.Result{}, err
	}
	defer d.Close()
	lines, matched, err := d.Show(q)
	if err != nil {
		return cli.Result{}, err
	}
	data := cli.List[logs.Line]{Items: lines, Total: matched, Truncated: matched > len(lines)}
	return cli.Result{Data: data, Human: func(w io.Writer) error {
		for _, l := range lines {
			if _, err := fmt.Fprintf(w, "%s:%d %s\n", out.Visible(l.File), l.Line, l.Text); err != nil {
				return err
			}
		}
		if data.Truncated {
			_, err := fmt.Fprintf(w, "(the last %d of %d matching lines; --tail N shows more)\n", len(lines), matched)
			return err
		}
		return nil
	}}, nil
}

func logsExport(c *cli.Ctx, in cli.Input) (cli.Result, error) {
	paths, err := store.DefaultPaths()
	if err != nil {
		return cli.Result{}, err
	}
	now := time.Now()
	q, err := logsQuery(c, in, now)
	if err != nil {
		return cli.Result{}, err
	}
	home, _ := os.UserHomeDir()
	d, err := logs.OpenDir(paths.Logs())
	if err != nil {
		return cli.Result{}, err
	}
	defer d.Close()
	res, err := logs.Export(logs.ExportRequest{Logs: d, StateHome: paths.Home, UserHome: home, Out: in.Str("out"),
		Version: version(), Now: now, Query: q, DryRun: in.DryRun()})
	if err != nil {
		return cli.Result{}, err
	}
	return cli.Result{Data: res, Human: func(w io.Writer) error {
		verb := "wrote"
		if !res.Written {
			verb = "would write"
		}
		fmt.Fprintf(w, "%s %s: manifest.json and %d redacted logs\n", verb, out.Visible(res.Out), len(res.Files))
		for _, f := range res.Files {
			fmt.Fprintf(w, "  logs/%s  %d bytes (of %d)\n", out.Visible(f.Name), f.Size, f.SourceSize)
		}
		return nil
	}}, nil
}

// logsQuery reads the selection show and export share: the named files,
// --since, and --handle.
func logsQuery(c *cli.Ctx, in cli.Input, now time.Time) (logs.Query, error) {
	q := logs.Query{Names: in.Rest("name"), Handle: in.Str("handle")}
	if s := in.Str("since"); s != "" {
		t, err := parseSince(s, now)
		if err != nil {
			return q, cli.Usage(c.Cmd, "--since %s is neither a duration (2h, 30m, 3d) nor an RFC 3339 time", out.Visible(s))
		}
		q.Since = t
	}
	return q, nil
}

// parseSince is a duration back from now (Go's units, plus d for days) or
// an RFC 3339 time.
func parseSince(s string, now time.Time) (time.Time, error) {
	if days, ok := strings.CutSuffix(s, "d"); ok {
		if n, err := strconv.Atoi(days); err == nil && n > 0 {
			return now.AddDate(0, 0, -n), nil
		}
	}
	if d, err := time.ParseDuration(s); err == nil {
		if d <= 0 {
			return time.Time{}, fmt.Errorf("not positive")
		}
		return now.Add(-d), nil
	}
	return time.Parse(time.RFC3339, s)
}
