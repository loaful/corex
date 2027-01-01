package main

import (
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/loaful/corex/internal/app"
	"github.com/loaful/corex/internal/cli"
	"github.com/loaful/corex/internal/out"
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
		HumanSurface: in.Bool("human-surface"), Notify: in.Str("notify"), Priority: in.Int("priority"), DryRun: in.DryRun(),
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

// endpointReport records what an endpoint says of itself: whether it can be
// reached now and why not, and when the human last spoke at it. Its own seat
// reports it, or the user.
func endpointReport(c *cli.Ctx, in cli.Input) (cli.Result, error) {
	env, op, err := operator(c)
	if err != nil {
		return cli.Result{}, err
	}
	if err := authorizeEndpoint(env, op, in.Str("hub")); err != nil {
		return cli.Result{}, err
	}
	rep := app.EndpointReport{ID: in.Arg("id"), Hub: in.Str("hub"), DryRun: in.DryRun()}
	if in.Has("reachable") {
		rep.Reachable = in.Str("reachable")
	}
	if in.Has("hold-reason") {
		v := in.Str("hold-reason")
		rep.HoldReason = &v
	}
	if in.Has("last-human-at") {
		at, err := time.Parse(time.RFC3339, in.Str("last-human-at"))
		if err != nil {
			return cli.Result{}, fmt.Errorf("%w: --last-human-at %s: want an RFC 3339 time", app.ErrUsage, in.Str("last-human-at"))
		}
		rep.LastHumanAt = &at
	}
	ctx, cancel := within(c, 30*time.Second)
	defer cancel()
	res, err := env.ReportEndpoint(ctx, op, rep)
	if err != nil {
		return cli.Result{}, err
	}
	return cli.Result{Data: res, Human: endpointText("report", res)}, nil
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
	dir, items, err := env.ListEndpoints(op, in.Str("hub"))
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
		if b, ok := ep.Current(); ok {
			_, err := fmt.Fprintf(w, "  process %d (generation %d)\n", b.Process.PID, b.Generation)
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
			if b, ok := it.Current(); ok {
				line += fmt.Sprintf("\tpid %d", b.Process.PID)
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
