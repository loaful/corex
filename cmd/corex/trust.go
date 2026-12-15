package main

import (
	"fmt"
	"io"
	"os"
	"slices"
	"text/tabwriter"
	"time"

	"github.com/loaful/corex/internal/cli"
	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/out"
	"github.com/loaful/corex/internal/store"
	"github.com/loaful/corex/internal/trust"
)

// trustGate is the user's own trust stores and the adapter's book.
func trustGate(c *cli.Ctx) (trust.Gate, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return trust.Gate{}, err
	}
	paths, err := store.DefaultPaths()
	if err != nil {
		return trust.Gate{}, err
	}
	return trust.Gate{Stores: trust.StoresFor(home, c.Getenv), State: paths.Home}, nil
}

// trustCheck is each harness's folder-trust verdict for DIR, read only,
// and the Antigravity --settings value derived for it.
func trustCheck(c *cli.Ctx, in cli.Input) (cli.Result, error) {
	dir := in.Arg("dir")
	g, err := trustGate(c)
	if err != nil {
		return cli.Result{}, err
	}
	var verdicts []trust.Verdict
	for _, k := range []core.Kind{core.Claude, core.Codex, core.Agy, core.Pi} {
		v, err := g.Check(k, dir)
		if err != nil {
			return cli.Result{}, err
		}
		verdicts = append(verdicts, v)
	}
	derived, err := trust.Derive(g.Stores.Home, dir)
	if err != nil {
		return cli.Result{}, err
	}
	return cli.Result{Data: map[string]any{"dir": dir, "verdicts": verdicts, "settings": derived.Settings, "note": derived.Note}}, nil
}

// trustGrant is the user's "yes, I trust this folder" for every harness:
// one result per directory; a directory that fails is reported and the
// rest go on (meta.complete=false), and when none was granted the first
// failure is the command's. --dry-run resolves each project and writes
// nothing.
func trustGrant(c *cli.Ctx, in cli.Input) (cli.Result, error) {
	g, err := trustGate(c)
	if err != nil {
		return cli.Result{}, err
	}
	ctx, cancel := within(c, 30*time.Second)
	defer cancel()
	items := []map[string]any{}
	res := cli.Result{}
	var first error
	failed := func(d string, err error) {
		items = append(items, map[string]any{"dir": d, "status": "failed", "error": err.Error()})
		res.Incomplete = true
		if first == nil {
			first = err
		}
	}
	for _, d := range in.Rest("dir") {
		if in.DryRun() {
			p, err := trust.Resolve(d)
			if err != nil {
				failed(d, err)
				continue
			}
			items = append(items, map[string]any{"dir": p.Dir, "root": p.Root, "status": "would_grant", "git": p.Git()})
			continue
		}
		r, err := g.Grant(ctx, d, "explicit")
		if err != nil {
			failed(d, err)
			continue
		}
		items = append(items, map[string]any{"dir": r.Dir, "root": r.Root, "status": "granted", "source": r.Source, "claude": r.Claude, "codex": r.Codex})
	}
	res.Data = map[string]any{"items": items, "total": len(items), "truncated": false, "dry_run": in.DryRun()}
	res.Human = trustGrantText(items, in.DryRun())
	if first != nil && !slices.ContainsFunc(items, func(it map[string]any) bool { return it["status"] != "failed" }) {
		return res, first
	}
	return res, nil
}

func trustGrantText(items []map[string]any, dryRun bool) func(io.Writer) error {
	return func(w io.Writer) error {
		if len(items) == 0 {
			_, err := fmt.Fprintln(w, "No directories specified.")
			return err
		}
		tw := tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
		fmt.Fprintln(tw, "STATUS\tDIR\tROOT\tDETAIL")
		for _, it := range items {
			status := out.Visible(fmt.Sprint(it["status"]))
			dir := out.Visible(fmt.Sprint(it["dir"]))
			root := "-"
			if r, ok := it["root"].(string); ok && r != "" {
				root = out.Visible(r)
			}
			detail := "-"
			switch it["status"] {
			case "failed":
				if e, ok := it["error"].(string); ok && e != "" {
					detail = out.Visible(e)
				}
			case "would_grant":
				if g, ok := it["git"].(bool); ok {
					detail = fmt.Sprintf("git=%v", g)
				}
			case "granted":
				if src, ok := it["source"].(string); ok && src != "" {
					detail = "source=" + out.Visible(src)
				}
			}
			fmt.Fprintf(tw, "%s\t%s\t%s\t%s\n", status, dir, root, detail)
		}
		if err := tw.Flush(); err != nil {
			return err
		}
		if dryRun {
			_, err := fmt.Fprintln(w, "\n(dry run; no changes written)")
			return err
		}
		return nil
	}
}

func trustRootList(c *cli.Ctx, in cli.Input) (cli.Result, error) {
	g, err := trustGate(c)
	if err != nil {
		return cli.Result{}, err
	}
	roots, err := g.Roots()
	if err != nil {
		return cli.Result{}, err
	}
	return rootsResult(roots, false), nil
}

func trustRootAdd(c *cli.Ctx, in cli.Input) (cli.Result, error) { return updateRoots(c, in, true) }

func trustRootRemove(c *cli.Ctx, in cli.Input) (cli.Result, error) { return updateRoots(c, in, false) }

// updateRoots adds or removes declared roots and returns the roots
// afterwards; --dry-run returns what they would be.
func updateRoots(c *cli.Ctx, in cli.Input, add bool) (cli.Result, error) {
	g, err := trustGate(c)
	if err != nil {
		return cli.Result{}, err
	}
	dirs := in.Rest("dir")
	if in.DryRun() {
		preview := g.PreviewRemoveRoots
		if add {
			preview = g.PreviewAddRoots
		}
		roots, err := preview(dirs...)
		if err != nil {
			return cli.Result{}, err
		}
		return rootsResult(roots, true), nil
	}
	ctx, cancel := within(c, 30*time.Second)
	defer cancel()
	var roots []trust.Root
	if add {
		roots, err = g.AddRoots(ctx, dirs...)
	} else {
		roots, err = g.RemoveRoots(ctx, dirs...)
	}
	if err != nil {
		return cli.Result{}, err
	}
	return rootsResult(roots, false), nil
}

func rootsResult(roots []trust.Root, dryRun bool) cli.Result {
	if roots == nil {
		roots = []trust.Root{}
	}
	d := map[string]any{"items": roots, "total": len(roots), "truncated": false}
	if dryRun {
		d["dry_run"] = true
	}
	return cli.Result{Data: d, Human: rootsText(roots, dryRun)}
}

func rootsText(roots []trust.Root, dryRun bool) func(io.Writer) error {
	return func(w io.Writer) error {
		if len(roots) == 0 {
			if dryRun {
				_, err := fmt.Fprintln(w, "No trust roots declared (dry run).")
				return err
			}
			_, err := fmt.Fprintln(w, "No trust roots declared.")
			return err
		}
		tw := tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
		fmt.Fprintln(tw, "PATH\tADDED")
		for _, r := range roots {
			added := "-"
			if !r.At.IsZero() {
				added = r.At.UTC().Format("2006-01-02 15:04Z")
			}
			fmt.Fprintf(tw, "%s\t%s\n", out.Visible(r.Path), added)
		}
		if err := tw.Flush(); err != nil {
			return err
		}
		if dryRun {
			_, err := fmt.Fprintln(w, "\n(dry run; no changes written)")
			return err
		}
		return nil
	}
}
