package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/loaful/corex/internal/app"
	"github.com/loaful/corex/internal/cli"
	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/fault"
	"github.com/loaful/corex/internal/out"
)

// agentRow is an agent as `agent list` returns it: every core.Agent field,
// plus state (live or departed) and unread, its default columns.
func agentRow(a core.Agent) (map[string]any, error) {
	b, err := json.Marshal(a)
	if err != nil {
		return nil, err
	}
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		return nil, err
	}
	m["state"] = "live"
	if a.Lifecycle.DepartedAt != nil {
		m["state"] = "departed"
	}
	m["unread"] = a.Delivery.Unread
	return m, nil
}

// agentList lists the agents of the caller's Rex session, or of --session.
// It only reads: no collection, no waker repair (`agent collect` and
// `mail send` own those).
func agentList(c *cli.Ctx, in cli.Input) (cli.Result, error) {
	var env app.Env
	var err error
	sessionID := in.Str("session")
	ctx, cancel := within(c, 30*time.Second)
	defer cancel()
	var s app.Session
	if sessionID != "" {
		if env, err = app.NewEnv(c.Getenv("REX_SERVER")); err != nil {
			return cli.Result{}, err
		}
		if s, err = env.SessionByID(ctx, sessionID); err != nil {
			return cli.Result{}, err
		}
	} else {
		var loc app.Location
		if env, loc, err = caller(c); err != nil {
			return cli.Result{}, err
		}
		if s, err = env.FindSession(ctx, loc.Block); err != nil {
			return cli.Result{}, err
		}
	}
	list := env.SessionAgents
	if slices.Contains(strings.Split(in.Str("fields"), ","), "activity") {
		// Only an explicit request looks at the panes: the default list
		// reads records and mailboxes.
		list = func(s app.Session, all bool) ([]core.Agent, error) { return env.SessionAgentsObserved(ctx, s, all) }
	}
	agents, err := list(s, in.Bool("all"))
	if err != nil {
		return cli.Result{}, err
	}
	rows := make([]map[string]any, 0, len(agents))
	for _, ag := range agents {
		row, err := agentRow(ag)
		if err != nil {
			return cli.Result{}, err
		}
		rows = append(rows, row)
	}
	page, err := cli.Page(rows, in, fmt.Sprintf("agent list|%s|all=%v", s.ID(), in.Bool("all")))
	if err != nil {
		return cli.Result{}, err
	}
	now := env.Now()
	shown := agents
	return cli.Result{Data: page, Human: func(w io.Writer) error {
		if len(page.Items) == 0 {
			_, err := fmt.Fprintln(w, "No items.")
			return err
		}
		tw := tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
		fmt.Fprintln(tw, "HANDLE\tKIND\tROLE\tTAB\tSTATE\tUNREAD\tLAST DOORBELL\tBLOCK")
		byHandle := map[string]core.Agent{}
		for _, ag := range shown {
			byHandle[string(ag.Handle)] = ag
		}
		for _, row := range page.Items {
			ag := byHandle[fmt.Sprint(row["handle"])]
			state := "live"
			if d := ag.Lifecycle.DepartedAt; d != nil {
				state = "departed " + d.Local().Format("01-02 15:04")
			}
			role := ag.Role
			if role == "" {
				role = "-"
			}
			fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%d\t%s\t%s\n", out.Visible(string(ag.Handle)), ag.Kind, out.Visible(role), out.Visible(ag.Tab), state, ag.Delivery.Unread, ag.DoorbellSummary(now), ag.BlockID)
		}
		return tw.Flush()
	}}, nil
}

// agentEnv is the caller's AMQ identity: an envelope, or with --sh the
// export lines agents eval. A failure under --sh prints `false` as well,
// because `eval ""` succeeds and `eval "$(… --sh)" && …` would carry on; a
// background job no pane shows has the inherited Rex location unset, since
// it names another agent's pane.
func agentEnv(c *cli.Ctx, in cli.Input) (cli.Result, error) {
	sh := in.Bool("sh")
	data, exports, err := agentEnvData(c)
	if sh {
		if err != nil {
			prefix := ""
			if errors.Is(err, app.ErrJobNotShown) {
				prefix = "unset AM_ROOT AM_ME REX_BLOCK REX_SESSION; "
			}
			io.WriteString(c.Out.Frames(), prefix+"false\n")
			f := app.Classify(err)
			fmt.Fprintf(c.Out.Stderr, "corex: %s\n", out.Visible(f.Message))
			return cli.Result{Streamed: true}, f
		}
		io.WriteString(c.Out.Frames(), exports)
		return cli.Result{Streamed: true}, nil
	}
	if err != nil {
		return cli.Result{}, err
	}
	return cli.Result{Data: data, Human: func(w io.Writer) error { _, err := io.WriteString(w, exports); return err }}, nil
}

func agentEnvData(c *cli.Ctx) (map[string]any, string, error) {
	env, loc, err := caller(c)
	if err != nil {
		return nil, "", err
	}
	env.Getenv = c.Getenv // a role-less agent's lane reads this command's environment
	se, err := env.ShellEnvOf(loc)
	if err != nil {
		return nil, "", err
	}
	exports, err := env.Exports(loc)
	if err != nil {
		return nil, "", err
	}
	// The session is the block's as Rex places it now: an inherited
	// REX_SESSION goes stale when the operator moves the pane's window to
	// another session, so it is never read for placement.
	ctx, cancel := within(c, 10*time.Second)
	defer cancel()
	rexOut, session, err := env.RexExports(ctx, loc.Block)
	if err != nil {
		return nil, "", err
	}
	data := map[string]any{"AM_ROOT": se.AMRoot, "AM_ME": se.AMMe, "role": se.Role, "lane": se.Lane, "REX_BLOCK": loc.Block, "REX_SESSION": session}
	return data, exports + rexOut, nil
}

func agentTitle(c *cli.Ctx, in cli.Input) (cli.Result, error) {
	env, loc, err := caller(c)
	if err != nil {
		return cli.Result{}, err
	}
	ctx, cancel := within(c, 10*time.Second)
	defer cancel()
	label, err := env.SetTask(ctx, loc, strings.Join(in.Rest("task"), " "))
	if err != nil {
		return cli.Result{}, err
	}
	return cli.Result{Data: map[string]any{"label": label}, Human: line(label)}, nil
}

// line renders one line of text.
func line(s string) func(io.Writer) error {
	return func(w io.Writer) error { _, err := fmt.Fprintln(w, out.Visible(s)); return err }
}

func agentJoin(c *cli.Ctx, in cli.Input) (cli.Result, error) {
	crewName, role := in.Arg("crew"), in.Str("role")
	if crewName == "" && role == "" {
		return cli.Result{}, cli.Usage(c.Cmd, "name a CREW, a --role, or both")
	}
	env, loc, err := caller(c)
	if err != nil {
		return cli.Result{}, err
	}
	ctx, cancel := within(c, 20*time.Second)
	defer cancel()
	if in.DryRun() {
		p, err := env.PreviewJoin(ctx, loc, crewName, role)
		if err != nil {
			return cli.Result{}, err
		}
		return cli.Result{Data: p}, nil
	}
	j, err := env.Join(ctx, loc, crewName, role)
	if err != nil {
		return cli.Result{}, err
	}
	var md strings.Builder
	fmt.Fprintf(&md, "Your pane shows %s", j.Label)
	if j.Crew.Name != "" {
		fmt.Fprintf(&md, "; this Rex session is crew %s", j.Crew.Name)
	}
	md.WriteString(".\n")
	if j.Briefing != "" {
		md.WriteString("\n" + j.Briefing + "\n")
	}
	return cli.Result{Data: map[string]any{"label": j.Label, "crew": j.Crew.Name, "briefing": j.Briefing, "markdown": md.String()}, Markdown: md.String()}, nil
}

// summonData is the summon result as data: what it did, and for a start or
// resume the harness, model, and effort it launches on and each default
// harness it passed over.
func summonData(res app.SummonResult) map[string]any {
	d := map[string]any{"action": res.Action, "handles": res.Handles, "block": res.Block, "reason": res.Reason, "parent": res.Parent, "depth": res.Depth, "mailed": res.Mailed}
	if res.Handles == nil {
		d["handles"] = []core.Handle{}
	}
	if res.Harness != "" {
		d["harness"] = res.Harness
	}
	// A launch (resume or start, or its preview) names what it runs on; ""
	// is the CLI's own default.
	if res.Action == "start" || res.Action == "resume" {
		d["model"], d["effort"] = res.Model, res.Effort
	}
	if len(res.Passed) > 0 {
		d["passed_over"] = res.Passed
	}
	if res.AgentSessionID != "" {
		d["agent_session_id"] = res.AgentSessionID
	}
	if res.Cwd != "" {
		d["cwd"] = res.Cwd
	}
	if res.DryRun {
		d["dry_run"] = true
	}
	return d
}

func agentSummon(c *cli.Ctx, in cli.Input) (cli.Result, error) {
	target := in.Arg("target")
	if in.Bool("council") {
		// Settled before the caller is: a usage error is one anywhere.
		if err := app.CouncilUsage(target, in.Str("harness")); err != nil {
			return cli.Result{}, cli.Usage(c.Cmd, "%v", err)
		}
	}
	body, err := cli.ReadBody(in.Str("body"), c.Stdin)
	if err != nil {
		return cli.Result{}, err
	}
	asked := in.Str("asked")
	if strings.HasPrefix(asked, "@") || asked == "-" {
		if asked, err = cli.ReadBody(asked, c.Stdin); err != nil {
			return cli.Result{}, err
		}
	}
	env, loc, err := caller(c)
	if err != nil {
		return cli.Result{}, err
	}
	ctx, cancel := within(c, 30*time.Second)
	req := app.SummonRequest{Target: target, Kind: in.Str("kind"), Subject: in.Str("subject"), Body: body, Grant: in.Str("grant"), Asked: asked,
		Harness: in.Str("harness"), Cwd: in.Str("cwd"), Split: in.Bool("split"), Council: in.Bool("council"), NewsWithin: in.Duration("news-within", 0), DryRun: in.DryRun()}
	res, err := env.Summon(ctx, loc, req)
	cancel()
	if err != nil {
		if len(res.Seats) > 0 {
			// A council that failed midway: say which seats were mailed or launched.
			d := summonData(res)
			d["seats"] = res.Seats
			return cli.Result{Data: d}, fault.Wrap(err, fault.SeatFailed).
				WithHint("data.seats says which seats were mailed or launched; the user should look at the panes of those launched")
		}
		return cli.Result{}, err
	}
	if res.Action == "refused" {
		return cli.Result{}, app.SummonRefusal(res.Reason).With("summon", summonData(res))
	}
	timeout := in.Duration("timeout", 45*time.Second)
	if req.Council {
		return summonCouncil(c, env, loc, req, res, timeout)
	}
	d := summonData(res)
	if res.DryRun {
		return cli.Result{Data: d}, nil
	}
	if res.Block == "" {
		return cli.Result{Data: withNote(d)}, nil
	}
	wctx, wcancel := within(c, timeout)
	st, err := env.AwaitStartup(wctx, res.Block, res.Harness)
	wcancel()
	if err != nil {
		return cli.Result{Data: d}, err
	}
	if st.Handle != "" {
		// The brief first: reading the adopted identity back only adds its
		// session and directory to the result.
		if !res.Mailed {
			ctx, cancel := within(c, 20*time.Second)
			err = env.Deliver(ctx, loc, st.Handle, req)
			cancel()
			if err != nil {
				return cli.Result{Data: d}, err
			}
			res.Mailed = true
		}
		if res, err = env.Adopted(res, st.Handle); err != nil {
			return cli.Result{Data: d}, err
		}
		d = summonData(res)
	}
	d["startup"] = st.Status
	if st.Status != core.StartupAdopted {
		// Launched, not adopted: the mail waits, the user must look at the pane.
		return cli.Result{Data: d}, notAdopted(res.Block, st.Status, "%s was launched in %s but not adopted (%s); the user should look at its pane", target, res.Block, st.Status).With("startup", st.Status)
	}
	return cli.Result{Data: withNote(d)}, nil
}

// summonCouncil awaits the seats a council launched and returns every
// seat's outcome; a launched seat that was not adopted is seat_failed. A
// wait that failed keeps its own error (and exit code), with the seats and
// handles it got to in data.
func summonCouncil(c *cli.Ctx, env app.Env, loc app.Location, req app.SummonRequest, res app.SummonResult, timeout time.Duration) (cli.Result, error) {
	var err error
	if !res.DryRun {
		ctx, cancel := within(c, timeout+20*time.Second)
		err = env.AwaitCouncil(ctx, loc, req, &res, timeout)
		cancel()
	}
	d := summonData(res)
	d["seats"] = res.Seats
	if err != nil {
		return cli.Result{Data: d}, err
	}
	for _, st := range res.Seats {
		if st.Block != "" && st.Startup != core.StartupAdopted {
			hint, next := notAdoptedRecovery(st.Block, st.Startup)
			return cli.Result{Data: d}, fault.New(fault.SeatFailed, "a council seat launched in %s was not adopted (%s); the user should look at its pane", st.Block, st.Startup).
				With("block", st.Block).With("startup", st.Startup).WithHint(hint).WithNext(next)
		}
	}
	return cli.Result{Data: d}, nil
}

func agentAwait(c *cli.Ctx, in cli.Input) (cli.Result, error) {
	env, err := app.NewEnv("")
	if err != nil {
		return cli.Result{}, err
	}
	env.Progress = c.Out.ProgressReporter()
	ctx, cancel := within(c, in.Duration("timeout", 30*time.Second))
	defer cancel()
	s, err := env.AwaitStartup(ctx, in.Arg("block"), "")
	if err != nil {
		return cli.Result{}, err
	}
	if s.Status != core.StartupAdopted {
		// Its own next action would be this same wait: only the hint.
		hint, _ := notAdoptedRecovery(in.Arg("block"), s.Status)
		return cli.Result{Data: s}, fault.New(fault.NotAdopted, "the agent in %s was not adopted: %s", in.Arg("block"), s.Status).With("status", s.Status).WithHint(hint)
	}
	return cli.Result{Data: s}, nil
}

func agentRetire(c *cli.Ctx, in cli.Input) (cli.Result, error) {
	env, loc, err := caller(c)
	if err != nil {
		return cli.Result{}, err
	}
	var handles []core.Handle
	for _, h := range in.Args["handle"] {
		if !slices.Contains(handles, core.Handle(h)) {
			handles = append(handles, core.Handle(h))
		}
	}
	wait := in.Duration("timeout", 90*time.Second)
	ctx, cancel := within(c, wait+30*time.Second)
	defer cancel()
	type item struct {
		app.RetireResult
		Retired bool           `json:"retired"`
		Error   map[string]any `json:"error,omitempty"`
	}
	var items []item
	var stayed []string
	var last error
	for _, r := range env.RetireAll(ctx, loc, handles, in.Bool("force"), in.DryRun(), wait) {
		it := item{RetireResult: r.RetireResult, Retired: r.Err == nil}
		if r.Err != nil {
			e := app.Classify(r.Err)
			it.Error = map[string]any{"code": e.Code, "message": e.Message}
			stayed, last = append(stayed, string(r.Handle)), r.Err
		}
		items = append(items, it)
	}
	data := cli.List[item]{Items: items, Total: len(items)}
	if len(stayed) > 0 && len(items) > 1 {
		again := "corex agent retire " + strings.Join(stayed, " ")
		last = fault.New(fault.PartialFailure, "%s stayed: %s", strings.Join(stayed, ", "), items[slices.IndexFunc(items, func(i item) bool { return !i.Retired })].Error["message"]).
			With("failed", stayed).WithNext(again)
	}
	return cli.Result{Data: data, Incomplete: last != nil && len(items) > len(stayed)}, last
}

// agentCollect reconciles records with Rex now and brings back the dead
// wakers of live agents: those of REX_BLOCK's session from inside Rex (without
// requiring a valid adopted AMQ identity, so a stale or duplicate session
// lease never deadlocks the command invoked to reap it), or every record from
// outside Rex, which also sweeps the amq roster of handles never to be resumed
// and cleans bounded history. A record that fails, or that Rex cannot say
// anything about, does not stop the rest; it is reported.
func agentCollect(c *cli.Ctx, in cli.Input) (cli.Result, error) {
	ctx, cancel := within(c, 30*time.Second)
	defer cancel()
	env, err := app.NewEnv(c.Getenv("REX_SERVER"))
	if err != nil {
		return cli.Result{}, err
	}
	block := c.Getenv("REX_BLOCK")
	if block == "" {
		if in.DryRun() {
			// What the collect would change, found by its own checks, and
			// the history amq's cleanup would remove (its own dry run).
			plan, err := env.PlanCollect(ctx)
			if err != nil {
				return cli.Result{}, err
			}
			roster, err := env.PlanRosterSweep()
			if err != nil {
				return cli.Result{}, err
			}
			history, err := env.PlanHistoryCleanup(ctx)
			if err != nil {
				return cli.Result{}, err
			}
			return cli.Result{Data: map[string]any{"dry_run": true, "scope": "all", "collect": plan, "roster": map[string]any{"would_consider": roster}, "history": history}}, nil
		}
		data := map[string]any{"scope": "all"}
		steps := collectSteps{}
		steps.done("collect", env.Reconcile(ctx))
		// Then the handles that will never be resumed leave the amq root.
		rep, err := env.SweepRoster(ctx)
		data["roster"] = rep
		steps.done("roster", err)
		// Bound read/sent history without touching unread mail or open obligations.
		hrep, err := env.CleanupHistory(ctx)
		data["history"] = hrep
		steps.done("history", err)
		return steps.result(data)
	}
	s, err := env.FindSession(ctx, block)
	if err != nil {
		return cli.Result{}, err
	}
	data := map[string]any{"scope": "session", "session_id": s.ID()}
	if in.DryRun() {
		plan, err := env.PlanCollectSession(ctx, s)
		if err != nil {
			return cli.Result{}, err
		}
		data["dry_run"], data["collect"] = true, plan
		// What the collect also does, and the preview does not foresee.
		data["not_previewed"] = []string{"the moves of agents' blocks it records", "the follower tabs it brings along", "the dead wakers of live agents it brings back"}
		return cli.Result{Data: data}, nil
	}
	steps := collectSteps{}
	steps.done("collect", env.ReconcileSession(ctx, s))
	steps.done("supervise", env.SuperviseSession(ctx, s))
	return steps.result(data)
}

// collectSteps are the steps of an agent collect, each run whether or not
// the one before it failed. A step goes on past a record it cannot settle,
// so one that failed did the rest of its work: any failure is a partial
// one, and the step's warning names each record.
type collectSteps struct {
	batch
	warnings []string
}

func (c *collectSteps) done(name string, err error) {
	c.total++
	if err != nil {
		c.fail(name, err)
		c.warnings = append(c.warnings, name+": "+err.Error())
	}
}

func (c *collectSteps) result(data any) (cli.Result, error) {
	c.what = "steps"
	return c.partial(cli.Result{Data: data, Warnings: c.warnings}, "the warnings name what each could not settle, and the rest was settled")
}
