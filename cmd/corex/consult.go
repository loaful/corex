package main

import (
	"fmt"
	"slices"
	"time"

	"github.com/loaful/corex/internal/app"
	"github.com/loaful/corex/internal/cli"
)

// consultOpen opens a consultant in a tab of the live Hub session and waits
// for its adoption: exit 0 adopted (or a dry run, or a replay), 7 launched
// but not adopted, with what the tab shows in data.
func consultOpen(c *cli.Ctx, in cli.Input) (cli.Result, error) {
	asked, err := readText(in.Str("asked"), c.Stdin)
	if err != nil {
		return cli.Result{}, err
	}
	brief, err := readText(in.Str("brief"), c.Stdin)
	if err != nil {
		return cli.Result{}, err
	}
	env, op, err := operator(c)
	if err != nil {
		return cli.Result{}, err
	}
	env = onServer(env, c, op.Loc.Server)
	ctx, cancel := within(c, in.Duration("timeout", 90*time.Second))
	defer cancel()
	res, err := env.OpenConsult(ctx, op, app.ConsultRequest{Name: in.Arg("name"), Cwd: in.Str("cwd"), Harness: in.Str("harness"), Asked: asked, Brief: brief,
		Hub: in.Str("hub"), Session: in.Str("session"), OpID: in.Str("op-id"), DryRun: in.DryRun()})
	if err != nil {
		if res.SessionID != "" && res.Replayed {
			return cli.Result{Data: res}, err
		}
		return cli.Result{}, err
	}
	if res.DryRun || res.Replayed {
		return cli.Result{Data: res}, nil
	}
	res, st, err := env.AwaitConsult(ctx, res)
	if err != nil {
		return cli.Result{Data: res}, err
	}
	if res.Status != app.ConsultAdopted {
		return cli.Result{Data: res}, notAdopted(res.Block, st.Status, "the consult was launched in %s but not adopted (%s); the user should look at its tab", res.Block, st.Status).
			With("startup", st.Status).With("block", res.Block).With("window", res.Window).With("session_id", res.SessionID)
	}
	return cli.Result{Data: res}, nil
}

// consultList lists a Hub's consults.
func consultList(c *cli.Ctx, in cli.Input) (cli.Result, error) {
	env, rd, err := reader(c)
	if err != nil {
		return cli.Result{}, err
	}
	env = onServer(env, c, rd.Loc.Server)
	ctx, cancel := within(c, 30*time.Second)
	defer cancel()
	hub, closed := in.Str("hub"), in.Bool("include-closed")
	entries, err := env.ListConsults(ctx, rd, hub, closed)
	if err != nil {
		return cli.Result{}, err
	}
	page, err := cli.Page(entries, in, fmt.Sprintf("consult list|%s|closed=%v", hub, closed))
	if err != nil {
		return cli.Result{}, err
	}
	return cli.Result{Data: page}, nil
}

// consultClose closes one consult's tab.
func consultClose(c *cli.Ctx, in cli.Input) (cli.Result, error) {
	block, receipt, opID := in.Arg("block"), in.Str("receipt"), in.Str("op-id")
	if n := len(slices.DeleteFunc([]string{block, receipt, opID}, func(v string) bool { return v == "" })); n != 1 {
		return cli.Result{}, cli.Usage(c.Cmd, "name one of a consult block, --receipt, or --op-id")
	}
	if block == "" && in.Bool("force") {
		return cli.Result{}, cli.Usage(c.Cmd, "--force closes a running consult by its block; an unbound launch has nothing to force")
	}
	env, op, err := operator(c)
	if err != nil {
		return cli.Result{}, err
	}
	env = onServer(env, c, op.Loc.Server)
	ctx, cancel := within(c, 30*time.Second)
	defer cancel()
	if block == "" {
		res, err := env.DismissUnbound(ctx, op, receipt, opID, in.DryRun())
		return cli.Result{Data: res}, err
	}
	res, err := env.CloseConsult(ctx, op, block, in.Bool("force"), in.DryRun())
	return cli.Result{Data: res}, err
}
