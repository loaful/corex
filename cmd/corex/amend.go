package main

import (
	"fmt"
	"io"
	"os"
	"time"

	"github.com/loaful/corex/internal/app"
	"github.com/loaful/corex/internal/cli"
	"github.com/loaful/corex/internal/fault"
)

// epicAmend proposes an amendment to a running Epic's grant for the
// Operator (app.ProposeAmendment).
func epicAmend(c *cli.Ctx, in cli.Input) (cli.Result, error) {
	goal, asked := in.Str("goal"), in.Str("asked")
	stdinCount := 0
	for _, v := range []string{in.Str("input"), goal, asked} {
		if v == "-" {
			stdinCount++
		}
	}
	if stdinCount > 1 {
		return cli.Result{}, cli.Usage(c.Cmd, "only one of --input, --goal, and --asked may read stdin (-)")
	}
	text, path, err := amendGoal(goal, c.Stdin)
	if err != nil {
		return cli.Result{}, err
	}
	if asked, err = readText(asked, c.Stdin); err != nil {
		return cli.Result{}, err
	}
	env, op, err := operator(c)
	if err != nil {
		return cli.Result{}, err
	}
	env = onServer(env, c, op.Loc.Server)
	ctx, cancel := within(c, 30*time.Second)
	defer cancel()
	res, err := env.ProposeAmendment(ctx, c.Getenv, app.AmendRequest{Hub: in.Str("hub"), Session: in.Arg("session"), Goal: text, GoalPath: path,
		Asked: asked, Releases: in.All("release"), OpID: in.Str("op-id"), DryRun: in.DryRun()})
	if err != nil {
		return cli.Result{}, err
	}
	return cli.Result{Data: res}, nil
}

// amendGoal is the new contract --goal names, its bytes read now (the
// proposal keeps them, not the path), and the file's path ("" for stdin);
// nil bytes for no --goal.
func amendGoal(goal string, stdin io.Reader) ([]byte, string, error) {
	switch goal {
	case "":
		return nil, "", nil
	case "-":
		_, text, err := epicGoal(goal, stdin)
		return []byte(text), "", err
	}
	f, err := os.Open(goal)
	if err != nil {
		return nil, "", fault.New(fault.InvalidInput, "--goal %s: %v", goal, err)
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, app.EpicGoalMax+1))
	if err != nil {
		return nil, "", fault.New(fault.InvalidInput, "--goal %s: %v", goal, err)
	}
	return b, goal, nil
}

// epicAmendList lists a Hub's amendments for the Operator.
func epicAmendList(c *cli.Ctx, in cli.Input) (cli.Result, error) {
	env, err := app.NewEnv(c.Getenv("REX_SERVER"))
	if err != nil {
		return cli.Result{}, err
	}
	items, err := env.ListAmendments(c.Getenv, app.AmendListRequest{Hub: in.Str("hub"), Epic: in.Str("session"), All: in.Bool("all")})
	if err != nil {
		return cli.Result{}, err
	}
	scope := fmt.Sprintf("epic amend list|%s|%s|%v", in.Str("hub"), in.Str("session"), in.Bool("all"))
	page, err := cli.Page(items, in, scope)
	if err != nil {
		return cli.Result{}, err
	}
	return cli.Result{Data: page}, nil
}

// epicAmendShow shows one amendment with its diff for the Operator.
func epicAmendShow(c *cli.Ctx, in cli.Input) (cli.Result, error) {
	env, err := app.NewEnv(c.Getenv("REX_SERVER"))
	if err != nil {
		return cli.Result{}, err
	}
	s, err := env.ShowAmendment(c.Getenv, in.Str("hub"), in.Arg("am"))
	if err != nil {
		return cli.Result{}, err
	}
	return cli.Result{Data: s, Markdown: s.Markdown}, nil
}

// epicAmendApprove approves an amendment for the approver
// (app.ApproveAmendment).
func epicAmendApprove(c *cli.Ctx, in cli.Input) (cli.Result, error) {
	if in.Str("input") == "-" && in.Str("asked") == "-" {
		return cli.Result{}, cli.Usage(c.Cmd, "--input - and --asked - both read stdin: give one of them as a file or text")
	}
	asked, err := readText(in.Str("asked"), c.Stdin)
	if err != nil {
		return cli.Result{}, err
	}
	env, err := app.NewEnv(c.Getenv("REX_SERVER"))
	if err != nil {
		return cli.Result{}, err
	}
	ctx, cancel := within(c, 30*time.Second)
	defer cancel()
	res, err := env.ApproveAmendment(ctx, c.Getenv, app.ApproveRequest{Hub: in.Str("hub"), AmID: in.Arg("am"), ExpectedSHA256: in.Str("expected-sha256"),
		Asked: asked, Via: in.Str("via"), OpID: in.Str("op-id"), DryRun: in.DryRun()})
	if err != nil {
		return cli.Result{}, err
	}
	if res.Notice != nil && !res.Notice.Sent {
		c.Warn.Add(fmt.Sprintf("r%d stands; its lead was not told (%s) and reads it with epic grant on revive", res.Revision, res.Notice.Reason))
	}
	return cli.Result{Data: res}, nil
}

// epicAmendDrop drops a pending amendment for the Operator.
func epicAmendDrop(c *cli.Ctx, in cli.Input) (cli.Result, error) {
	env, err := app.NewEnv(c.Getenv("REX_SERVER"))
	if err != nil {
		return cli.Result{}, err
	}
	ctx, cancel := within(c, 10*time.Second)
	defer cancel()
	res, err := env.DropAmendment(ctx, c.Getenv, in.Str("hub"), in.Arg("am"), in.DryRun())
	if err != nil {
		return cli.Result{}, err
	}
	return cli.Result{Data: res}, nil
}
