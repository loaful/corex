package main

import (
	"cmp"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"text/tabwriter"

	"github.com/loaful/corex/internal/cli"
	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/crew"
	"github.com/loaful/corex/internal/fault"
	"github.com/loaful/corex/internal/hub"
)

// configFile is one file corex's configuration is read from, as validated:
// config.toml, or a crews layer's routing.toml.
type configFile struct {
	File  string `json:"file"`
	Kind  string `json:"kind"`  // config or routing
	Layer string `json:"layer"` // user, project, or built-in
	// Status is ok, absent (nothing to read: the defaults apply), warn (it
	// reads, and Problems names what resolves to nothing), or invalid
	// (Error: every command that reads it fails).
	Status   string        `json:"status"`
	Error    string        `json:"error,omitempty"`
	Problems []hub.Problem `json:"problems,omitempty"`
}

// configFiles validates config.toml and every routing.toml an agent working
// in dir would read, as the commands that use them read them.
func configFiles(getenv func(string) string, dir string) ([]configFile, error) {
	path, err := hub.ConfigPath(getenv)
	if err != nil {
		return nil, err
	}
	cf := configFile{File: path, Kind: "config", Layer: "user", Status: "ok"}
	if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
		cf.Status = "absent"
	} else if _, problems, err := hub.Check(path); err != nil {
		cf.Status, cf.Error = "invalid", err.Error()
	} else if len(problems) > 0 {
		cf.Status, cf.Problems = "warn", problems
	}
	files := []configFile{cf}
	for _, layer := range crew.Load(dir) {
		rf := configFile{File: layer.RoutingPath(), Kind: "routing", Layer: layer.Name, Status: "ok"}
		routes, err := layer.Routes()
		switch {
		case err != nil:
			rf.Status, rf.Error = "invalid", err.Error()
		case routes == nil:
			rf.Status = "absent"
		}
		files = append(files, rf)
	}
	return files, nil
}

// configValidate checks config.toml and the routing.toml of every crews
// layer for dir, reading only. A file that does not read fails the command
// (exit 5, invalid_config) with every file's verdict in data.
func configValidate(c *cli.Ctx, in cli.Input) (cli.Result, error) {
	dir, err := crewDir(in)
	if err != nil {
		return cli.Result{}, err
	}
	files, err := configFiles(c.Getenv, dir)
	if err != nil {
		return cli.Result{}, err
	}
	var invalid []string
	for _, f := range files {
		if f.Status == "invalid" {
			invalid = append(invalid, f.Error)
		}
	}
	data := map[string]any{"ok": len(invalid) == 0, "cwd": dir, "files": files}
	res := cli.Result{Data: data, Human: func(w io.Writer) error { return configFilesText(w, files) }}
	if len(invalid) > 0 {
		return res, fault.New(fault.FailedPrecondition, "%d configuration file(s) do not read: %s", len(invalid), strings.Join(invalid, "; ")).With("reason", hub.ReasonInvalidConfig)
	}
	return res, nil
}

func configFilesText(w io.Writer, files []configFile) error {
	tw := tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "STATUS\tKIND\tLAYER\tFILE")
	for _, f := range files {
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\n", f.Status, f.Kind, f.Layer, f.File)
	}
	if err := tw.Flush(); err != nil {
		return err
	}
	for _, f := range files {
		if f.Error != "" {
			fmt.Fprintf(w, "\n%s: %s\n", f.File, f.Error)
		}
		for _, p := range f.Problems {
			fmt.Fprintf(w, "\n%s: %s: %s\n", f.File, p.Entry, p.Message)
		}
	}
	return nil
}

// configCheck is install status's check of the configuration: fail when a
// file does not read, warn when config.toml lists a Hub that resolves to
// nothing, else ok.
func configCheck(getenv func(string) string, dir string) runtimeCheck {
	c := runtimeCheck{Name: "config"}
	files, err := configFiles(getenv, dir)
	if err != nil {
		c.Status, c.Summary, c.Fix = "fail", err.Error(), "set HOME or XDG_CONFIG_HOME"
		return c
	}
	var bad, warn []string
	read := 0
	for _, f := range files {
		switch f.Status {
		case "invalid":
			bad = append(bad, f.Error)
		case "warn":
			for _, p := range f.Problems {
				warn = append(warn, f.File+": "+p.Entry+": "+p.Message)
			}
		}
		if f.Status != "absent" {
			read++
		}
	}
	switch {
	case len(bad) > 0:
		c.Status, c.Summary, c.Fix = "fail", strings.Join(bad, "; "), "fix the file, then run `corex config validate`; every command that reads it fails until then"
	case len(warn) > 0:
		c.Status, c.Summary, c.Fix = "warn", strings.Join(warn, "; "), "run `corex config validate` and fix or remove those entries"
	default:
		c.Status, c.Summary = "ok", fmt.Sprintf("config.toml and routing.toml: %d file(s) read for %s, every one valid", read, dir)
	}
	return c
}

// hubEntry is one hub_dirs entry of config.toml, as it resolves.
type hubEntry struct {
	Entry string `json:"entry"`
	Path  string `json:"path,omitempty"` // the canonical directory; "" when it names none
	OK    bool   `json:"ok"`
	Why   string `json:"why,omitempty"`
}

// routeView is one role's effective routing: the table that routes it, the
// layer and file it comes from, and each harness with its model and effort.
type routeView struct {
	Role      string        `json:"role"`
	Table     string        `json:"table"`
	Layer     string        `json:"layer"`
	File      string        `json:"file"`
	Harnesses []harnessView `json:"harnesses"`
	// Explicit are the harness tables outside the harness order: used only
	// when a launch names that harness (--harness).
	Explicit []harnessView `json:"explicit"`
}

type harnessView struct {
	Harness string `json:"harness"`
	Model   string `json:"model"`
	Effort  string `json:"effort"`
}

// invalidRouting is a routing.toml that does not read, as config show and
// config validate classify it: failed_precondition, invalid_config.
func invalidRouting(l crew.Layer, err error) error {
	return fault.New(fault.FailedPrecondition, "%v", err).With("reason", hub.ReasonInvalidConfig).With("file", l.RoutingPath()).WithNext("corex config validate")
}

// routeOf is role's effective routing in lib.
func routeOf(lib crew.Library, role string) (routeView, error) {
	r, err := lib.Routing(role)
	if err != nil {
		return routeView{}, err
	}
	v := routeView{Role: role, Table: r.Role, Layer: r.Layer, File: r.Path, Harnesses: []harnessView{}, Explicit: []harnessView{}}
	if v.File == "" {
		v.File = "built-in " + crew.RoutingFile
	}
	for _, k := range r.Harnesses {
		l := r.Launch(k)
		v.Harnesses = append(v.Harnesses, harnessView{Harness: string(k), Model: l.Model, Effort: l.Effort})
	}
	for _, k := range []core.Kind{core.Claude, core.Codex, core.Agy, core.Pi} {
		if l, ok := r.Launches[k]; ok && !slices.Contains(r.Harnesses, k) {
			v.Explicit = append(v.Explicit, harnessView{Harness: string(k), Model: l.Model, Effort: l.Effort})
		}
	}
	return v, nil
}

// knownRoles is every role lib can name: those with a prompt, those a crew
// declares, and those with a routing table of their own, sorted, then
// AnyRole for any other.
func knownRoles(lib crew.Library) ([]string, error) {
	entries, err := lib.List()
	if err != nil {
		return nil, err
	}
	var roles []string
	add := func(r string) {
		if r != "" && r != crew.AnyRole && !slices.Contains(roles, r) {
			roles = append(roles, r)
		}
	}
	for _, e := range entries {
		for _, r := range e.Roles {
			add(r)
		}
		add(e.Lead)
		for _, m := range e.Members {
			add(m)
		}
	}
	routed, err := lib.RoutedRoles()
	if err != nil {
		return nil, err
	}
	for _, r := range routed {
		add(r)
	}
	slices.Sort(roles)
	return append(roles, crew.AnyRole), nil
}

// configShow is the configuration in effect for dir, reading only:
// config.toml's Hub directories as they resolve, the crews layers, and the
// merged routing of every known role.
func configShow(c *cli.Ctx, in cli.Input) (cli.Result, error) {
	dir, err := crewDir(in)
	if err != nil {
		return cli.Result{}, err
	}
	path, err := hub.ConfigPath(c.Getenv)
	if err != nil {
		return cli.Result{}, err
	}
	cfg, problems, err := hub.Check(path)
	if err != nil {
		return cli.Result{}, err
	}
	_, statErr := os.Stat(path)
	entries := []hubEntry{}
	for i, d := range cfg.HubDirs {
		e := hubEntry{Entry: d}
		if p, err := hub.Canonical(d); err == nil {
			e.Path, e.OK = p, true
		}
		for _, p := range problems {
			if p.Entry == hub.EntryName(i, d) {
				e.Why = p.Message
			}
		}
		entries = append(entries, e)
	}
	dirs, err := hub.Dirs(c.Getenv)
	if err != nil {
		return cli.Result{}, err
	}
	if dirs == nil {
		dirs = []hub.Dir{}
	}
	lib := crew.Load(dir)
	layers := []map[string]any{}
	for _, l := range lib {
		routes, err := l.Routes()
		if err != nil {
			return cli.Result{}, invalidRouting(l, err)
		}
		layers = append(layers, map[string]any{"layer": l.Name, "dir": l.Dir, "routing": l.RoutingPath(), "has_routing": routes != nil})
	}
	roles, err := knownRoles(lib)
	if err != nil {
		return cli.Result{}, err
	}
	routing := []routeView{}
	for _, r := range roles {
		v, err := routeOf(lib, r)
		if err != nil {
			return cli.Result{}, err
		}
		routing = append(routing, v)
	}
	data := map[string]any{
		"cwd":     dir,
		"config":  map[string]any{"file": path, "exists": statErr == nil, "hub_dirs": entries},
		"hub":     dirs,
		"layers":  layers,
		"routing": routing,
	}
	return cli.Result{Data: data, Human: func(w io.Writer) error { return configShowText(w, path, statErr == nil, entries, dirs, routing) }}, nil
}

func configShowText(w io.Writer, path string, exists bool, entries []hubEntry, dirs []hub.Dir, routing []routeView) error {
	state := ""
	if !exists {
		state = " (absent)"
	}
	fmt.Fprintf(w, "config %s%s\n", path, state)
	for _, e := range entries {
		switch {
		case e.OK && e.Why != "":
			fmt.Fprintf(w, "  hub_dirs %s -> %s (%s)\n", e.Entry, e.Path, e.Why)
		case e.OK:
			fmt.Fprintf(w, "  hub_dirs %s -> %s\n", e.Entry, e.Path)
		default:
			fmt.Fprintf(w, "  hub_dirs %s: %s\n", e.Entry, e.Why)
		}
	}
	fmt.Fprintln(w, "\nHub directories in effect:")
	if len(dirs) == 0 {
		fmt.Fprintln(w, "  none")
	}
	for _, d := range dirs {
		fmt.Fprintf(w, "  %s (%s)\n", d.Path, d.Source)
	}
	fmt.Fprintln(w, "\nRouting:")
	tw := tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "ROLE\tHARNESS\tMODEL\tEFFORT\tFROM")
	for _, r := range routing {
		from := r.File
		if r.Layer != "built-in" {
			from = r.Layer + " " + r.File
		}
		if r.Table != r.Role {
			from = fmt.Sprintf("[role.%q] %s", r.Table, from)
		}
		for i, h := range append(slices.Clone(r.Harnesses), r.Explicit...) {
			role, harness := r.Role, h.Harness
			if i > 0 {
				role, from = "", ""
			}
			if i >= len(r.Harnesses) {
				harness += " (--harness only)"
			}
			fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\n", role, harness, cmp.Or(h.Model, "(default)"), cmp.Or(h.Effort, "(default)"), from)
		}
	}
	return tw.Flush()
}
