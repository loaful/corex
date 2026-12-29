package cli

import (
	"fmt"
	"slices"
	"strings"

	"github.com/loaful/corex/internal/fault"
	"github.com/loaful/corex/internal/out"
)

// Help is a help page, the same text for a person and an agent. What a program
// wants of a command, field by field, is `corex schema <command>`.
type Help struct {
	Command string `json:"command"`
	Text    string `json:"help"`
}

func (r *Registry) emitHelp(p out.Printer, h Help) int {
	if p.Mode == out.Human {
		p.Raw(h.Text)
		return 0
	}
	return p.Emit(out.Response{Data: h})
}

// Signature renders "agent retire <handle> [--force] [--dry-run]".
func (c *Command) Signature() string {
	parts := []string{"corex", c.Name()}
	for _, a := range c.Args {
		n := a.Name
		if a.Rest {
			n += "..."
		}
		if a.Required {
			parts = append(parts, "<"+n+">")
		} else {
			parts = append(parts, "["+n+"]")
		}
	}
	for _, f := range c.Flags {
		s := "--" + f.Name
		if f.Kind != KindBool {
			s += " " + strings.ToUpper(strings.ReplaceAll(f.Name, "-", "_"))
		}
		if !f.Required {
			s = "[" + s + "]"
		}
		parts = append(parts, s)
	}
	return strings.Join(parts, " ")
}

func (r *Registry) groupSummary(path []string) string {
	for _, g := range r.Groups {
		if slices.Equal(g.Path, path) {
			return g.Summary
		}
	}
	return ""
}

type helpRow struct {
	name    string
	summary string
}

func (r *Registry) childRows(prefix []string) []helpRow {
	var rows []helpRow
	seen := map[string]bool{}
	for _, c := range r.Commands {
		if len(c.Path) <= len(prefix) || !slices.Equal(c.Path[:len(prefix)], prefix) {
			continue
		}
		next := c.Path[len(prefix)]
		if len(c.Path) == len(prefix)+1 {
			rows = append(rows, helpRow{next + c.needs(), c.Summary})
			continue
		}
		if !seen[next] {
			seen[next] = true
			rows = append(rows, helpRow{next + " ...", r.groupSummary(append(slices.Clone(prefix), next))})
		}
	}
	return rows
}

// needs is what c takes at the least, as its row in a group's page shows it:
// " <session> --asked".
func (c *Command) needs() string {
	var b strings.Builder
	for _, a := range c.Args {
		if a.Required {
			b.WriteString(" <" + a.Name + ">")
		}
	}
	for _, f := range c.Flags {
		if f.Required {
			b.WriteString(" --" + f.Name)
		}
	}
	return b.String()
}

func writeHelpRows(b *strings.Builder, heading string, rows []helpRow) {
	width := 0
	for _, rw := range rows {
		width = max(width, len(rw.name))
	}
	fmt.Fprintf(b, "%s:\n", heading)
	for _, rw := range rows {
		fmt.Fprintf(b, "  %-*s  %s\n", width, rw.name, rw.summary)
	}
}

// groupHelp lists what a group holds: the nouns at the root, a noun's
// verbs (and sub-nouns) below it.
func (r *Registry) groupHelp(group []string) Help {
	var b strings.Builder
	name := strings.Join(group, " ")
	if len(group) == 0 {
		b.WriteString("corex: AMQ messaging between coding agents in Rex terminals\n\n")
		b.WriteString("Usage: corex <noun> <verb> [ARGS] [--json | --text] [--help]\n\n")
	} else {
		fmt.Fprintf(&b, "corex %s: %s\n\nUsage: corex %s <verb> [ARGS] [--help]\n\n", name, r.groupSummary(group), name)
	}
	rows := r.childRows(group)
	label := "Verbs"
	if len(group) == 0 {
		label = "Commands"
	}
	writeHelpRows(&b, label, rows)
	if len(group) == 0 {
		b.WriteString("\nOff a terminal (or with --json) every command prints one v:2 JSON envelope line on stdout\n" +
			"and nothing on stderr: {ok, v, data, error, meta, warnings}. --text forces text.\n" +
			"--json, --text, and --help may stand before, between, or after a command's words.\n" +
			"`corex <noun>` lists a noun's verbs with what each needs, `corex <noun> <verb> --help`\n" +
			"has one whole, and `corex schema` is the same for programs (`corex schema errors`: the\n" +
			"error codes and exit statuses). `corex completion bash|zsh|fish` prints a shell script.\n")
	}
	return Help{Command: name, Text: b.String()}
}

// commandHelp is a command's page: signature, flags, guardrails, examples.
func (r *Registry) commandHelp(c *Command) Help {
	var b strings.Builder
	fmt.Fprintf(&b, "%s\n\n%s\n", c.Signature(), c.Summary)
	traits := []string{"tier " + string(c.Tier)}
	if c.Mutating {
		traits = append(traits, "mutating")
	} else {
		traits = append(traits, "read-only")
	}
	if c.Idempotent {
		traits = append(traits, "idempotent")
	}
	if c.DryRun {
		traits = append(traits, "--dry-run previews it")
	}
	if c.Guard != GuardNone {
		traits = append(traits, "guard "+string(c.Guard))
	}
	if len(c.Roles) > 0 {
		traits = append(traits, "for "+strings.Join(c.Roles, ", "))
	}
	fmt.Fprintf(&b, "(%s)\n", strings.Join(traits, "; "))
	if subRows := r.childRows(c.Path); len(subRows) > 0 {
		b.WriteByte('\n')
		writeHelpRows(&b, "Subcommands", subRows)
	}
	if len(c.Args) > 0 {
		b.WriteString("\nArguments:\n")
		for _, a := range c.Args {
			fmt.Fprintf(&b, "  <%s>  (%s) %s\n", a.Name, a.Kind, a.Help)
		}
	}
	const globalFlagCol = "--json | --text"
	flagWidth := len(globalFlagCol)
	for _, f := range c.Flags {
		flagWidth = max(flagWidth, len("--"+f.Name))
	}
	b.WriteString("\nFlags:\n")
	for _, f := range c.Flags {
		var meta []string
		if f.Required {
			meta = append(meta, "(required)")
		}
		if len(f.Aliases) > 0 {
			prefixed := make([]string, len(f.Aliases))
			for i, a := range f.Aliases {
				prefixed[i] = "--" + a
			}
			meta = append(meta, "(alias: "+strings.Join(prefixed, ", ")+")")
		}
		if f.Default != "" {
			meta = append(meta, "(default "+f.Default+")")
		}
		suffix := ""
		if len(meta) > 0 {
			suffix = " " + strings.Join(meta, " ")
		}
		kind := string(f.Kind)
		if f.Kind == KindEnum {
			kind = strings.Join(f.Enum, "|")
		}
		fmt.Fprintf(&b, "  %-*s  (%s) %s%s\n", flagWidth, "--"+f.Name, kind, f.Help, suffix)
	}
	fmt.Fprintf(&b, "  %-*s  output mode (default: text on a terminal, JSON otherwise)\n", flagWidth, globalFlagCol)
	if len(c.Guardrails) > 0 {
		b.WriteString("\nGuardrails:\n")
		for _, g := range c.Guardrails {
			fmt.Fprintf(&b, "  - %s\n", g)
		}
	}
	fmt.Fprintf(&b, "\nResult: %s\n\nExamples:\n", c.Result)
	for _, e := range c.Examples {
		fmt.Fprintf(&b, "  %s\n", e)
	}
	return Help{Command: c.Name(), Text: b.String()}
}

// CommandInfo is a command as `schema` describes it.
type CommandInfo struct {
	Name          string   `json:"name"`
	Summary       string   `json:"summary"`
	Args          []Arg    `json:"args"`
	Flags         []Flag   `json:"flags"`
	Tier          Tier     `json:"tier"`
	Mutating      bool     `json:"mutating"`
	Idempotent    bool     `json:"idempotent"`
	DryRun        bool     `json:"supports_dry_run"`
	Audience      Audience `json:"audience"`
	Roles         []string `json:"roles"`
	Guard         Guard    `json:"guard,omitempty"`
	Input         bool     `json:"input"`
	List          bool     `json:"list"`
	DefaultLimit  int      `json:"default_limit,omitempty"`
	MaxLimit      int      `json:"max_limit,omitempty"`
	DefaultFields []string `json:"default_fields,omitempty"`
	Document      bool     `json:"document"`
	Stream        bool     `json:"stream"`
	Examples      []string `json:"examples"`
	Guardrails    []string `json:"guardrails"`
	Result        string   `json:"result"`
}

// Info is c's schema entry.
func (c *Command) Info() CommandInfo {
	nonNil := func(s []string) []string {
		if s == nil {
			return []string{}
		}
		return s
	}
	args, flags := c.Args, c.Flags
	if args == nil {
		args = []Arg{}
	}
	if flags == nil {
		flags = []Flag{}
	}
	return CommandInfo{
		Name: c.Name(), Summary: c.Summary, Args: args, Flags: flags, Tier: c.Tier, Mutating: c.Mutating,
		Idempotent: c.Idempotent, DryRun: c.DryRun, Audience: c.Audience, Roles: nonNil(c.Roles), Guard: c.Guard,
		Input: c.Input, List: c.List, DefaultLimit: c.DefaultLimit, MaxLimit: c.MaxLimit, DefaultFields: c.DefaultFields,
		Document: c.Doc, Stream: c.Stream, Examples: nonNil(c.Examples), Guardrails: nonNil(c.Guardrails), Result: c.Result,
	}
}

// SchemaIndex is what there is to describe: the output contract and each group
// with its verbs. Group and Schema have the commands themselves.
type SchemaIndex struct {
	Envelope Contract    `json:"envelope"`
	Groups   []GroupInfo `json:"groups"`
	Commands []string    `json:"commands"`
	More     string      `json:"more"`
}

// SchemaIndex lists the groups, and the commands that stand in none.
func (r *Registry) SchemaIndex() SchemaIndex {
	s := r.Schema()
	x := SchemaIndex{Envelope: s.Envelope, Groups: s.Groups,
		More: "corex schema <group> or <command> describes it, corex schema errors the error codes, corex schema --all everything"}
	for i := range x.Groups {
		x.Groups[i].Verbs = r.subcommandNames(strings.Fields(x.Groups[i].Name))
	}
	for _, c := range r.Commands {
		if len(c.Path) == 1 {
			x.Commands = append(x.Commands, c.Name())
		}
	}
	return x
}

// SchemaGroup is one group and every command below it.
type SchemaGroup struct {
	GroupInfo
	Commands []CommandInfo `json:"commands"`
}

// SchemaGroup describes the group words name; false when they name none.
func (r *Registry) SchemaGroup(words []string) (SchemaGroup, bool) {
	if len(words) == 0 || !r.isGroup(words) {
		return SchemaGroup{}, false
	}
	g := SchemaGroup{GroupInfo: GroupInfo{Name: strings.Join(words, " "), Summary: r.groupSummary(words), Verbs: r.subcommandNames(words)}}
	for _, c := range r.Commands {
		if len(c.Path) >= len(words) && slices.Equal(c.Path[:len(words)], words) {
			g.Commands = append(g.Commands, c.Info())
		}
	}
	return g, true
}

// Schema is the whole command set and the output contract.
type Schema struct {
	Envelope Contract      `json:"envelope"`
	Groups   []GroupInfo   `json:"groups"`
	Commands []CommandInfo `json:"commands"`
	Errors   []fault.Info  `json:"errors"`
}

// GroupInfo is a noun as `schema` describes it.
type GroupInfo struct {
	Name    string   `json:"name"`
	Summary string   `json:"summary"`
	Verbs   []string `json:"verbs,omitempty"`
}

// Contract states where results and errors go.
type Contract struct {
	Version  int    `json:"v"`
	Success  string `json:"success"`
	Failure  string `json:"failure"`
	List     string `json:"list"`
	Partial  string `json:"partial"`
	Streams  string `json:"streams"`
	Modes    string `json:"modes"`
	TraceEnv string `json:"trace_env"`
}

// Schema describes every command.
func (r *Registry) Schema() Schema {
	s := Schema{
		Envelope: Contract{
			Version:  out.Version,
			Success:  `{"ok":true,"v":2,"data":{...},"meta":{"verb":"...","trace_id":"..."},"warnings":[]}`,
			Failure:  `{"ok":false,"v":2,"data":null,"error":{"code","message","retryable","hint","next_action","details"},"meta":{...},"warnings":[]}`,
			List:     `data is {"items":[...],"total":N,"truncated":bool,"next_cursor":"..."}; an empty list exits 0`,
			Partial:  `exit 7: ok:false and data holds what took effect; read data before ok`,
			Streams:  `machine mode: one JSON line on stdout, nothing on stderr, failures and panics included; stream commands print schema:1 NDJSON frames once connected`,
			Modes:    `machine off a terminal or with --json; text on a terminal or with --text`,
			TraceEnv: `meta.trace_id is COREX_TRACE_ID, else AGENT_TRACE_ID`,
		},
		Errors: fault.Table(),
	}
	for _, g := range r.Groups {
		s.Groups = append(s.Groups, GroupInfo{Name: strings.Join(g.Path, " "), Summary: g.Summary})
	}
	for _, c := range r.Commands {
		s.Commands = append(s.Commands, c.Info())
	}
	return s
}
