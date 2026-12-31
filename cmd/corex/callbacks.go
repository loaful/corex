package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"path/filepath"
	"strconv"
	"time"

	"github.com/loaful/corex/internal/app"
	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/install"
	"github.com/loaful/corex/internal/logs"
	"github.com/loaful/corex/internal/out"
	"github.com/loaful/corex/internal/store"
)

// The four internal callbacks (§3.2): what installed hooks and amq wake run.
// Their argv, output, and exit codes are other programs' protocols, kept
// byte for byte; they are not in help, schema, or the skill.

// runHook is `hook <event> --agent <kind>`, the command every installed
// hook runs ('<bin>' hook <event> --agent <kind> 2>/dev/null || true). Every
// exit prints a reply in the harness's format, a panic included:
// Antigravity reads a JSON object even when the adapter has nothing to say
// or failed. Failures go to logs/hooks.log, the only place a hook's
// problems can be read.
func runHook(args []string, s out.Streams, getenv func(string) string, stdin io.Reader) (code int) {
	if len(args) == 0 {
		fmt.Fprintln(s.Stderr, "corex: hook: missing event")
		return 1
	}
	event := args[0]
	log := openHookLog(event, getenv)
	kind := core.Kind("")
	replied := false
	reply := func(r app.Reply) {
		if replied {
			return
		}
		replied = true
		if text, err := app.Render(kind, event, r); err == nil {
			out.HookReply(s, text)
		}
	}
	defer func() {
		if r := recover(); r != nil {
			fmt.Fprintf(log, "panic: %v\n", r)
			if kind != "" {
				reply(app.Reply{})
			}
			code = 0
		}
	}()
	before := app.Diagnostics
	app.Diagnostics = log
	defer func() { app.Diagnostics = before }()
	budget, ok := install.Budget(event)
	if !ok {
		return hookFail(s, log, fmt.Errorf("unknown event %q", event))
	}
	fs := flag.NewFlagSet("hook", flag.ContinueOnError)
	fs.SetOutput(log)
	agent := fs.String("agent", "", "agent kind: claude, codex, agy, or pi")
	if err := fs.Parse(args[1:]); err != nil {
		return hookFail(s, log, err)
	}
	k, err := core.ParseKind(*agent)
	if err != nil {
		return hookFail(s, log, err)
	}
	kind = k
	in, err := app.ReadHookInput(stdin)
	if err != nil {
		reply(app.Reply{})
		return hookFail(s, log, err)
	}
	in.SummonToken = getenv(app.SummonEnv)
	in.Reservation = getenv(app.ReservationEnv)
	in.Consult = getenv(app.ConsultEnv)
	in.Launch = app.LaunchFromEnv(func(k string) (string, bool) { v := getenv(k); return v, v != "" })
	in.Revived = getenv(app.RevivedEnv) != ""
	loc, err := app.Here()
	if errors.Is(err, app.ErrNotInRex) {
		reply(app.Reply{})
		return 0 // outside Rex the adapter does nothing
	}
	if app.Ignored(event, kind, in) {
		reply(app.Reply{}) // no seat, so no prerequisite to tell it of
		return 0
	}
	// A SessionStart that fails for a missing prerequisite also tells the
	// agent (app.PrerequisiteNotice); every failure is logged.
	failed := func(err error) int {
		if notice := app.PrerequisiteNotice(err); notice != "" && event == app.EventSessionStart {
			fmt.Fprintf(log, "%v\n", err)
			reply(app.Reply{Notice: notice})
			return 0
		}
		reply(app.Reply{})
		return hookFail(s, log, err)
	}
	env, err := app.NewEnv(loc.Server)
	if err != nil {
		return failed(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), budget)
	defer cancel()
	if kind == core.Claude && in.AgentPID <= 0 {
		// The harness process, which is not the pane's foreground when Claude
		// Code's supervisor runs the session in the background.
		in.AgentPID, _ = strconv.Atoi(getenv("CLAUDE_PID"))
	}
	r, err := env.Hook(ctx, event, kind, loc, in)
	if err != nil {
		return failed(err)
	}
	reply(r)
	return 0
}

// hookLog appends timestamped lines to logs/hooks.log (logs.Append: capped
// and rotated), creating it on first use so a healthy hook touches no
// file. Hooks run with stderr discarded; this log is the only place their
// problems can be read.
type hookLog struct{ prefix string }

func openHookLog(event string, getenv func(string) string) *hookLog {
	return &hookLog{prefix: event + " block=" + getenv("REX_BLOCK")}
}

func (l *hookLog) Write(p []byte) (int, error) {
	paths, err := store.DefaultPaths()
	if err != nil {
		return 0, err
	}
	line := fmt.Sprintf("%s %s: %s", time.Now().Format(time.RFC3339), l.prefix, p)
	if err := logs.Append(filepath.Join(paths.Logs(), "hooks.log"), []byte(line)); err != nil {
		return 0, err
	}
	return len(p), nil
}

func hookFail(s out.Streams, log *hookLog, err error) int {
	fmt.Fprintf(log, "%v\n", err)
	fmt.Fprintf(s.Stderr, "corex: %v\n", err)
	return 1
}

// runInject is `inject <handle> <root> <payload>`, amq wake's injector:
// exactly three positional arguments, the third amq's notification payload,
// deliberately unused (it previews the sender's subject; see
// core.MailSentence). The Rex server and block are the handle's lease's, read
// when the doorbell fires. It reports on stderr with AMQ_INJECT_PROGRESS
// and exits 0 or 1.
func runInject(args []string, s out.Streams, getenv func(string) string) int {
	// amq wake kills the injector at the --inject-timeout it was started with:
	// the deadline starts with the process, and Inject reports within it.
	ctx, cancel := context.WithTimeout(context.Background(), app.InjectBudgetFrom(getenv))
	defer cancel()
	if len(args) != 3 {
		// The baseline's bytes: the progress line, then the usage line.
		out.InjectProgress(s, string(core.Failed), "", "")
		fmt.Fprintln(s.Stderr, "corex: inject: want <handle> <root> <payload>")
		return 1
	}
	handle, root := args[0], args[1]
	report := func(o core.Outcome) int {
		out.InjectProgress(s, string(o.Progress), o.Code, o.Note)
		return o.ExitCode()
	}
	h, err := core.ParseHandle(handle)
	if err != nil {
		return report(core.Outcome{Progress: core.Failed, Code: "usage", Note: err.Error()})
	}
	paths, err := store.PathsForRoot(root)
	if err != nil {
		return report(core.Outcome{Progress: core.Failed, Code: "usage", Note: err.Error()})
	}
	env, err := app.NewEnvAt("", paths)
	if err != nil {
		return report(core.Outcome{Progress: core.Deferred, Code: "environment", Note: err.Error()})
	}
	return report(env.Inject(ctx, app.InjectRequest{Handle: h, Root: root}))
}

// runInternal is the adapter's own plumbing: `watch <server> <session>`, a
// session's watcher its lead's hooks start, `hub-sweep <server> <dir>`, the
// ring sweep a personal agent's arrival in a Hub starts,
// `pane-title --agent <kind>`, a harness asking for its window title,
// `consult-exec <id> -- <argv>`, a consult's bootstrap, and
// `fence-exec <kind> <id> -- <argv>`, the execution-plane fence bootstrap.
func runInternal(args []string, s out.Streams, getenv func(string) string, stdin io.Reader) int {
	switch {
	case len(args) == 2 && args[0] == "supervise":
		return runSupervise(args[1], s)
	case len(args) == 3 && args[0] == "hub-sweep":
		return runHubSweep(args[1], args[2], s)
	case len(args) == 2 && args[0] == app.KeepVerb:
		return runProjectKeeper(args[1], s)
	case len(args) == 3 && args[0] == "pane-title" && args[1] == "--agent":
		out.PaneTitle(s, paneTitle(args[2], stdin))
		return 0
	case len(args) >= 4 && args[0] == "consult-exec" && args[2] == "--":
		return runConsultExec(args[1], args[3:], s)
	case len(args) >= 5 && args[0] == app.FenceVerb && args[3] == "--":
		return runFenceExec(args[1], args[2], args[4:], s)
	}
	fmt.Fprintf(s.Stderr, "corex: __internal: want `supervise <hub|->`, `hub-sweep <server> <dir>`, `%s <dir>`, `pane-title --agent K`, `consult-exec <id> -- CMD`, or `%s <kind> <id> -- CMD`\n", app.KeepVerb, app.FenceVerb)
	return 1
}

// runConsultExec is a consult's bootstrap: it binds this process to the
// launch receipt and executes the harness in place. It returns only when it
// could not, and then the tab shows why.
func runConsultExec(receipt string, argv []string, s out.Streams) int {
	paths, err := store.DefaultPaths()
	if err == nil {
		e := app.Env{Paths: paths, Store: store.Store{P: paths}, Now: time.Now}
		err = e.ConsultExec(context.Background(), receipt, argv)
	}
	fmt.Fprintf(s.Stderr, "corex: this consult did not start: %v\n", err)
	return 1
}

// runFenceExec is the execution-plane fence bootstrap: it records this
// process in the fence registry as the launch of kind and id, then executes
// the harness in place. It returns only when it could not, and then the
// pane shows why.
func runFenceExec(kind, id string, argv []string, s out.Streams) int {
	if err := (app.Env{}).FenceExec(kind, id, argv); err != nil {
		fmt.Fprintf(s.Stderr, "corex: this launch did not start: %v\n", err)
	}
	return 1
}

// runSupervise is the Hub-level supervisor. It ends when no open Epics or live
// led sessions remain for its Hub (or "-" for Hub-less sessions).
func runSupervise(hub string, s out.Streams) int {
	if hub == "" {
		out.WatchFailed(s, errors.New("__internal supervise: want <hub|->"))
		return 1
	}
	if hub == "-" {
		hub = ""
	}
	env, err := app.NewEnv("")
	if err != nil {
		out.WatchFailed(s, err)
		return 1
	}
	if err := env.RunSupervisor(context.Background(), hub); err != nil {
		out.WatchFailed(s, err)
		return 1
	}
	return 0
}

// runProjectKeeper opens the Coordinators the projects of the Hub dir owe
// (app.KeepProjects), and ends with the last of them.
func runProjectKeeper(dir string, s out.Streams) int {
	env, err := app.NewEnv("")
	if err == nil {
		err = env.KeepProjects(context.Background(), dir)
	}
	if err != nil {
		fmt.Fprintf(s.Stderr, "corex: __internal %s: %v\n", app.KeepVerb, err)
		return 1
	}
	return 0
}

// runHubSweep is the ring sweep of the Hub dir on server (app.HubSweep),
// bounded so a stuck amq cannot keep it running.
func runHubSweep(server, dir string, s out.Streams) int {
	hub := core.NewHubKey(server, dir)
	if server == "" || hub == "" {
		fmt.Fprintln(s.Stderr, "corex: __internal hub-sweep: want <server> <dir>")
		return 1
	}
	env, err := app.NewEnv(server)
	if err != nil {
		fmt.Fprintf(s.Stderr, "corex: hub-sweep: %v\n", err)
		return 1
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	if err := env.HubSweep(ctx, hub); err != nil {
		fmt.Fprintf(s.Stderr, "corex: hub-sweep %s: %v\n", hub, err)
		return 1
	}
	return 0
}

// paneTitle answers a harness that asks for its window title (Antigravity's
// "title" command, with its status JSON on stdin). It always prints a line
// and never fails: agy stops asking after repeated failures.
func paneTitle(agent string, stdin io.Reader) string {
	// Capture ingress time before stdin decode and identity/ancestry I/O so a
	// delayed idle callback cannot settle a newer turn opened meanwhile.
	observedAt := time.Now()
	var status struct {
		Cwd            string `json:"cwd"`
		AgentState     string `json:"agent_state"`
		ConversationID string `json:"conversation_id"`
	}
	_ = json.NewDecoder(io.LimitReader(stdin, 1<<20)).Decode(&status)
	kind, err := core.ParseKind(agent)
	if err != nil {
		return app.DirTitle(status.Cwd)
	}
	loc, err := app.Here()
	if err != nil {
		return app.DirTitle(status.Cwd)
	}
	paths, err := store.DefaultPaths()
	if err != nil {
		return app.DirTitle(status.Cwd)
	}
	env := app.Env{Paths: paths, Store: store.Store{P: paths}}
	return env.PaneTitle(loc, kind, app.PaneTitleInput{
		Cwd:            status.Cwd,
		AgentState:     status.AgentState,
		ConversationID: status.ConversationID,
		ObservedAt:     observedAt,
	})
}
