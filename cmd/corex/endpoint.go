package main

import (
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/loaful/corex/internal/app"
	"github.com/loaful/corex/internal/cli"
	"github.com/loaful/corex/internal/out"
	"github.com/loaful/corex/internal/store"
)

// title capitalizes the first letter of a verb for a sentence.
func title(s string) string {
	if s == "" {
		return s
	}
	return strings.ToUpper(s[:1]) + s[1:]
}

// endpointRegister declares an endpoint for a Hub, or changes what it is told:
// the user's own shell's alone (cli.TierUser).
func endpointRegister(c *cli.Ctx, in cli.Input) (cli.Result, error) {
	env, err := app.NewEnv(c.Getenv("REX_SERVER"))
	if err != nil {
		return cli.Result{}, err
	}
	ctx, cancel := within(c, 30*time.Second)
	defer cancel()
	res, err := env.RegisterEndpoint(ctx, app.EndpointRequest{
		ID: in.Arg("id"), Hub: in.Str("hub"), Label: in.Str("label"),
		HumanSurface: in.Bool("human-surface"), Notify: in.Str("notify"), DryRun: in.DryRun(),
	})
	if err != nil {
		return cli.Result{}, err
	}
	return cli.Result{Data: res, Human: endpointText("register", res)}, nil
}

// endpointRevoke takes an endpoint back: the user's own shell's alone.
func endpointRevoke(c *cli.Ctx, in cli.Input) (cli.Result, error) {
	env, err := app.NewEnv(c.Getenv("REX_SERVER"))
	if err != nil {
		return cli.Result{}, err
	}
	ctx, cancel := within(c, 30*time.Second)
	defer cancel()
	res, err := env.RevokeEndpoint(ctx, app.EndpointRequest{ID: in.Arg("id"), Hub: in.Str("hub"), DryRun: in.DryRun()})
	if err != nil {
		return cli.Result{}, err
	}
	return cli.Result{Data: res, Human: endpointText("revoke", res)}, nil
}

// endpointOpen binds a running process to an endpoint: a seat of the Hub
// opens and closes its own bindings.
func endpointOpen(c *cli.Ctx, in cli.Input) (cli.Result, error) {
	env, op, err := operator(c)
	if err != nil {
		return cli.Result{}, err
	}
	if err := authorizeEndpoint(env, op, in.Str("hub")); err != nil {
		return cli.Result{}, err
	}
	ctx, cancel := within(c, 30*time.Second)
	defer cancel()
	res, err := env.OpenEndpoint(ctx, app.EndpointRequest{ID: in.Arg("id"), Hub: in.Str("hub"), PID: in.Int("pid"), DryRun: in.DryRun()})
	if err != nil {
		return cli.Result{}, err
	}
	return cli.Result{Data: res, Human: endpointText("open", res)}, nil
}

// endpointClose ends an endpoint's binding: a seat of the Hub closes its own.
func endpointClose(c *cli.Ctx, in cli.Input) (cli.Result, error) {
	env, op, err := operator(c)
	if err != nil {
		return cli.Result{}, err
	}
	if err := authorizeEndpoint(env, op, in.Str("hub")); err != nil {
		return cli.Result{}, err
	}
	ctx, cancel := within(c, 30*time.Second)
	defer cancel()
	res, err := env.CloseEndpoint(ctx, app.EndpointRequest{ID: in.Arg("id"), Hub: in.Str("hub"), DryRun: in.DryRun()})
	if err != nil {
		return cli.Result{}, err
	}
	return cli.Result{Data: res, Human: endpointText("close", res)}, nil
}

// endpointRun binds this process to an endpoint and runs the command in its
// place: everything the command starts speaks for the endpoint's Hub.
func endpointRun(c *cli.Ctx, in cli.Input) (cli.Result, error) {
	env, op, err := operator(c)
	if err != nil {
		return cli.Result{}, err
	}
	if err := authorizeEndpoint(env, op, in.Str("hub")); err != nil {
		return cli.Result{}, err
	}
	// It returns only when the command could not start.
	return cli.Result{}, env.EndpointExec(c, in.Arg("id"), in.Str("hub"), in.Rest("cmd"))
}

// endpointList lists the endpoints of a Hub, with whether the process each
// bound is still the one it bound.
func endpointList(c *cli.Ctx, in cli.Input) (cli.Result, error) {
	env, op, err := operator(c)
	if err != nil {
		return cli.Result{}, err
	}
	dir, err := hubDirOf(in.Str("hub"), op)
	if err != nil {
		return cli.Result{}, err
	}
	items, err := env.Endpoints(dir)
	if err != nil {
		return cli.Result{}, err
	}
	return cli.Result{Data: endpointListResult{Hub: dir, Items: items, Total: len(items)}, Human: endpointListText(dir, items)}, nil
}

// authorizeEndpoint refuses a seat that does not speak for the Hub named: the
// user, a seat of that Hub, and no other.
func authorizeEndpoint(env app.Env, op app.Operator, hub string) error {
	dir, err := hubFlagDirOf(hub)
	if err != nil {
		return err
	}
	return env.Authorize(op, app.CapEndpointBind, app.Target{HubDir: dir})
}

// hubFlagDirOf is the Hub directory a --hub flag names, resolved; "" for none.
func hubFlagDirOf(flag string) (string, error) { return app.HubFlagDir(flag) }

// hubDirOf is the Hub a command of a seat reads when --hub names none: the
// seat's own Hub, else the default Hub.
func hubDirOf(flag string, op app.Operator) (string, error) {
	if flag != "" {
		return app.HubFlagDir(flag)
	}
	if op.HubDir != "" {
		return op.HubDir, nil
	}
	return app.DefaultHubDir()
}

// endpointListResult is what endpoint list answers.
type endpointListResult struct {
	Hub   string             `json:"hub"`
	Items []app.EndpointView `json:"items"`
	Total int                `json:"total"`
}

// endpointText is register, revoke, open, and close in a sentence.
func endpointText(verb string, res app.EndpointResult) func(io.Writer) error {
	return func(w io.Writer) error {
		ep := res.Endpoint
		var line string
		switch {
		case res.DryRun && res.Changed:
			line = fmt.Sprintf("Would %s endpoint %s of %s", verb, ep.ID, out.Visible(ep.HubDir))
		case res.DryRun:
			line = fmt.Sprintf("Endpoint %s of %s: nothing to change (dry run)", ep.ID, out.Visible(ep.HubDir))
		case res.Changed:
			line = fmt.Sprintf("%s endpoint %s of %s: %s", title(verb), ep.ID, out.Visible(ep.HubDir), ep.State)
		default:
			line = fmt.Sprintf("Endpoint %s of %s: %s (nothing changed)", ep.ID, out.Visible(ep.HubDir), ep.State)
		}
		if _, err := fmt.Fprintln(w, line); err != nil {
			return err
		}
		if ep.State == store.EndpointOpen {
			_, err := fmt.Fprintf(w, "  process %d (generation %d)\n", ep.Process.PID, ep.Generation)
			return err
		}
		return nil
	}
}

// endpointListText is the endpoints of a Hub as a table.
func endpointListText(hub string, items []app.EndpointView) func(io.Writer) error {
	return func(w io.Writer) error {
		if _, err := fmt.Fprintf(w, "Hub %s: %d endpoints\n", out.Visible(hub), len(items)); err != nil {
			return err
		}
		for _, it := range items {
			line := fmt.Sprintf("  %s\t%s\tgeneration %d", it.ID, it.State, it.Generation)
			if it.Bound() {
				line += fmt.Sprintf("\tpid %d", it.Process.PID)
				if it.Live {
					line += " (live)"
				}
			}
			if it.Notify != "" {
				line += "\tnotify " + it.Notify
			}
			if _, err := fmt.Fprintln(w, line); err != nil {
				return err
			}
		}
		return nil
	}
}
