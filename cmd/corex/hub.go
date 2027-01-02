package main

import (
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"

	"github.com/loaful/corex/internal/app"
	"github.com/loaful/corex/internal/cli"
	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/hub"
	"github.com/loaful/corex/internal/out"
)

// hubList is the resolved Hub directories and the configured list.
func hubList(c *cli.Ctx, in cli.Input) (cli.Result, error) {
	dirs, err := hub.Dirs(c.Getenv)
	if err != nil {
		return cli.Result{}, err
	}
	configured, err := hub.Configured(c.Getenv)
	if err != nil {
		return cli.Result{}, err
	}
	if configured == nil {
		configured = []string{}
	}
	path, err := hub.ConfigPath(c.Getenv)
	if err != nil {
		return cli.Result{}, err
	}
	return cli.Result{Data: map[string]any{"items": dirs, "total": len(dirs), "truncated": false, "configured": configured, "config": path}}, nil
}

func hubAdd(c *cli.Ctx, in cli.Input) (cli.Result, error) {
	ch, err := hub.Add(c.Getenv, in.Arg("dir"), in.DryRun())
	if err != nil {
		return cli.Result{}, err
	}
	if !ch.DryRun {
		if err := app.RecordOperatorHubConfig(ch.Config); err != nil {
			return cli.Result{}, err
		}
	}
	return cli.Result{Data: ch, Human: hubChangeText("add", ch)}, nil
}

func hubRemove(c *cli.Ctx, in cli.Input) (cli.Result, error) {
	ch, err := hub.Remove(c.Getenv, in.Arg("dir"), in.DryRun())
	if err != nil {
		return cli.Result{}, err
	}
	if !ch.DryRun {
		if err := app.RecordOperatorHubConfig(ch.Config); err != nil {
			return cli.Result{}, err
		}
	}
	return cli.Result{Data: ch, Human: hubChangeText("remove", ch)}, nil
}

func hubChangeText(verb string, ch hub.Change) func(io.Writer) error {
	return func(w io.Writer) error {
		p := out.Visible(ch.Path)
		cfg := out.Visible(ch.Config)
		switch {
		case verb == "add" && ch.DryRun && ch.Changed:
			_, err := fmt.Fprintf(w, "Would add Hub directory %s to %s\n", p, cfg)
			return err
		case verb == "add" && ch.DryRun:
			_, err := fmt.Fprintf(w, "Hub directory %s is already in %s (dry run)\n", p, cfg)
			return err
		case verb == "add" && ch.Changed:
			_, err := fmt.Fprintf(w, "Added Hub directory %s to %s\n", p, cfg)
			return err
		case verb == "add":
			_, err := fmt.Fprintf(w, "Hub directory %s is already in %s\n", p, cfg)
			return err
		case ch.DryRun && ch.Changed:
			_, err := fmt.Fprintf(w, "Would remove Hub directory %s from %s\n", p, cfg)
			return err
		case ch.DryRun:
			_, err := fmt.Fprintf(w, "Hub directory %s is not in %s (dry run)\n", p, cfg)
			return err
		case ch.Changed:
			_, err := fmt.Fprintf(w, "Removed Hub directory %s from %s\n", p, cfg)
			return err
		default:
			_, err := fmt.Fprintf(w, "Hub directory %s is not in %s\n", p, cfg)
			return err
		}
	}
}

// hubNotify keeps an outside program's event in the Hub's inbox and shows it
// on the desktop (app.NotifyHub). It acts as no agent, so it resolves no
// caller: a launchd job runs it.
func hubNotify(c *cli.Ctx, in cli.Input) (cli.Result, error) {
	n, err := app.ParseNotify(app.NotifyRequest{Ref: in.Str("ref"), EventID: in.Str("event-id"), Hub: in.Str("hub"), Summary: in.Str("summary")})
	if err != nil {
		return cli.Result{}, err
	}
	env, err := app.NewEnv(c.Getenv("REX_SERVER"))
	if err != nil {
		return cli.Result{}, err
	}
	if in.DryRun() {
		res, err := env.PreviewNotify(n)
		if err != nil {
			return cli.Result{}, err
		}
		return cli.Result{Data: res}, nil
	}
	ctx, cancel := within(c, 30*time.Second)
	defer cancel()
	res, err := env.NotifyHub(ctx, n)
	if err != nil {
		return cli.Result{}, err
	}
	return cli.Result{Data: res}, nil
}

// hubInbox reads a Hub's inbox for the Operator (app.ReadHubInbox), from
// the records alone: it asks no Rex, so it reads with Rex down.
func hubInbox(c *cli.Ctx, in cli.Input) (cli.Result, error) {
	env, err := app.NewEnv(c.Getenv("REX_SERVER"))
	if err != nil {
		return cli.Result{}, err
	}
	env.Progress = c.Out.ProgressReporter()
	wait := in.Duration("wait", 0)
	ctx, cancel := within(c, wait+30*time.Second)
	defer cancel()
	page, err := env.ReadHubInbox(ctx, c.Getenv, app.HubInboxRequest{Hub: in.Str("hub"), Since: int64(in.Int("since")), Wait: wait,
		Epic: in.Str("session"), Kind: in.Str("kind"), Limit: in.Int("limit"), Newest: !in.Has("since")})
	if err != nil {
		return cli.Result{}, err
	}
	return cli.Result{Data: page, Human: inboxText(page)}, nil
}

// hubTake makes the calling personal agent the owner of an Epic
// (app.TakeEpic), or the one a task's result goes to (app.TakeTask), or lists
// the Epics that wait for an owner (app.UnownedEpics).
func hubTake(c *cli.Ctx, in cli.Input) (cli.Result, error) {
	session, task := in.Arg("session"), in.Int("request")
	switch {
	case session != "" && task != 0:
		return cli.Result{}, cli.Usage(c.Cmd, "take an Epic, or with --request the result of a task: one at a time")
	case session == "" && task == 0 && (in.Bool("force") || in.Has("asked")):
		return cli.Result{}, cli.Usage(c.Cmd, "--force and --asked take the Epic you name")
	}
	asked, err := readText(in.Str("asked"), c.Stdin)
	if err != nil {
		return cli.Result{}, err
	}
	env, op, err := operator(c)
	if err != nil {
		return cli.Result{}, err
	}
	env = onServer(env, c, op.Loc.Server)
	ctx, cancel := within(c, 60*time.Second)
	defer cancel()
	if task != 0 {
		res, err := env.TakeTask(ctx, c.Getenv, app.TaskTakeRequest{Hub: in.Str("hub"), Seq: int64(task), Force: in.Bool("force"), Asked: asked, DryRun: in.DryRun()})
		if err != nil {
			return cli.Result{}, err
		}
		return cli.Result{Data: res, Human: taskTakenText(res), Warnings: untold(res.Told, res.TakenFrom, "its result")}, nil
	}
	if session == "" {
		items, err := env.UnownedEpics(ctx, c.Getenv, in.Str("hub"))
		if err != nil {
			return cli.Result{}, err
		}
		return cli.Result{Data: map[string]any{"items": items, "total": len(items), "truncated": false}, Human: unownedText(items)}, nil
	}
	res, err := env.TakeEpic(ctx, c.Getenv, app.TakeRequest{Hub: in.Str("hub"), Session: session, Force: in.Bool("force"), Asked: asked, DryRun: in.DryRun()})
	if err != nil {
		return cli.Result{}, err
	}
	return cli.Result{Data: res, Human: takenText(res), Warnings: untold(res.Told, res.TakenFrom, "the Epic")}, nil
}

// untold warns that from does not know you took what from it.
func untold(told *bool, from core.Handle, what string) []string {
	if told == nil || *told {
		return nil
	}
	return []string{fmt.Sprintf("%s was not told that you took %s: tell it with `corex mail send --to %s`", from, what, from)}
}

// taskTakenText says who hears the result of a task now.
func taskTakenText(r app.TaskTake) func(io.Writer) error {
	return func(w io.Writer) error {
		dry, to := "", string(r.Owner)
		if r.DryRun {
			dry = "dry run: "
		}
		if r.Project != "" {
			to = "the project " + r.Project + " (" + to + ")"
		}
		from := ""
		if r.TakenFrom != "" {
			from = ", not to " + string(r.TakenFrom)
		}
		_, err := fmt.Fprintf(w, "%sthe result of hub:%d (%s) comes to %s%s\n", dry, r.Request.Seq, cell(r.Request.Subject, 80), cell(to, 80), cell(from, 60))
		return err
	}
}

func hubSend(c *cli.Ctx, in cli.Input) (cli.Result, error) {
	return hubMessage(c, in, app.HubSendRequest{Session: in.Arg("session")})
}

func hubReply(c *cli.Ctx, in cli.Input) (cli.Result, error) {
	seq, _ := strconv.ParseInt(in.Arg("seq"), 10, 64) // checked as an int by the registry
	r := app.HubSendRequest{ReplyTo: seq, Kind: in.Str("kind")}
	if in.Has("expect-store-id") || in.Has("expect-intervention") || in.Has("expect-stopped") {
		// A fenced reply: it answers the occurrence it was asked about and no
		// other. The stop it names is the one it may end.
		r.Expect = &app.ReplyExpect{StoreID: in.Str("expect-store-id"), Intervention: in.Str("expect-intervention")}
		if in.Has("expect-stopped") {
			stopped := in.Str("expect-stopped") == "stopped"
			r.Expect.Stopped = &stopped
		}
	}
	return hubMessage(c, in, r)
}

// hubMessage sends the Operator's message to an Epic's lead
// (app.SendToLead).
func hubMessage(c *cli.Ctx, in cli.Input, r app.HubSendRequest) (cli.Result, error) {
	body, err := cli.ReadBody(in.Str("body"), c.Stdin)
	if err != nil {
		return cli.Result{}, err
	}
	env, op, err := operator(c)
	if err != nil {
		return cli.Result{}, err
	}
	env = onServer(env, c, op.Loc.Server)
	ctx, cancel := within(c, 30*time.Second)
	defer cancel()
	r.Hub, r.Body, r.OpID, r.DryRun = in.Str("hub"), body, in.Str("op-id"), in.DryRun()
	res, err := env.SendToLead(ctx, c.Getenv, r)
	if err != nil {
		return cli.Result{}, err
	}
	return cli.Result{Data: res}, nil
}

// hubWatch prints the changes of a Hub's journal after a cursor
// (app.WatchHub): the change stream a consumer keeps its projection with.
func hubWatch(c *cli.Ctx, in cli.Input) (cli.Result, error) {
	env, err := app.NewEnv(c.Getenv("REX_SERVER"))
	if err != nil {
		return cli.Result{}, err
	}
	ctx, cancel := within(c, 30*time.Second)
	defer cancel()
	res, err := env.WatchHub(ctx, c.Getenv, app.HubWatchRequest{Hub: in.Str("hub"), Since: int64(in.Int("since")), Limit: in.Int("limit")})
	if err != nil {
		return cli.Result{}, err
	}
	return cli.Result{Data: res, Human: watchText(res)}, nil
}

// watchText is a page of a Hub's journal as plain text.
func watchText(res app.HubWatchResult) func(io.Writer) error {
	return func(w io.Writer) error {
		if res.Gap {
			_, err := fmt.Fprintf(w, "the journal of %s has no changes from cursor %d (its last is %d): take `corex epic state --all` and start again from its cursor\n",
				cell(res.Hub, 80), res.Since, res.NextCursor)
			return err
		}
		var b strings.Builder
		fmt.Fprintf(&b, "%d change(s) after cursor %d of %s, next cursor %d\n", len(res.Changes), res.Since, cell(res.Hub, 80), res.NextCursor)
		for _, x := range res.Changes {
			fmt.Fprintf(&b, "%d  %s  %s  %s\n", x.Seq, cell(x.Session, 80), x.Kind, x.Event)
		}
		_, err := io.WriteString(w, b.String())
		return err
	}
}

// hubClaim takes the one claim on an open occurrence (app.ClaimIntervention).
func hubClaim(c *cli.Ctx, in cli.Input) (cli.Result, error) {
	env, op, err := operator(c)
	if err != nil {
		return cli.Result{}, err
	}
	env = onServer(env, c, op.Loc.Server)
	ctx, cancel := within(c, 30*time.Second)
	defer cancel()
	res, err := env.ClaimIntervention(ctx, c.Getenv, app.InterventionClaimRequest{
		Hub: in.Str("hub"), Session: in.Str("session"), Occurrence: in.Arg("intervention"), DryRun: in.DryRun()})
	if err != nil {
		return cli.Result{}, err
	}
	return cli.Result{Data: res}, nil
}

// hubEscalate hands an open occurrence to the human queue with its handoff
// (app.EscalateIntervention).
func hubEscalate(c *cli.Ctx, in cli.Input) (cli.Result, error) {
	summary, err := readText(in.Str("summary"), c.Stdin)
	if err != nil {
		return cli.Result{}, err
	}
	env, op, err := operator(c)
	if err != nil {
		return cli.Result{}, err
	}
	env = onServer(env, c, op.Loc.Server)
	ctx, cancel := within(c, 30*time.Second)
	defer cancel()
	res, err := env.EscalateIntervention(ctx, c.Getenv, app.InterventionEscalateRequest{
		Hub: in.Str("hub"), Session: in.Str("session"), Occurrence: in.Arg("intervention"), Summary: summary,
		Choices: listOf(in.Str("choices")), Blocked: listOf(in.Str("blocked")), Checks: listOf(in.Str("checks")),
		ChecksOK: in.Bool("checks-ok"), HandBackSeq: in.Int("hand-back-seq"), HandBackDigest: in.Str("hand-back-digest"),
		DryRun: in.DryRun()})
	if err != nil {
		return cli.Result{}, err
	}
	return cli.Result{Data: res}, nil
}

// hubDelivery reports the endpoint's attempt on the one delivery slot of an
// open occurrence (app.ReportDelivery).
func hubDelivery(c *cli.Ctx, in cli.Input) (cli.Result, error) {
	env, op, err := operator(c)
	if err != nil {
		return cli.Result{}, err
	}
	env = onServer(env, c, op.Loc.Server)
	ctx, cancel := within(c, 30*time.Second)
	defer cancel()
	res, err := env.ReportDelivery(ctx, c.Getenv, app.DeliveryRequest{
		Hub: in.Str("hub"), Session: in.Str("session"), Occurrence: in.Arg("intervention"), State: in.Str("state"), Selection: in.Str("selection"), Ref: in.Str("ref"), DryRun: in.DryRun()})
	if err != nil {
		return cli.Result{}, err
	}
	return cli.Result{Data: res}, nil
}

// listOf splits a comma-separated flag value into its trimmed items.
func listOf(s string) []string {
	var out []string
	for _, x := range strings.Split(s, ",") {
		if x = strings.TrimSpace(x); x != "" {
			out = append(out, x)
		}
	}
	return out
}
