package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/loaful/corex/internal/app"
	"github.com/loaful/corex/internal/cli"
	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/fault"
	"github.com/loaful/corex/internal/install"
	"github.com/loaful/corex/internal/out"
	"github.com/loaful/corex/internal/store"
	"github.com/loaful/corex/internal/trust"
)

// installResult is what install setup, status, and remove return.
type installResult struct {
	Binary     string         `json:"binary"`
	DryRun     bool           `json:"dry_run"`
	Items      []install.Item `json:"items"`
	CodexHooks []codexHooks   `json:"codex_hooks,omitempty"`
	// Checks are install status's runtime checks (rex, amq, the state
	// directory's stamp, the folder-trust book) and its configuration check
	// (config.toml and the routing.toml in effect for the working directory).
	Checks []runtimeCheck `json:"checks,omitempty"`
	Notes  []string       `json:"notes"`
	verb   string
}

func installSetup(c *cli.Ctx, in cli.Input) (cli.Result, error) { return runInstall(c, in, "setup") }

func installStatus(c *cli.Ctx, in cli.Input) (cli.Result, error) { return runInstall(c, in, "status") }

func installRemove(c *cli.Ctx, in cli.Input) (cli.Result, error) { return runInstall(c, in, "remove") }

func runInstall(c *cli.Ctx, in cli.Input, verb string) (cli.Result, error) {
	var only []core.Kind
	for _, k := range in.All("agent") {
		kind, err := core.ParseKind(k)
		if err != nil {
			return cli.Result{}, cli.Usage(c.Cmd, "%v", err)
		}
		only = append(only, kind)
	}
	self, err := selfPath()
	if err != nil {
		return cli.Result{}, err
	}
	agents, err := install.Agents(only)
	if err != nil {
		return cli.Result{}, err
	}
	if len(only) == 0 {
		agents = foundOnly(agents)
	}
	opts := install.Options{SelfBin: self, DryRun: in.DryRun(), Force: in.Bool("force")}
	var items []install.Item
	switch verb {
	case "setup":
		if err := refuseUnmigratable(c); err != nil {
			return cli.Result{}, err
		}
		items, err = install.Setup(agents, opts)
	case "status":
		items, err = install.Status(agents, self)
	case "remove":
		items, err = install.Remove(agents, opts)
	}
	if err != nil {
		return cli.Result{}, err
	}
	res := installResult{Binary: self, DryRun: in.DryRun(), Items: items, Notes: []string{}, verb: verb}
	if res.Items == nil {
		res.Items = []install.Item{}
	}
	// Codex runs none of the adapter's hooks until the user approves them
	// in /hooks: status asks Codex which still wait (read-only).
	if verb == "status" {
		cwd, err := os.Getwd()
		if err != nil {
			return cli.Result{}, err
		}
		res.CodexHooks = codexHookApprovals(c.Context, agents, install.InstalledCodex(), cwd)
		for _, a := range res.CodexHooks {
			res.Notes = append(res.Notes, strings.TrimSpace(a.note()))
		}
		if hasLegacyStatusItem(items) {
			res.Notes = append(res.Notes, "Legacy rex-amq-adapter artifacts remain (marked above); run `corex install setup` to remove them so old and new hooks do not both fire.")
		}
	}
	if verb == "status" || verb == "setup" {
		paths, gate, err := adapterDirs(c)
		if err != nil {
			return cli.Result{}, err
		}
		if verb == "status" {
			res.Checks = runtimeChecks(c, systemProbes(), paths, gate)
			cwd, err := os.Getwd()
			if err != nil {
				return cli.Result{}, err
			}
			res.Checks = append(res.Checks, configCheck(c.Getenv, cwd))
			res.Notes = append(res.Notes, legacyDirNotes(c.Getenv, gate.Config)...)
		} else {
			res.Notes = append(res.Notes, setupState(c, paths, gate, in.DryRun(), install.HookDigests(agents, items), wakerSweep(c, paths))...)
		}
	}
	switch verb {
	case "setup":
		res.Notes = append(res.Notes, setupNotes(agents, items)...)
	case "remove":
		for _, it := range items {
			if it.Kind == "hook" && it.Change == "removed" && strings.Contains(it.Path, ".codex") {
				res.Notes = append(res.Notes, "Codex trusts hooks by their position: hooks that came after the removed entries may ask for approval again in /hooks.")
				break
			}
		}
	}
	return cli.Result{Data: res, Human: res.text}, nil
}

// refuseUnmigratable refuses install setup, before it writes anything (a
// hook, the skill, the trust book), over a state directory this binary
// cannot migrate: one a later corex stamped, whose hooks setup would
// downgrade, or one whose stamp does not decode.
func refuseUnmigratable(c *cli.Ctx) error {
	paths, _, err := adapterDirs(c)
	if err != nil {
		return err
	}
	st, err := paths.ReadStateStamp()
	switch {
	case err != nil:
		return err
	case st.Status == store.StampNewer:
		return fault.New(fault.FailedPrecondition, "the state directory %s holds version %d, which a later corex wrote (this one writes %d); setup changed nothing: run that corex or a later one", paths.Home, st.Version, st.Want).
			With("reason", "state_newer").With("state_version", st.Version).WithNext("run `corex install setup` from the corex that wrote the state, or a later one")
	case st.Status == store.StampOther:
		return fault.New(fault.FailedPrecondition, "%s does not decode as a state stamp; setup changed nothing", st.Path).
			With("reason", "state_stamp_undecodable").WithNext("restore " + st.Path + ", or remove it if the state under it is this version's, then run `corex install setup`")
	}
	return nil
}

// wakerSweep is install setup's sweep of the wakers under paths' AMQ root
// (app.Env.SweepWakers), nil when amq or rex cannot be found: with no amq
// there is no waker to sweep.
func wakerSweep(c *cli.Ctx, paths store.Paths) func(context.Context) (app.WakerSweep, error) {
	env, err := app.NewEnvAt(c.Getenv("REX_SERVER"), paths)
	if err != nil {
		return nil
	}
	return env.SweepWakers
}

// text prints r for a person. Every row holds paths, notes, and probe
// summaries the adapter did not write (a state directory's name, a
// binary's version line), so the whole text passes through out.Visible.
func (r installResult) text(w io.Writer) error {
	var b strings.Builder
	r.rows(&b)
	_, err := io.WriteString(w, out.Visible(b.String()))
	return err
}

func (r installResult) rows(w io.Writer) {
	if len(r.Items) == 0 {
		fmt.Fprintln(w, "No supported harnesses detected.")
	} else {
		home, _ := os.UserHomeDir()
		last := ""
		for _, it := range r.Items {
			if it.Agent != last {
				if last != "" {
					fmt.Fprintln(w)
				}
				fmt.Fprintln(w, it.Agent)
				last = it.Agent
			}
			col := it.State
			if r.verb != "status" {
				col = it.Change
			}
			linePath := strings.Replace(it.Path, home, "~", 1)
			if it.Note != "" && (it.State == "legacy" || strings.Contains(it.Note, "legacy")) {
				fmt.Fprintf(w, "  %-10s %-10s %s (%s)\n", it.Kind, col, linePath, it.Note)
			} else {
				fmt.Fprintf(w, "  %-10s %-10s %s\n", it.Kind, col, linePath)
			}
		}
	}
	if len(r.Checks) > 0 {
		fmt.Fprintln(w, "\nruntime")
		for _, c := range r.Checks {
			fmt.Fprintf(w, "  %-10s %-10s %s\n", c.Name, c.Status, c.Summary)
			if c.Fix != "" {
				fmt.Fprintf(w, "  %-10s %-10s fix: %s\n", "", "", c.Fix)
			}
		}
	}
	for _, n := range r.Notes {
		fmt.Fprintf(w, "\n%s\n", n)
	}
}

// adapterDirs are the state directory and the folder-trust gate over the
// config directory, as the hooks resolve them.
func adapterDirs(c *cli.Ctx) (store.Paths, trust.Gate, error) {
	paths, err := store.DefaultPaths()
	if err != nil {
		return store.Paths{}, trust.Gate{}, err
	}
	gate, err := trustGate(c)
	return paths, gate, err
}

// codexHooks is what Codex reports about the hooks a new session in Cwd
// would load: those the user has not approved, or why Codex could not be
// asked. File is the user's hooks.json, where corex installs its own.
type codexHooks struct {
	File string `json:"file"`
	Cwd  string `json:"cwd"`
	// Unapproved is null when Error is set: which hooks wait is unknown,
	// never none.
	Unapproved []install.CodexHookReview `json:"unapproved"`
	Error      string                    `json:"error,omitempty"`
}

func codexHookApprovals(ctx context.Context, agents []install.Agent, codex install.CodexHookProbe, cwd string) []codexHooks {
	var out []codexHooks
	for _, a := range agents {
		if a.Kind != core.Codex {
			continue
		}
		c := codexHooks{File: a.HookFile, Cwd: cwd}
		review, err := codex.NeedingReview(ctx, cwd)
		if err != nil {
			c.Error = err.Error()
		} else {
			c.Unapproved = append([]install.CodexHookReview{}, review...)
		}
		out = append(out, c)
	}
	return out
}

// note is the status line for c: approved, which hooks wait and what that
// does to Codex sessions and summons until the user approves them, or that
// corex could not tell.
func (c codexHooks) note() string {
	if c.Error != "" {
		return fmt.Sprintf("\nCodex hooks: unknown, corex could not ask Codex which hooks a session in %s would stop to review: %s.\nUntil it can, `epic open` and `agent summon --harness codex` fail to decide for Codex.\n", c.Cwd, c.Error)
	}
	if len(c.Unapproved) == 0 {
		return "\nCodex hooks: Codex reports every hook a session in " + c.Cwd + " loads as approved.\n"
	}
	var which []string
	for _, h := range c.Unapproved {
		line := "  " + h.Key + " (" + h.Status
		if h.Plugin != "" {
			line += ", plugin " + h.Plugin
		} else if h.Source != "" {
			line += ", " + h.Source
		}
		which = append(which, line+")")
	}
	return fmt.Sprintf("\nCodex hooks: %d hook(s) a Codex session in %s loads wait for your approval (unapproved_hooks):\n%s\nUntil you approve them with /hooks in a Codex session, every new Codex session stops on \"Hooks need review\", `epic open` and `agent summon --harness codex` refuse Codex, and `agent summon` without --harness starts a review role in another family.\n",
		len(c.Unapproved), c.Cwd, strings.Join(which, "\n"))
}

func foundOnly(agents []install.Agent) []install.Agent {
	var out []install.Agent
	for _, a := range agents {
		if a.Found {
			out = append(out, a)
		}
	}
	return out
}

// selfPath is the binary the hooks will run. A `go run` build lives in a
// temporary directory that disappears, so it is refused. A test names a
// binary of its own.
var selfPath = func() (string, error) {
	self, err := app.SelfPath()
	if err != nil {
		return "", err
	}
	if strings.Contains(self, string(filepath.Separator)+"go-build") {
		return "", errors.New("this is a temporary `go run` build; install the binary (go install ./cmd/corex) and run setup from it")
	}
	return self, nil
}

func hasLegacyStatusItem(items []install.Item) bool {
	for _, it := range items {
		if it.State == "legacy" || strings.Contains(it.Note, "legacy") {
			return true
		}
	}
	return false
}

// conflictWhat names what a conflicting item holds.
func conflictWhat(kind string) string {
	switch kind {
	case "title":
		return "a window title command"
	case "hook":
		return "a corex extension"
	}
	return "a corex skill"
}

func setupNotes(agents []install.Agent, items []install.Item) []string {
	var notes []string
	for _, it := range items {
		switch {
		case it.Change == "conflict" && it.Kind == "supervisor":
			notes = append(notes, fmt.Sprintf("%s: %s keeps the shared supervisor that runs sessions outside their pane (README, Recommended configuration) on: %s.", it.Agent, it.Path, it.Note))
		case it.Change == "conflict" && it.Kind == "tasks":
			notes = append(notes, fmt.Sprintf("%s: %s keeps native task-list tools (README, Recommended configuration) off: %s.", it.Agent, it.Path, it.Note))
		case it.Change == "conflict":
			notes = append(notes, fmt.Sprintf("%s: %s holds %s that setup did not install; it was left alone. Use --force to replace it.", it.Agent, it.Path, conflictWhat(it.Kind)))
		}
	}
	for _, a := range agents {
		if a.Kind == core.Codex {
			notes = append(notes, "Start Codex with --no-daemon in Rex so its hooks and tools inherit the pane's Rex environment. Codex asks before it runs a new or changed hook. Approve corex's hooks with /hooks in Codex; until then Codex skips them and the agent is not adopted.")
		}
	}
	return append(notes, "Start a new agent session in a Rex terminal to use it.")
}
