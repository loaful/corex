package main

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/loaful/corex/internal/amq"
	"github.com/loaful/corex/internal/app"
	"github.com/loaful/corex/internal/cli"
	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/install"
	"github.com/loaful/corex/internal/store"
	"github.com/loaful/corex/internal/trust"
)

// legacyDir is a leftover pre-rename rex-amq-adapter config or state directory.
type legacyDir struct {
	Kind string `json:"kind"`
	Path string `json:"path"`
}

// installResult is what install setup, status, and remove return.
type installResult struct {
	Binary       string                    `json:"binary"`
	DryRun       bool                      `json:"dry_run"`
	Items        []install.Item            `json:"items"`
	CodexHooks   []codexHooks              `json:"codex_hooks,omitempty"`
	StateVersion *store.StateVersionStatus `json:"state_version,omitempty"`
	LegacyDirs   []legacyDir               `json:"legacy_dirs,omitempty"`
	Notes        []string                  `json:"notes"`
	verb         string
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
	// in /hooks: status reports which still wait (read-only).
	if verb == "status" {
		if res.CodexHooks, err = codexHookApprovals(agents); err != nil {
			return cli.Result{}, err
		}
		for _, a := range res.CodexHooks {
			res.Notes = append(res.Notes, strings.TrimSpace(a.note()))
		}
		if hasLegacyStatusItem(items) {
			res.Notes = append(res.Notes, "Legacy rex-amq-adapter artifacts remain (marked above); run `corex install setup` to remove them so old and new hooks do not both fire.")
		}
		paths, perr := statePaths(c)
		if perr != nil {
			return cli.Result{}, perr
		}
		sv, serr := paths.CheckStateVersion()
		if serr != nil {
			return cli.Result{}, serr
		}
		res.StateVersion = &sv
		home := userHome(c)
		configDir, _ := core.ConfigDir(home, c.Getenv)
		switch sv.Status {
		case "missing":
			res.Notes = append(res.Notes, fmt.Sprintf("Runtime state in %s has no schema version marker (%s is missing; expected version %d). Run `corex install reset --dry-run` to preview, then `corex install reset` to retire active wakers and clear disposable state (config and folder trust in %s are preserved).", paths.Home, sv.Path, sv.Expected, configDir))
		case "mismatch":
			res.Notes = append(res.Notes, fmt.Sprintf("Runtime state in %s has incompatible schema version %d (expected %d in %s). Run `corex install reset --dry-run` to preview, then `corex install reset` to retire active wakers and clear disposable state (config and folder trust in %s are preserved).", paths.Home, sv.Found, sv.Expected, sv.Path, configDir))
		}
		legacyDirs := legacyRexDirs(c)
		if len(legacyDirs) > 0 {
			res.LegacyDirs = legacyDirs
			for _, d := range legacyDirs {
				switch d.Kind {
				case "config":
					res.Notes = append(res.Notes, fmt.Sprintf("Legacy rex-amq-adapter config directory found at %s: move config.toml (hub_dirs) and crews/routing.toml into %s if needed, then remove %s.", d.Path, configDir, d.Path))
				case "state":
					res.Notes = append(res.Notes, fmt.Sprintf("Legacy rex-amq-adapter state directory found at %s: stop any old amq wake processes pointing at it, then remove it (`rm -rf %s`).", d.Path, d.Path))
				}
			}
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

func (r installResult) text(w io.Writer) error {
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
		which = append(which, "  "+h.Key+" ("+h.Status+")")
	}
	return fmt.Sprintf("\nCodex hooks: %d hook(s) in %s wait for your approval (unapproved_hooks):\n%s\nUntil you approve them with /hooks in a Codex session, every new Codex session stops on \"Hooks need review\", `epic open` and `agent summon --harness codex` refuse Codex, and `agent summon` without --harness starts a review role in another family.\n",
		len(c.Unapproved), c.File, strings.Join(which, "\n"))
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
	return append(notes, "Start a new agent session in a Rex terminal to use it.")
}

func userHome(c *cli.Ctx) string {
	if h := c.Getenv("HOME"); h != "" {
		return h
	}
	h, _ := os.UserHomeDir()
	return h
}

func statePaths(c *cli.Ctx) (store.Paths, error) {
	if h := c.Getenv("COREX_HOME"); h != "" {
		return store.Paths{Home: h}, nil
	}
	if home := c.Getenv("HOME"); home != "" {
		return store.Paths{Home: filepath.Join(home, ".local", "state", "corex")}, nil
	}
	return store.DefaultPaths()
}

func legacyRexDirs(c *cli.Ctx) []legacyDir {
	home := userHome(c)
	xdgConfig := c.Getenv("XDG_CONFIG_HOME")
	if xdgConfig == "" && home != "" {
		xdgConfig = filepath.Join(home, ".config")
	}
	var out []legacyDir
	if xdgConfig != "" {
		p := filepath.Join(xdgConfig, "rex-amq-adapter")
		if info, err := os.Stat(p); err == nil && info.IsDir() {
			out = append(out, legacyDir{Kind: "config", Path: p})
		}
	}
	if home != "" {
		p := filepath.Join(home, ".local", "state", "rex-amq-adapter")
		if info, err := os.Stat(p); err == nil && info.IsDir() {
			out = append(out, legacyDir{Kind: "state", Path: p})
		}
	}
	return out
}

type resetWaker struct {
	Handle string `json:"handle"`
	Action string `json:"action"`
	Status string `json:"status,omitempty"`
	Live   bool   `json:"live,omitempty"`
	PID    int    `json:"pid,omitempty"`
}

type installResetResult struct {
	StateDir      string       `json:"state_dir"`
	ConfigDir     string       `json:"config_dir,omitempty"`
	DryRun        bool         `json:"dry_run"`
	MigratedTrust bool         `json:"migrated_trust,omitempty"`
	Wakers        []resetWaker `json:"wakers"`
	Removed       []string     `json:"removed"`
	StateVersion  int          `json:"state_version"`
	Warnings      []string     `json:"warnings"`
	Notes         []string     `json:"notes"`
}

func (r installResetResult) text(w io.Writer) error {
	header := "reset"
	if r.DryRun {
		header = "reset (dry-run)"
	}
	fmt.Fprintf(w, "%s: %s\n", header, r.StateDir)
	if len(r.Wakers) == 0 {
		fmt.Fprintln(w, "  wakers: none")
	} else {
		fmt.Fprintln(w, "  wakers:")
		for _, wk := range r.Wakers {
			if wk.PID > 0 {
				fmt.Fprintf(w, "    %-14s %s (status=%s pid=%d)\n", wk.Handle, wk.Action, wk.Status, wk.PID)
			} else if wk.Status != "" {
				fmt.Fprintf(w, "    %-14s %s (status=%s)\n", wk.Handle, wk.Action, wk.Status)
			} else {
				fmt.Fprintf(w, "    %-14s %s\n", wk.Handle, wk.Action)
			}
		}
	}
	if len(r.Removed) == 0 {
		fmt.Fprintln(w, "  state entries: none")
	} else {
		verb := "removed"
		if r.DryRun {
			verb = "would remove"
		}
		fmt.Fprintf(w, "  state entries (%s):\n", verb)
		for _, name := range r.Removed {
			fmt.Fprintf(w, "    %s\n", name)
		}
	}
	fmt.Fprintf(w, "  state schema version: %d\n", r.StateVersion)
	for _, warn := range r.Warnings {
		fmt.Fprintf(w, "\nwarning: %s\n", warn)
	}
	for _, n := range r.Notes {
		fmt.Fprintf(w, "\n%s\n", n)
	}
	return nil
}

func sameCleanPath(a, b string) bool {
	if a == "" || b == "" {
		return false
	}
	ca, cb := filepath.Clean(a), filepath.Clean(b)
	if ca == cb {
		return true
	}
	ra, ea := filepath.EvalSymlinks(ca)
	rb, eb := filepath.EvalSymlinks(cb)
	return ea == nil && eb == nil && ra == rb
}

func installReset(c *cli.Ctx, in cli.Input) (cli.Result, error) {
	paths, err := statePaths(c)
	if err != nil {
		return cli.Result{}, err
	}
	home := userHome(c)
	configDir, _ := core.ConfigDir(home, c.Getenv)
	cleanState := filepath.Clean(paths.Home)
	if cleanState == "" || cleanState == "." || cleanState == string(filepath.Separator) || sameCleanPath(cleanState, home) || sameCleanPath(cleanState, configDir) {
		return cli.Result{}, fmt.Errorf("refusing to reset unsafe state directory %q", paths.Home)
	}
	dryRun := in.DryRun()
	gate := trust.Gate{Config: configDir, State: paths.Home}
	needsTrustMigration := gate.NeedsMigration()

	handles, err := amqHandles(paths.Root())
	if err != nil {
		return cli.Result{}, err
	}

	res := installResetResult{
		StateDir:     paths.Home,
		ConfigDir:    configDir,
		DryRun:       dryRun,
		Wakers:       []resetWaker{},
		Removed:      []string{},
		StateVersion: store.StateSchemaVersion,
		Warnings:     []string{},
		Notes:        []string{},
	}

	if len(handles) > 0 {
		amqBin, err := amq.ResolveBin()
		if err != nil {
			return cli.Result{}, err
		}
		ctx, cancel := within(c, 30*time.Second)
		defer cancel()
		if dryRun {
			for _, h := range handles {
				st, err := amq.WakeCheck(ctx, amqBin, paths.Root(), h)
				if err != nil {
					return cli.Result{}, fmt.Errorf("check waker for %s: %w", h, err)
				}
				if st.Status != "missing" {
					res.Wakers = append(res.Wakers, resetWaker{
						Handle: h,
						Action: "would_retire",
						Status: st.Status,
						Live:   st.Live,
						PID:    st.PID,
					})
				}
			}
		} else {
			q := amq.CLI{Bin: amqBin}
			for _, h := range handles {
				retired, err := q.RetireHandle(ctx, paths.Root(), h)
				if err != nil {
					return cli.Result{}, fmt.Errorf("retire waker for %s: %w", h, err)
				}
				if retired {
					res.Wakers = append(res.Wakers, resetWaker{
						Handle: h,
						Action: "retired",
					})
				}
			}
		}
	}

	entries, err := os.ReadDir(paths.Home)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return cli.Result{}, err
	}
	for _, en := range entries {
		res.Removed = append(res.Removed, en.Name())
	}
	sort.Strings(res.Removed)

	if dryRun {
		res.Warnings = append(res.Warnings, "Unread mail in amq-root is removed with disposable runtime state.")
		if needsTrustMigration {
			res.Notes = append(res.Notes, fmt.Sprintf("Legacy trust.json in %s will be migrated to %s before clearing runtime state.", paths.Home, filepath.Join(configDir, "trust.json")))
		}
		if configDir != "" {
			res.Notes = append(res.Notes, fmt.Sprintf("Persistent config and folder trust in %s will be preserved.", configDir))
		}
		return cli.Result{Data: res, Human: res.text}, nil
	}

	if needsTrustMigration {
		migrated, err := gate.MigrateBook()
		if err != nil {
			return cli.Result{}, fmt.Errorf("migrate trust.json before reset: %w", err)
		}
		res.MigratedTrust = migrated
	}

	for _, name := range res.Removed {
		if err := os.RemoveAll(filepath.Join(paths.Home, name)); err != nil {
			return cli.Result{}, err
		}
	}
	if err := paths.WriteStateVersion(); err != nil {
		return cli.Result{}, err
	}
	if configDir != "" {
		res.Notes = append(res.Notes, fmt.Sprintf("Persistent config and folder trust in %s were preserved.", configDir))
	}
	return cli.Result{Data: res, Human: res.text}, nil
}

func amqHandles(root string) ([]string, error) {
	entries, err := os.ReadDir(filepath.Join(root, "agents"))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var handles []string
	for _, en := range entries {
		if en.IsDir() {
			handles = append(handles, en.Name())
		}
	}
	sort.Strings(handles)
	return handles, nil
}
