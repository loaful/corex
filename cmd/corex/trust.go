package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strconv"
	"text/tabwriter"
	"time"

	"github.com/loaful/corex/internal/cli"
	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/fault"
	"github.com/loaful/corex/internal/install"
	"github.com/loaful/corex/internal/store"
	"github.com/loaful/corex/internal/trust"
)

// trustGate is the user's own trust stores and the adapter's book.
func trustGate(c *cli.Ctx) (trust.Gate, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return trust.Gate{}, err
	}
	config, err := core.ConfigDir(c.Getenv)
	if err != nil {
		return trust.Gate{}, err
	}
	paths, err := store.DefaultPaths()
	if err != nil {
		return trust.Gate{}, err
	}
	return trust.Gate{Stores: trust.StoresFor(home, c.Getenv), Config: config, State: paths.Home, Codex: install.InstalledCodex()}, nil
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
		res.Warnings = appendUnlogged(res.Warnings, "granted", r.Root, r.Unlogged)
	}
	res.Data = map[string]any{"items": items, "total": len(items), "truncated": false, "dry_run": in.DryRun()}
	if first != nil && !slices.ContainsFunc(items, func(it map[string]any) bool { return it["status"] != "failed" }) {
		return res, first
	}
	return res, nil
}

// trustList is every grant in the book with its live state in Claude's and
// Codex's stores, read only.
func trustList(c *cli.Ctx, in cli.Input) (cli.Result, error) {
	g, err := trustGate(c)
	if err != nil {
		return cli.Result{}, err
	}
	grants, err := g.List()
	if err != nil {
		return cli.Result{}, err
	}
	page, err := cli.Page(grants, in, "trust list")
	if err != nil {
		return cli.Result{}, err
	}
	return cli.Result{Data: page, Human: func(w io.Writer) error { return grantsText(w, page.Items) }}, nil
}

// grantsText is trust list's table: every root in full, since a path cut
// short names no grant.
func grantsText(w io.Writer, grants []trust.GrantState) error {
	if len(grants) == 0 {
		_, err := fmt.Fprintln(w, "No items.")
		return err
	}
	tw := tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "ROOT\tSOURCE\tEXISTS\tCLAUDE\tCODEX\tROOT_DECLARED")
	for _, g := range grants {
		declared := "-"
		if g.RootDeclared != nil {
			declared = strconv.FormatBool(*g.RootDeclared)
		}
		fmt.Fprintf(tw, "%s\t%s\t%v\t%s\t%s\t%s\n", g.Root, g.Source, g.Exists, g.Claude, g.Codex, declared)
	}
	return tw.Flush()
}

// trustRevoke takes back corex's grant of each directory: one result per
// directory, as trust grant reports them; a directory with no grant, or
// whose revoke fails, is reported and the rest go on (meta.complete=false),
// and when none was revoked the first failure is the command's. --dry-run
// reports what each store would get and writes nothing.
func trustRevoke(c *cli.Ctx, in cli.Input) (cli.Result, error) {
	g, err := trustGate(c)
	if err != nil {
		return cli.Result{}, err
	}
	ctx, cancel := within(c, 30*time.Second)
	defer cancel()
	items := []map[string]any{}
	res := cli.Result{}
	var first error
	for _, d := range in.Rest("dir") {
		var r trust.Revocation
		if in.DryRun() {
			r, err = g.PreviewRevoke(d)
		} else {
			r, err = g.Revoke(ctx, d)
		}
		if err != nil {
			err = revokeFault(err)
			items = append(items, map[string]any{"dir": d, "status": "failed", "error": err.Error()})
			res.Incomplete = true
			if first == nil {
				first = err
			}
			continue
		}
		items = append(items, revocationItem(r, in.DryRun()))
		res.Warnings = appendUnlogged(res.Warnings, "revoked", r.Root, r.Unlogged)
	}
	res.Data = map[string]any{"items": items, "total": len(items), "truncated": false, "dry_run": in.DryRun()}
	if first != nil && !slices.ContainsFunc(items, func(it map[string]any) bool { return it["status"] != "failed" }) {
		return res, first
	}
	return res, nil
}

// revokeFault names a directory with no grant as not_found (kind grant).
func revokeFault(err error) error {
	var ng trust.NotGranted
	if errors.As(err, &ng) {
		return fault.New(fault.NotFound, "%s", ng.Error()).With("kind", "grant").WithNext("corex trust list").WithCause(err)
	}
	return err
}

// appendUnlogged warns of a grant or revoke (done names which) of root
// that was done but that logs/trust.log lacks, for the reason unlogged:
// the command still succeeds, since the stores already say what it did.
func appendUnlogged(w []string, done, root, unlogged string) []string {
	if unlogged == "" {
		return w
	}
	return append(w, done+" "+root+", but logs/trust.log did not record it: "+unlogged)
}

// revocationItem is one revoked grant as trust revoke and trust root remove
// --revoke report it.
func revocationItem(r trust.Revocation, dryRun bool) map[string]any {
	status := "revoked"
	if dryRun {
		status = "would_revoke"
	}
	it := map[string]any{"root": r.Root, "status": status, "source": r.Source, "claude": r.Claude, "codex": r.Codex}
	if r.Dir != "" {
		it["dir"] = r.Dir
	}
	if r.Note != "" {
		it["note"] = r.Note
	}
	return it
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

func trustRootAdd(c *cli.Ctx, in cli.Input) (cli.Result, error) {
	g, err := trustGate(c)
	if err != nil {
		return cli.Result{}, err
	}
	dirs := in.Rest("dir")
	if in.DryRun() {
		roots, err := g.PreviewAddRoots(dirs...)
		if err != nil {
			return cli.Result{}, err
		}
		return rootsResult(roots, true), nil
	}
	ctx, cancel := within(c, 30*time.Second)
	defer cancel()
	roots, err := g.AddRoots(ctx, dirs...)
	if err != nil {
		return cli.Result{}, err
	}
	return rootsResult(roots, false), nil
}

// trustRootRemove drops declared roots and returns the roots afterwards
// and the grants each removed root made; with --revoke it revokes those
// grants too, reported per grant. --dry-run returns what it would do.
func trustRootRemove(c *cli.Ctx, in cli.Input) (cli.Result, error) {
	g, err := trustGate(c)
	if err != nil {
		return cli.Result{}, err
	}
	dirs, revoke := in.Rest("dir"), in.Bool("revoke")
	var rm trust.RootRemoval
	if in.DryRun() {
		rm, err = g.PreviewRemoveRoots(revoke, dirs...)
	} else {
		ctx, cancel := within(c, 30*time.Second)
		defer cancel()
		rm, err = g.RemoveRoots(ctx, revoke, dirs...)
	}
	if err != nil {
		return cli.Result{}, err
	}
	res := rootsResult(rm.Roots, in.DryRun())
	grants := []map[string]any{}
	for _, r := range rm.Grants {
		res.Warnings = appendUnlogged(res.Warnings, "revoked", r.Root, r.Unlogged)
		if revoke {
			grants = append(grants, revocationItem(r, in.DryRun()))
		} else {
			grants = append(grants, map[string]any{"root": r.Root, "source": r.Source})
		}
	}
	res.Data.(map[string]any)["grants"] = grants
	return res, nil
}

func rootsResult(roots []trust.Root, dryRun bool) cli.Result {
	if roots == nil {
		roots = []trust.Root{}
	}
	d := map[string]any{"items": roots, "total": len(roots), "truncated": false}
	if dryRun {
		d["dry_run"] = true
	}
	return cli.Result{Data: d}
}
