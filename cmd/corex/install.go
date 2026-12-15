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
	"github.com/loaful/corex/internal/install"
)

// installResult is what install setup, status, and remove return.
type installResult struct {
	Binary     string           `json:"binary"`
	DryRun     bool             `json:"dry_run"`
	Items      []install.Item   `json:"items"`
	CodexHooks []codexHooks     `json:"codex_hooks,omitempty"`
	Checks     []preflightCheck `json:"checks,omitempty"`
	Notes      []string         `json:"notes"`
	verb       string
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
	// in /hooks: both setup and status report which still wait (read-only)
	// alongside shared runtime preflight checks.
	if verb == "status" || verb == "setup" {
		if res.CodexHooks, err = codexHookApprovals(agents); err != nil {
			return cli.Result{}, err
		}
		res.Checks = runPreflight(context.Background(), agents, res.CodexHooks, defaultPreflightProbes())
	}
	if verb == "status" {
		for _, a := range res.CodexHooks {
			res.Notes = append(res.Notes, strings.TrimSpace(a.note()))
		}
		if hasLegacyStatusItem(items) {
			res.Notes = append(res.Notes, "Legacy rex-amq-adapter artifacts remain (marked above); run `corex install setup` to remove them so old and new hooks do not both fire.")
		}
	}
	switch verb {
	case "setup":
		for _, a := range res.CodexHooks {
			if len(a.Unapproved) > 0 {
				res.Notes = append(res.Notes, strings.TrimSpace(a.note()))
			}
		}
		res.Notes = append(res.Notes, setupNotesFor(agents, items, in.DryRun())...)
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

func (r installResult) text(w io.Writer) error {
	if r.DryRun {
		fmt.Fprintln(w, "Dry run: no files were modified.")
		fmt.Fprintln(w)
	}
	home, _ := os.UserHomeDir()
	if len(r.Items) == 0 {
		fmt.Fprintln(w, "No supported agent harnesses detected (claude, codex, agy, pi). Install a harness or pass --agent <claude|codex|agy|pi> to target one explicitly.")
	}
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
		if it.Note != "" {
			fmt.Fprintf(w, "  %-10s %-10s %s (%s)\n", it.Kind, col, linePath, it.Note)
		} else {
			fmt.Fprintf(w, "  %-10s %-10s %s\n", it.Kind, col, linePath)
		}
	}
	if len(r.Checks) > 0 {
		fmt.Fprintln(w)
		fmt.Fprintln(w, "Preflight checks")
		for _, ch := range r.Checks {
			badge := "[" + ch.Status + "]"
			fmt.Fprintf(w, "  %-6s %-12s %s\n", badge, ch.Name, ch.Summary)
			if ch.Fix != "" {
				fmt.Fprintf(w, "         fix: %s\n", ch.Fix)
			}
		}
	}
	for _, n := range r.Notes {
		fmt.Fprintf(w, "\n%s\n", n)
	}
	return nil
}

// codexHooks is a Codex hooks file and the hooks in it the user has not
// approved.
type codexHooks struct {
	File       string                    `json:"file"`
	Unapproved []install.CodexHookReview `json:"unapproved"`
}

func codexHookApprovals(agents []install.Agent) ([]codexHooks, error) {
	var out []codexHooks
	for _, a := range agents {
		if a.Kind != core.Codex {
			continue
		}
		review, err := a.CodexHookReview()
		if err != nil {
			return nil, fmt.Errorf("codex hook approvals: %w", err)
		}
		out = append(out, codexHooks{File: a.HookFile, Unapproved: append([]install.CodexHookReview{}, review...)})
	}
	return out, nil
}

// note is the status line for c: approved, or which hooks wait and what
// that does to Codex sessions and summons until the user approves them.
func (c codexHooks) note() string {
	if len(c.Unapproved) == 0 {
		return "\nCodex hooks: every hook in " + c.File + " is approved.\n"
	}
	var which []string
	for _, h := range c.Unapproved {
		which = append(which, "  "+formatCodexHookReview(h))
	}
	return fmt.Sprintf("\nCodex hooks: %d hook(s) in %s wait for your approval (unapproved_hooks):\n%s\nUntil you approve them with /hooks in a Codex session, every new Codex session stops on \"Hooks need review\", `epic open` and `agent summon --harness codex` refuse Codex, and `agent summon` without --harness starts a review role in another family.\n",
		len(c.Unapproved), c.File, strings.Join(which, "\n"))
}

// codexEventDisplayNames maps Codex's hooks.state snake_case event labels to
// their readable hooks.json event names.
var codexEventDisplayNames = map[string]string{
	"pre_tool_use":       "PreToolUse",
	"permission_request": "PermissionRequest",
	"post_tool_use":      "PostToolUse",
	"pre_compact":        "PreCompact",
	"post_compact":       "PostCompact",
	"pre_model_request":  "PreModelRequest",
	"post_model_request": "PostModelRequest",
	"session_start":      "SessionStart",
	"session_end":        "SessionEnd",
	"user_prompt_submit": "UserPromptSubmit",
	"subagent_start":     "SubagentStart",
	"subagent_stop":      "SubagentStop",
	"stop":               "Stop",
	"interrupt":          "Interrupt",
}

// formatCodexHookReview turns a Codex hooks.state key
// ("<file>:<event_label>:<group>:<hook>") into a human-readable event label
// with its approval status (for example "SessionStart (untrusted)").
func formatCodexHookReview(h install.CodexHookReview) string {
	label := h.Key
	parts := strings.Split(h.Key, ":")
	if len(parts) >= 4 {
		raw := parts[len(parts)-3]
		if pretty, ok := codexEventDisplayNames[raw]; ok {
			label = pretty
		} else if raw != "" {
			label = snakeToPascal(raw)
		}
	}
	return label + " (" + h.Status + ")"
}

func snakeToPascal(s string) string {
	var b strings.Builder
	for _, part := range strings.Split(s, "_") {
		if part == "" {
			continue
		}
		b.WriteString(strings.ToUpper(part[:1]))
		if len(part) > 1 {
			b.WriteString(part[1:])
		}
	}
	return b.String()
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
// temporary directory that disappears, so it is refused.
func selfPath() (string, error) {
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
	return setupNotesFor(agents, items, false)
}

func setupNotesFor(agents []install.Agent, items []install.Item, dryRun bool) []string {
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
			notes = append(notes, "Start Codex with --no-daemon in Rex so its hooks and tools inherit the pane's Rex environment. Codex asks before it runs a new or changed hook. Approve the adapter's hooks with /hooks in Codex; until then Codex skips them and the agent is not adopted.")
		}
	}
	if !dryRun && len(agents) > 0 && len(items) > 0 {
		notes = append(notes, "Start a new agent session in a Rex terminal to use it.")
	}
	return notes
}
