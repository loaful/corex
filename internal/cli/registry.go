package cli

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/fault"
	"github.com/loaful/corex/internal/out"
)

// Group is a noun (or a noun's sub-noun, "trust root") that holds commands.
type Group struct {
	Path    []string
	Summary string
}

// Registry holds every public command.
type Registry struct {
	Groups   []Group
	Commands []*Command
	// Renamed is each word an earlier version used for a group, a flag, an
	// --input key, or a --fields name, with its name now. An invocation that
	// uses one is refused with the command as it is written now (refuseRenamed).
	Renamed map[string]string
	// Moved is each command an earlier version took under other words or with
	// flags that are gone. An invocation of one runs nothing and is refused
	// with the whole command of today (refuseMoved).
	Moved []Moved
	// OperatorGate refuses a caller that is no Operator (GuardOperator) nor,
	// as self says, the Epic's own lead (GuardOperatorOrSelf) or live agent
	// (GuardOperatorOrMember); it returns a *fault.Error with code
	// guard_denied.
	OperatorGate func(getenv func(string) string, self core.SelfReads) error
	// UserGate refuses a caller that is not the user's bare shell (no agent
	// and no harness above it) to a command of tier TierUser: those are the
	// user's alone. It returns a *fault.Error with code guard_denied.
	UserGate func(getenv func(string) string) error
	// OnGuardDenied, when set, observes a guard_denied refusal from
	// OperatorGate and may adjust the returned fault's hint (preserving exit
	// code, error code, and details.reason).
	OnGuardDenied func(ctx context.Context, cmd *Command, in Input, getenv func(string) string, err *fault.Error) *fault.Error
	// Classify maps a command's error to its code; nil keeps fault errors
	// and makes every other error internal.
	Classify func(error) *fault.Error
	// Resolve turns a session or block reference that is not a full id (an
	// Epic's or a consult's name, a unique prefix of an id) into the full
	// id. It runs after the guard and --input, before the command, and
	// only for a value that is no full id, so a full id costs no I/O. nil
	// refuses every reference that is not a full id.
	Resolve func(c *Ctx, kind Kind, ref string) (string, error)
}

// Declared flags every command of a kind gets.
var (
	flagDryRun = Flag{Name: "dry-run", Value: Value{Kind: KindBool}, Help: "run every check and resolve the target, then report what would happen without writing, sending, or launching"}
	flagInput  = Flag{Name: "input", Value: Value{Kind: KindInput}, Help: "one JSON object of this command's args and flags: @FILE, - (stdin), or inline; unknown keys are refused"}
	flagFields = Flag{Name: "fields", Value: Value{Kind: KindFields}, Help: "comma-separated fields to keep in data (in each item of a list)"}
	flagCursor = Flag{Name: "cursor", Value: Value{Kind: KindCursor}, Help: "the next_cursor of the previous page; bound to the same scope and filters"}
)

// Finish adds the declared flags each command's marks imply and checks the
// declarations; a failure is a bug in the registry itself.
func (r *Registry) Finish() error {
	for _, m := range r.Moved {
		now := m.Now
		if now == nil {
			now = m.Path
		}
		cmd := r.Find(now...)
		if cmd == nil || m.Now != nil && r.Find(m.Path...) != nil {
			return fmt.Errorf("moved %q: it needs a command of today, and no command under its old words", strings.Join(m.Path, " "))
		}
		for name, f := range m.Flags {
			if m.Now == nil && cmd.flag(name) != nil || f.To != "" && cmd.flag(f.To) == nil || f.Beside != "" && cmd.flag(f.Beside) == nil || f.JSON && m.Object == nil || f.Why == "" && m.Now == nil {
				return fmt.Errorf("moved %q: flag --%s is taken today, or leads to none that is, or says no why", strings.Join(m.Path, " "), name)
			}
		}
	}
	groupSeen := map[string]bool{}
	for _, g := range r.Groups {
		if len(g.Path) == 0 {
			return fmt.Errorf("group has empty path")
		}
		name := strings.Join(g.Path, " ")
		if groupSeen[name] {
			return fmt.Errorf("duplicate group %q", name)
		}
		if strings.TrimSpace(g.Summary) == "" {
			return fmt.Errorf("group %q: empty summary", name)
		}
		groupSeen[name] = true
	}
	seen := map[string]bool{}
	for _, c := range r.Commands {
		if seen[c.Name()] {
			return fmt.Errorf("duplicate command %q", c.Name())
		}
		seen[c.Name()] = true
		c.renamed, c.moved = r.Renamed, nil
		for i := range r.Moved {
			if m := &r.Moved[i]; m.Now == nil && slices.Equal(m.Path, c.Path) {
				c.moved = m
			}
		}
		for i := 1; i < len(c.Path); i++ {
			prefix := strings.Join(c.Path[:i], " ")
			if !groupSeen[prefix] {
				return fmt.Errorf("%s: missing group declaration for %q", c.Name(), prefix)
			}
		}
		if c.Run == nil {
			return fmt.Errorf("%s: no Run", c.Name())
		}
		if c.Guard.selfReads() != core.NoSelfReads && (c.Tier != TierRead || c.Mutating) {
			return fmt.Errorf("%s: guard %s admits an Epic's own agents to read their Epic: a command that does more than read takes guard %s", c.Name(), c.Guard, GuardOperator)
		}
		if c.DryRun {
			c.Flags = append(c.Flags, flagDryRun)
		}
		if c.Input {
			c.Flags = append(c.Flags, flagInput)
		}
		if c.List {
			if c.DefaultLimit == 0 {
				c.DefaultLimit = 20
			}
			if c.MaxLimit == 0 {
				c.MaxLimit = 100
			}
			c.Flags = append(c.Flags,
				Flag{Name: "limit", Default: strconv.Itoa(c.DefaultLimit), Value: Value{Kind: KindInt, Min: 1, Max: c.MaxLimit}, Help: fmt.Sprintf("at most this many items (default %d, max %d)", c.DefaultLimit, c.MaxLimit)},
				flagCursor)
			c.Fields = true
		}
		if c.Fields {
			c.Flags = append(c.Flags, flagFields)
			if c.FieldModel != nil {
				c.allowedFields = declaredJSONFields(c.FieldModel)
			}
			if c.Mutating && len(c.allowedFields) == 0 {
				return fmt.Errorf("%s: a mutating command with --fields must declare FieldModel", c.Name())
			}
		}
		if len(c.HumanFields) > 0 {
			if !c.List {
				return fmt.Errorf("%s: only a list declares HumanFields", c.Name())
			}
			for _, f := range c.HumanFields {
				if len(c.allowedFields) > 0 && !c.allowedFields[f] {
					return fmt.Errorf("%s: HumanFields names %q, which its FieldModel lacks", c.Name(), f)
				}
			}
		}
		// A stream changes only what its peer asks for on it, later than any
		// preview.
		if c.Mutating && !c.DryRun && !c.Stream && c.Tier != TierUndoable {
			return fmt.Errorf("%s: a mutating command beyond undoable must declare --dry-run", c.Name())
		}
		for i, a := range c.Args {
			if a.Rest && i != len(c.Args)-1 {
				return fmt.Errorf("%s: rest arg %q must be last", c.Name(), a.Name)
			}
		}
		names := map[string]bool{}
		for _, f := range c.Flags {
			if f.Name == "" || names[f.Name] || isReservedFlag(f.Name) {
				return fmt.Errorf("%s: flag --%s is reserved or declared twice", c.Name(), f.Name)
			}
			names[f.Name] = true
			for _, alias := range f.Aliases {
				if alias == "" || names[alias] || isReservedFlag(alias) {
					return fmt.Errorf("%s: flag alias --%s is invalid, reserved, or declared twice", c.Name(), alias)
				}
				names[alias] = true
			}
		}
		if len(c.Examples) < 2 {
			return fmt.Errorf("%s: declare at least two examples", c.Name())
		}
	}
	return nil
}

func isReservedFlag(name string) bool { return name == "yes" || isGlobal("--"+name) }

// Find is the command that words name: the one whose path they are, or, when
// they end in "ls" and no path is theirs, the one that ends in "list" there.
// Every command that lists answers to both words; "list" is the one it goes by
// in help, the schema, and its output.
func (r *Registry) Find(words ...string) *Command {
	for _, c := range r.Commands {
		if slices.Equal(c.Path, words) {
			return c
		}
	}
	if n := len(words); n > 0 && words[n-1] == "ls" {
		return r.Find(append(slices.Clone(words[:n-1]), "list")...)
	}
	return nil
}

// isGroup reports whether words name a group of commands.
func (r *Registry) isGroup(words []string) bool {
	if len(words) == 0 {
		return true
	}
	for _, c := range r.Commands {
		if len(c.Path) > len(words) && slices.Equal(c.Path[:len(words)], words) {
			return true
		}
	}
	return false
}

// Globals are the flags every command takes, wherever they stand.
type Globals struct {
	JSON, Text, Help bool
}

// globalFlags are the words that set Globals. None takes a value, so one
// may stand before, between, or after a command's words: routing, parsing,
// and the completion scripts all step over them.
var globalFlags = []string{"--help", "-h", "--json", "--text"}

func isGlobal(word string) bool { return slices.Contains(globalFlags, word) }

// ScanGlobals finds --json, --text, and --help (or -h) where a flag
// stands, before "--": the value of a flag that takes one is that value,
// never a global (mail send --body --help sends "--help"). An old word reads as
// the one it is now, so its refusal comes in the output the caller asked for.
func (r *Registry) ScanGlobals(args []string) Globals {
	args = r.current(args)
	cmd := r.route(args).cmd
	var g Globals
	for i := 0; i < len(args); i++ {
		switch a := args[i]; {
		case a == "--":
			return g
		case a == "--json":
			g.JSON = true
		case a == "--text":
			g.Text = true
		case a == "--help" || a == "-h":
			g.Help = true
		case cmd != nil && strings.HasPrefix(a, "--") && !strings.Contains(a, "="):
			if f := cmd.flag(a[2:]); f != nil && f.Kind != KindBool {
				i++ // its value, whatever it looks like
			}
		}
	}
	return g
}

// route is what an invocation's leading words name, with the global flags
// among them stepped over: `corex --json epic --text list` leads with epic
// and list. Any other flag ends the leading words.
type route struct {
	words []string // the leading words
	cmd   *Command // the longest command they name; nil for none
	// rest is what follows: with a command, its arguments and flags (every
	// word after its last one); with none, what the leading words ended at.
	rest []string
}

func (r *Registry) route(args []string) route {
	var words []string
	var after []int // after[i] is where args go on past words[i]
	end := len(args)
	for i, a := range args {
		if isGlobal(a) {
			continue
		}
		if strings.HasPrefix(a, "-") {
			end = i
			break
		}
		words, after = append(words, a), append(after, i+1)
	}
	for n := len(words); n > 0; n-- {
		if c := r.Find(words[:n]...); c != nil {
			return route{words: words, cmd: c, rest: args[after[n-1]:]}
		}
	}
	return route{words: words, rest: args[end:]}
}

// Printer is the printer for args, before the command runs.
func (r *Registry) Printer(args []string, s out.Streams, getenv func(string) string) out.Printer {
	g := r.ScanGlobals(args)
	return out.Printer{Streams: s, Mode: out.SelectMode(g.JSON, g.Text, s.StdoutTTY), TraceID: out.TraceID(getenv)}
}

// Execute runs one invocation of a public command and returns its exit
// status. ctx carries the context, environment, stdin, and printer.
func (r *Registry) Execute(ctx *Ctx, args []string) int {
	p := ctx.Out
	g := r.ScanGlobals(args)
	if g.JSON && g.Text {
		return p.Fail(Usage(nil, "--json and --text pick opposite output modes: give one").WithHint("run `corex --help`"))
	}
	if v, ok := versionFlag(args); ok && r.Find("version") != nil {
		args = v
	}
	if err := r.refuseRenamed(args); err != nil {
		return p.Fail(err)
	}
	if err := r.refuseMoved(ctx, args); err != nil {
		return p.Fail(err)
	}
	to := r.route(args)
	cmd, rest := to.cmd, to.rest
	if cmd == nil {
		// The longest group the leading words name.
		k := len(to.words)
		for !r.isGroup(to.words[:k]) {
			k--
		}
		group := to.words[:k]
		p.Verb = strings.Join(group, " ")
		if g.Help {
			return r.emitHelp(p, r.groupHelp(group))
		}
		if len(to.words) > k {
			return p.Fail(r.unknownWord(group, to.words[k], slices.DeleteFunc(slices.Concat(to.words[k+1:], rest), isGlobal)))
		}
		if len(rest) > 0 {
			return p.Fail(r.unknownGroupFlag(group, rest[0]))
		}
		// Whoever types a bare noun (or nothing) wants its verbs.
		return r.emitHelp(p, r.groupHelp(group))
	}
	p.Verb = cmd.Name()
	ctx.Out, ctx.Cmd = p, cmd
	if ctx.Warn == nil {
		ctx.Warn = out.NewWarnings(p)
	}
	if g.Help {
		return r.emitHelp(p, r.commandHelp(cmd))
	}
	in, err := cmd.parse(rest)
	if err != nil {
		if !slices.ContainsFunc(rest, func(w string) bool { return !isGlobal(w) }) {
			if subs := r.subcommandNames(cmd.Path); len(subs) > 0 {
				return p.Fail(Usage(cmd, "corex %s takes a subcommand (%s) or %s",
					cmd.Name(), strings.Join(subs, ", "), cmd.Signature()))
			}
		}
		return p.Fail(r.childHint(cmd, rest, asFault(err)))
	}
	if cmd.Guard != GuardNone {
		if r.OperatorGate == nil {
			return p.Fail(fault.New(fault.Internal, "%s is guarded and no guard is configured", cmd.Name()))
		}
		var gerr error
		if cmd.Tier == TierUser {
			if r.UserGate == nil {
				return p.Fail(fault.New(fault.Internal, "%s is the user's alone and no user gate is configured", cmd.Name()))
			}
			gerr = r.UserGate(ctx.Getenv)
		} else {
			gerr = r.OperatorGate(ctx.Getenv, cmd.Guard.selfReads())
		}
		if gerr != nil {
			return r.guardFailed(ctx, cmd, in, gerr)
		}
	}
	if raw := in.Str("input"); raw != "" {
		b, err := readInput(raw, ctx.Stdin)
		if err != nil {
			return p.Fail(asFault(err))
		}
		if err := cmd.refuseMovedInput(ctx, rest, b); err != nil {
			return p.Fail(err)
		}
		if in, err = cmd.mergeInput(in, b); err != nil {
			return p.Fail(asFault(err))
		}
	}
	if err := r.resolveRefs(ctx, cmd, in); err != nil {
		// A word that names no session may be a mistyped verb (epic amend
		// aprove).
		return p.Fail(r.childHint(cmd, rest, r.classify(err)))
	}
	res, err := cmd.Run(ctx, in)
	return r.emit(ctx, cmd, in, res, err)
}

// resolveRefs replaces, in place, each session or block value of in that
// is no full id with the full id it names (Registry.Resolve), so a command
// only ever sees full ids.
func (r *Registry) resolveRefs(ctx *Ctx, cmd *Command, in Input) error {
	one := func(field string, kind Kind, vals []string) error {
		for i, v := range vals {
			if IsFullID(kind, v) {
				continue
			}
			if r.Resolve == nil {
				return invalidInput(cmd, field, kind, bad("%s is not a full id, and nothing resolves references here", q(v)))
			}
			id, err := r.Resolve(ctx, kind, v)
			if err != nil {
				return err
			}
			if !IsFullID(kind, id) {
				return fault.New(fault.Internal, "%s %s resolved to %s, which is no full id", field, q(v), q(id))
			}
			vals[i] = id
		}
		return nil
	}
	for _, a := range cmd.Args {
		if a.Kind == KindSessionID || a.Kind == KindBlockID {
			if err := one("<"+a.Name+">", a.Kind, in.Args[a.Name]); err != nil {
				return err
			}
		}
	}
	for _, f := range cmd.Flags {
		if f.Kind == KindSessionID || f.Kind == KindBlockID {
			if err := one("--"+f.Name, f.Kind, in.Flags[f.Name]); err != nil {
				return err
			}
		}
	}
	return nil
}

func checkAllowedFields(fields []string, allowed map[string]bool) error {
	for _, f := range fields {
		if !allowed[f] {
			known := make([]string, 0, len(allowed))
			for k := range allowed {
				known = append(known, k)
			}
			slices.Sort(known)
			return fault.New(fault.InvalidInput, "--fields: no field %s; there are %s", q(f), strings.Join(known, ", ")).With("field", f).With("available", known)
		}
	}
	return nil
}

func (r *Registry) guardFailed(ctx *Ctx, cmd *Command, in Input, err error) int {
	f := r.classify(err)
	if r.OnGuardDenied != nil && f.Code == fault.GuardDenied {
		if next := r.OnGuardDenied(ctx, cmd, in, ctx.Getenv, f); next != nil {
			f = next
		}
	}
	return ctx.Out.Fail(f)
}

func inlineInputDryRun(raw string) bool {
	s := strings.TrimSpace(raw)
	if !strings.HasPrefix(s, "{") {
		return false
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal([]byte(s), &obj); err != nil {
		return false
	}
	for _, k := range []string{"dry_run", "dry-run"} {
		v, ok := obj[k]
		if !ok {
			continue
		}
		var b bool
		if err := json.Unmarshal(v, &b); err == nil && b {
			return true
		}
	}
	return false
}

func (r *Registry) classify(err error) *fault.Error {
	if r.Classify != nil {
		return r.Classify(err)
	}
	if e, ok := fault.As(err); ok {
		return e
	}
	return fault.Wrap(err, fault.Internal)
}

func asFault(err error) *fault.Error {
	if e, ok := fault.As(err); ok {
		return e
	}
	return fault.Wrap(err, fault.Internal)
}

// emit prints a command's result: projected by --fields, its warnings and
// the run's diagnostics in band.
func (r *Registry) emit(ctx *Ctx, cmd *Command, in Input, res Result, err error) int {
	p := ctx.Out
	warnings := append(res.Warnings, ctx.Warn.Lines()...)
	if sig, ok := Signalled(ctx); ok {
		// A signal ended the command, whatever it returned while it
		// cleaned up: its answer is interrupted or terminated.
		if res.Streamed {
			return sig.Exit()
		}
		return p.Emit(out.Response{Err: sig, Warnings: warnings})
	}
	if res.Streamed {
		// The command already answered on its own protocol (stream frames,
		// export lines): print nothing more, exit with its status.
		if err != nil {
			return r.classify(err).Exit()
		}
		return 0
	}
	if err != nil {
		e := r.classify(err)
		return p.Emit(out.Response{Data: res.Data, Err: e, Warnings: warnings, Incomplete: res.Incomplete, Human: res.Human})
	}
	if p.Mode == out.Human && res.Markdown != "" {
		p.Raw(res.Markdown)
		for _, w := range warnings {
			ctx.Warn.Add(w)
		}
		return 0
	}
	data, human := res.Data, res.Human
	var fieldOrder []string
	var width int
	if cmd.Fields {
		fields, strict := cmd.DefaultFields, false
		if in.Has("fields") {
			fields, human, strict = strings.Split(in.Str("fields"), ","), nil, true
		}
		if len(fields) > 0 {
			projected, perr := Project(data, fields, strict)
			if perr != nil {
				return p.Fail(asFault(perr))
			}
			data = projected
			if human == nil {
				fieldOrder = fields
			}
		}
	}
	if p.Mode == out.Human && cmd.List {
		switch {
		case human != nil:
			human = withListFooter(human, res.Data)
		case fieldOrder == nil && cmd.HumanFields != nil:
			fieldOrder, width = cmd.HumanFields, HumanCellWidth
		}
	}
	return p.Emit(out.Response{Data: data, Warnings: warnings, Incomplete: res.Incomplete, Human: human, FieldOrder: fieldOrder, CellWidth: width})
}

// withListFooter is a list command's own text rendering, followed by the
// footer the generic one prints (out.ListFooter): a truncated page and its
// next cursor show whoever draws the table.
func withListFooter(human func(io.Writer) error, data any) func(io.Writer) error {
	pg, ok := data.(pager)
	if !ok {
		return human
	}
	return func(w io.Writer) error {
		if err := human(w); err != nil {
			return err
		}
		shown, total, truncated, next := pg.pageInfo()
		if footer := out.ListFooter(shown, total, truncated, next); footer != "" {
			_, err := fmt.Fprintf(w, "\n%s\n", footer)
			return err
		}
		return nil
	}
}

// parse turns the words after the command's path into an Input, every
// value checked against its kind. Nothing here reads a file or the network.
func (c *Command) parse(words []string) (Input, error) {
	in := Input{Args: map[string][]string{}, Flags: map[string][]string{}}
	var pos []string
	for i := 0; i < len(words); i++ {
		w := words[i]
		if w == "--" {
			pos = append(pos, words[i+1:]...)
			break
		}
		if w == "-" || !strings.HasPrefix(w, "-") {
			pos = append(pos, w)
			continue
		}
		if isGlobal(w) {
			continue
		}
		if !strings.HasPrefix(w, "--") {
			return in, Usage(c, "unknown flag %s (the only short flag is -h; text that starts with - goes after --)", q(w))
		}
		name, val, hasVal := strings.Cut(w[2:], "=")
		f := c.flag(name)
		if f == nil {
			return in, c.unknownFlag(name, words, i)
		}
		canon := f.Name
		if f.Kind == KindBool {
			if hasVal {
				return in, Usage(c, "--%s takes no value", name)
			}
			in.Flags[canon] = []string{"true"}
			continue
		}
		if !hasVal {
			if i+1 >= len(words) {
				return in, Usage(c, "--%s needs a value", name)
			}
			i++
			val = words[i]
		}
		if !f.Repeat && len(in.Flags[canon]) > 0 {
			return in, Usage(c, "--%s given twice", canon)
		}
		in.Flags[canon] = append(in.Flags[canon], val)
		for f.More != nil && i+1 < len(words) && f.More(words[i+1]) {
			i++
			in.Flags[canon] = append(in.Flags[canon], words[i])
		}
	}
	for _, a := range c.Args {
		if a.Rest {
			if len(pos) > 0 {
				in.Args[a.Name] = pos
			}
			pos = nil
			break
		}
		if len(pos) == 0 {
			break
		}
		in.Args[a.Name] = []string{pos[0]}
		pos = pos[1:]
	}
	if len(pos) > 0 {
		return in, Usage(c, "unexpected argument %s", q(pos[0]))
	}
	if in.Has("input") {
		// Required values may come from --input; check what is here.
		return in, c.check(in, false)
	}
	return in, c.check(in, true)
}

// check applies defaults, then validates every value against its kind and,
// when complete, that every required value is present.
func (c *Command) check(in Input, complete bool) error {
	for _, f := range c.Flags {
		if complete && len(in.Flags[f.Name]) == 0 && f.Default != "" {
			in.Flags[f.Name] = []string{f.Default}
		}
		if complete && f.Required && len(in.Flags[f.Name]) == 0 {
			return Usage(c, "--%s is required", f.Name)
		}
		if f.Kind == KindBool {
			continue
		}
		for i, v := range in.Flags[f.Name] {
			clean, err := f.check(v)
			if err != nil {
				return invalidInput(c, "--"+f.Name, f.Kind, err)
			}
			in.Flags[f.Name][i] = clean
		}
	}
	for _, a := range c.Args {
		vals := in.Args[a.Name]
		if complete && a.Required && len(vals) == 0 {
			return Usage(c, "missing <%s>", a.Name)
		}
		for i, v := range vals {
			clean, err := a.check(v)
			if err != nil {
				return invalidInput(c, "<"+a.Name+">", a.Kind, err)
			}
			vals[i] = clean
		}
	}
	if c.Fields && in.Has("fields") && len(c.allowedFields) > 0 {
		if err := checkAllowedFields(strings.Split(in.Str("fields"), ","), c.allowedFields); err != nil {
			return err
		}
	}
	return c.checkStdin(in)
}

// checkStdin refuses an invocation in which more than one value reads stdin
// (-): the first would take it all, and the others read nothing. --input
// counts too, also against the values its object sets.
func (c *Command) checkStdin(in Input) error {
	var readers []string
	add := func(name string, k Kind, vals []string) {
		for _, v := range vals {
			if v == "-" && k.readsStdin() {
				readers = append(readers, name)
			}
		}
	}
	for _, a := range c.Args {
		add("<"+a.Name+">", a.Kind, in.Args[a.Name])
	}
	for _, f := range c.Flags {
		add("--"+f.Name, f.Kind, in.Flags[f.Name])
	}
	if len(readers) < 2 {
		return nil
	}
	return Usage(c, "%s each read stdin (-), and only one can: give the others as text or a file", strings.Join(readers, " and "))
}

func invalidInput(c *Command, field string, kind Kind, err error) *fault.Error {
	var iv invalid
	msg := err.Error()
	if errors.As(err, &iv) {
		msg = iv.why
	}
	help := "corex " + c.Name() + " --help"
	return fault.New(fault.InvalidInput, "%s %s", field, msg).
		With("field", field).With("kind", string(kind)).
		WithHint("run `" + help + "`").WithNext(help)
}

// readInput reads --input: inline JSON, @FILE, or - for stdin, bounded.
func readInput(raw string, stdin io.Reader) ([]byte, error) {
	var b []byte
	var err error
	switch {
	case raw == "-":
		if stdin == nil {
			return nil, fault.New(fault.Usage, "--input - reads stdin, and there is none")
		}
		b, err = io.ReadAll(io.LimitReader(stdin, 2*BodyMax+1))
	case strings.HasPrefix(raw, "@"):
		b, err = readBounded(raw[1:], 2*BodyMax)
	default:
		b = []byte(raw)
	}
	if err != nil {
		return nil, fault.New(fault.InvalidInput, "--input: %v", err)
	}
	if len(b) > 2*BodyMax {
		return nil, fault.New(fault.InvalidInput, "--input is over %d bytes", 2*BodyMax)
	}
	return b, nil
}

// readBounded reads at most max bytes of path, refusing a bigger file.
func readBounded(path string, max int) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, int64(max)+1))
	if err != nil {
		return nil, err
	}
	if len(b) > max {
		return nil, fmt.Errorf("%s is over %d bytes", path, max)
	}
	return b, nil
}

// ReadBody resolves a body value: inline text, @FILE, or - for stdin, and
// checks the text it reads as the body kind does.
func ReadBody(v string, stdin io.Reader) (string, error) {
	var b []byte
	var err error
	switch {
	case v == "-":
		if stdin == nil {
			return "", fault.New(fault.Usage, "- reads stdin, and there is none")
		}
		b, err = io.ReadAll(io.LimitReader(stdin, BodyMax+1))
	case strings.HasPrefix(v, "@"):
		b, err = readBounded(v[1:], BodyMax)
	default:
		return v, nil
	}
	if err != nil {
		return "", fault.New(fault.InvalidInput, "read %s: %v", Visible(v), err)
	}
	if err := CheckBody(string(b)); err != nil {
		return "", fault.New(fault.InvalidInput, "%s %v", Visible(v), err)
	}
	return string(b), nil
}

// ReadJSON resolves a JSON-object flag value: inline JSON, @FILE, or - for
// stdin, bounded by BodyMax. Empty stdin returns a usage error (exit 2).
func ReadJSON(v string, stdin io.Reader) ([]byte, error) {
	var b []byte
	var err error
	switch {
	case v == "-":
		if stdin == nil {
			return nil, fault.New(fault.Usage, "- reads stdin, and there is none")
		}
		b, err = io.ReadAll(io.LimitReader(stdin, BodyMax+1))
		if err != nil {
			return nil, fault.New(fault.InvalidInput, "read stdin: %v", err)
		}
		if len(b) > BodyMax {
			return nil, fault.New(fault.InvalidInput, "stdin JSON is over %d bytes", BodyMax)
		}
		if len(bytes.TrimSpace(b)) == 0 {
			return nil, fault.New(fault.Usage, "- read no JSON object on stdin")
		}
		return b, nil
	case strings.HasPrefix(v, "@"):
		b, err = readBounded(v[1:], BodyMax)
		if err != nil {
			return nil, fault.New(fault.InvalidInput, "read %s: %v", Visible(v), err)
		}
		return b, nil
	default:
		if len(v) > BodyMax {
			return nil, fault.New(fault.InvalidInput, "JSON value is over %d bytes", BodyMax)
		}
		return []byte(v), nil
	}
}

// mergeInput folds a --input object into in: keys are arg and flag names
// (snake_case flag aliases like clear_progress map to clear-progress),
// unknown keys and keys also on the command line are usage errors, and the
// result is checked as the command line is.
func (c *Command) mergeInput(in Input, raw []byte) (Input, error) {
	if !utf8.Valid(raw) {
		return in, fault.New(fault.InvalidInput, "--input is not valid UTF-8")
	}
	var obj map[string]json.RawMessage
	dec := json.NewDecoder(bytes.NewReader(raw))
	if err := dec.Decode(&obj); err != nil || obj == nil {
		return in, Usage(c, "--input must be one JSON object")
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return in, Usage(c, "--input must be exactly one JSON object")
	}
	keys := make([]string, 0, len(obj))
	for k := range obj {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	seenFlags := map[string]bool{}
	for _, key := range keys {
		val := obj[key]
		if key == "input" {
			return in, Usage(c, "--input cannot set input")
		}
		a, f := c.arg(key), c.flag(key)
		if a == nil && f == nil && strings.Contains(key, "_") {
			if kebab := strings.ReplaceAll(key, "_", "-"); kebab != "input" {
				f = c.flag(kebab)
			}
		}
		switch {
		case a != nil:
			if len(in.Args[key]) > 0 {
				return in, Usage(c, "%s is given both on the command line and in --input", key)
			}
			if a.Rest {
				var list []string
				if json.Unmarshal(val, &list) != nil {
					var one string
					if json.Unmarshal(val, &one) != nil {
						return in, Usage(c, "--input %s must be a string or a list of strings", key)
					}
					list = []string{one}
				}
				in.Args[key] = list
				continue
			}
			if a.Kind == KindInt {
				trimmed := bytes.TrimSpace(val)
				if bytes.Equal(trimmed, []byte("null")) {
					return in, Usage(c, "--input %s must be an integer", key)
				}
				var n json.Number
				d := json.NewDecoder(bytes.NewReader(trimmed))
				d.UseNumber()
				if d.Decode(&n) != nil {
					return in, Usage(c, "--input %s must be an integer", key)
				}
				in.Args[key] = []string{n.String()}
				continue
			}
			var s string
			if json.Unmarshal(val, &s) != nil {
				return in, Usage(c, "--input %s must be a string", key)
			}
			in.Args[key] = []string{s}
		case f != nil:
			name := f.Name
			if seenFlags[name] {
				return in, Usage(c, "--input sets %s more than once", name)
			}
			seenFlags[name] = true
			if len(in.Flags[name]) > 0 {
				return in, Usage(c, "--%s is given both on the command line and in --input", name)
			}
			switch {
			case f.Kind == KindBool:
				trimmed := bytes.TrimSpace(val)
				if !bytes.Equal(trimmed, []byte("true")) && !bytes.Equal(trimmed, []byte("false")) {
					return in, Usage(c, "--input %s must be true or false", key)
				}
				if bytes.Equal(trimmed, []byte("true")) {
					in.Flags[name] = []string{"true"}
				}
			case f.Kind == KindInt:
				trimmed := bytes.TrimSpace(val)
				if bytes.Equal(trimmed, []byte("null")) {
					return in, Usage(c, "--input %s must be an integer", key)
				}
				var n json.Number
				d := json.NewDecoder(bytes.NewReader(trimmed))
				d.UseNumber()
				if d.Decode(&n) != nil {
					return in, Usage(c, "--input %s must be an integer", key)
				}
				in.Flags[name] = []string{n.String()}
			case f.Kind == KindJSON:
				trimmed := bytes.TrimSpace(val)
				if len(trimmed) > 0 && trimmed[0] == '{' {
					in.Flags[name] = []string{string(trimmed)}
					continue
				}
				if len(trimmed) > 0 && trimmed[0] == '"' {
					var s string
					if json.Unmarshal(trimmed, &s) != nil {
						return in, Usage(c, "--input %s must be a JSON object or string", key)
					}
					in.Flags[name] = []string{s}
					continue
				}
				return in, invalidInput(c, "--"+name, f.Kind, bad("must be a JSON object"))
			case f.Repeat:
				trimmed := bytes.TrimSpace(val)
				if bytes.Equal(trimmed, []byte("null")) {
					return in, Usage(c, "--input %s must be a string or a list of strings", key)
				}
				var list []string
				if json.Unmarshal(trimmed, &list) != nil {
					var one string
					if json.Unmarshal(trimmed, &one) != nil {
						return in, Usage(c, "--input %s must be a string or a list of strings", key)
					}
					list = []string{one}
				}
				in.Flags[name] = list
			default:
				trimmed := bytes.TrimSpace(val)
				if bytes.Equal(trimmed, []byte("null")) {
					return in, Usage(c, "--input %s must be a string", key)
				}
				var s string
				if json.Unmarshal(trimmed, &s) != nil {
					return in, Usage(c, "--input %s must be a string", key)
				}
				in.Flags[name] = []string{s}
			}
		default:
			if err := c.renamedKey(key); err != nil {
				return in, err
			}
			return in, Usage(c, "--input has unknown field %s", q(key))
		}
	}
	return in, c.check(in, true)
}

// Project keeps fields of data, or of each item of a list's data. ok, error,
// and meta are the envelope's and never touched. A field no item has is an
// invalid_input naming the fields there are when strict (the caller's own
// --fields); a default projection keeps what each item has.
func Project(data any, fields []string, strict bool) (any, error) {
	b, err := json.Marshal(data)
	if err != nil {
		return nil, err
	}
	var generic any
	if err := json.Unmarshal(b, &generic); err != nil {
		return nil, err
	}
	m, ok := generic.(map[string]any)
	if !ok {
		return nil, fault.New(fault.InvalidInput, "--fields: this command's data has no fields")
	}
	keep := func(obj map[string]any, have map[string]bool) map[string]any {
		o := map[string]any{}
		for _, f := range fields {
			if v, ok := obj[f]; ok {
				o[f] = v
				have[f] = true
			}
		}
		return o
	}
	have := map[string]bool{}
	declared := declaredJSONFields(data)
	knownSet := map[string]bool{}
	for k := range declared {
		knownSet[k] = true
	}
	if items, ok := m["items"].([]any); ok {
		for i, it := range items {
			if obj, ok := it.(map[string]any); ok {
				items[i] = keep(obj, have)
				for k := range obj {
					knownSet[k] = true
				}
			}
		}
		if len(items) == 0 {
			return m, nil
		}
		m["items"] = items
	} else {
		for k := range m {
			knownSet[k] = true
		}
		m = keep(m, have)
	}
	for _, f := range fields {
		if strict && !have[f] && !declared[f] && len(knownSet) > 0 {
			known := make([]string, 0, len(knownSet))
			for k := range knownSet {
				known = append(known, k)
			}
			slices.Sort(known)
			return nil, fault.New(fault.InvalidInput, "--fields: no field %s; there are %s", q(f), strings.Join(known, ", ")).With("field", f).With("available", known)
		}
	}
	return m, nil
}

// declaredJSONFields returns the JSON field names declared on data's struct
// (or on its `items` slice element struct for list responses), so strict
// --fields accepts valid optional fields omitted by omitempty.
func declaredJSONFields(data any) map[string]bool {
	if data == nil {
		return nil
	}
	t := derefType(reflect.TypeOf(data))
	if t.Kind() != reflect.Struct {
		return nil
	}
	if elem, ok := itemsElemStruct(t); ok {
		out := map[string]bool{}
		collectStructJSONFields(elem, out)
		return out
	}
	out := map[string]bool{}
	collectStructJSONFields(t, out)
	return out
}

func derefType(t reflect.Type) reflect.Type {
	for t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	return t
}

func itemsElemStruct(t reflect.Type) (reflect.Type, bool) {
	for i := 0; i < t.NumField(); i++ {
		f := t.Field(i)
		if !f.IsExported() {
			continue
		}
		name, _, skip := parseJSONTag(f)
		if skip {
			continue
		}
		if f.Anonymous && f.Tag.Get("json") == "" {
			if ft := derefType(f.Type); ft.Kind() == reflect.Struct {
				if elem, ok := itemsElemStruct(ft); ok {
					return elem, true
				}
			}
			continue
		}
		if name == "items" && f.Type.Kind() == reflect.Slice {
			if et := derefType(f.Type.Elem()); et.Kind() == reflect.Struct {
				return et, true
			}
		}
	}
	return nil, false
}

func collectStructJSONFields(t reflect.Type, dst map[string]bool) {
	t = derefType(t)
	if t.Kind() != reflect.Struct {
		return
	}
	for i := 0; i < t.NumField(); i++ {
		f := t.Field(i)
		if !f.IsExported() {
			continue
		}
		name, explicit, skip := parseJSONTag(f)
		if skip {
			continue
		}
		if f.Anonymous && !explicit {
			if ft := derefType(f.Type); ft.Kind() == reflect.Struct {
				collectStructJSONFields(ft, dst)
				continue
			}
		}
		dst[name] = true
	}
}

func parseJSONTag(f reflect.StructField) (name string, explicit, skip bool) {
	tag := f.Tag.Get("json")
	if tag == "-" {
		return "", false, true
	}
	if tag != "" {
		head, _, _ := strings.Cut(tag, ",")
		if head != "" {
			return head, true, false
		}
	}
	return f.Name, false, false
}

// Page is the page of items the invocation asks for: --limit items from
// the --cursor's offset. The cursor is bound to scope (the command, its
// scope, and its filters), so one from another listing is refused.
func Page[T any](items []T, in Input, scope string) (List[T], error) {
	limit := in.Int("limit")
	if limit <= 0 {
		limit = 20
	}
	offset := 0
	if cur := in.Str("cursor"); cur != "" {
		o, err := decodeCursor(cur, scope)
		if err != nil {
			return List[T]{}, err
		}
		offset = o
	}
	if items == nil {
		items = []T{}
	}
	total := len(items)
	if offset > total {
		offset = total
	}
	end := min(offset+limit, total)
	l := List[T]{Items: items[offset:end], Total: total, Truncated: offset > 0 || end < total}
	if end < total {
		l.NextCursor = encodeCursor(end, scope)
	}
	if l.Items == nil {
		l.Items = []T{}
	}
	return l, nil
}

type cursor struct {
	O int    `json:"o"`
	S string `json:"s"`
}

func scopeHash(scope string) string {
	sum := sha256.Sum256([]byte(scope))
	return hex.EncodeToString(sum[:8])
}

func encodeCursor(offset int, scope string) string {
	b, _ := json.Marshal(cursor{O: offset, S: scopeHash(scope)})
	return base64.RawURLEncoding.EncodeToString(b)
}

func decodeCursor(s, scope string) (int, error) {
	b, err := base64.RawURLEncoding.DecodeString(s)
	var c cursor
	if err != nil || json.Unmarshal(b, &c) != nil || c.O < 0 {
		return 0, fault.New(fault.InvalidInput, "--cursor is not a cursor this command returned")
	}
	if c.S != scopeHash(scope) {
		return 0, fault.New(fault.InvalidInput, "--cursor belongs to another listing: repeat the scope and filters it came from")
	}
	return c.O, nil
}

// Visible is s with its control characters escaped, for messages.
func Visible(s string) string { return out.Visible(s) }

func groupUsage(group []string, format string, a ...any) *fault.Error {
	help := strings.Join(append(append([]string{"corex"}, group...), "--help"), " ")
	return fault.New(fault.Usage, format, a...).WithHint("run `" + help + "`").WithNext(help)
}

func (r *Registry) subcommandNames(path []string) []string {
	var names []string
	seen := map[string]bool{}
	for _, c := range r.Commands {
		if len(c.Path) <= len(path) || !slices.Equal(c.Path[:len(path)], path) {
			continue
		}
		next := c.Path[len(path)]
		if !seen[next] {
			seen[next] = true
			names = append(names, next)
		}
	}
	return names
}

// Signalled is the interrupted or terminated error ctx was cancelled with,
// when a signal cancelled it.
func Signalled(ctx context.Context) (*fault.Error, bool) {
	if ctx == nil || ctx.Err() == nil {
		return nil, false
	}
	f, ok := fault.As(context.Cause(ctx))
	if !ok || f.Code != fault.Interrupted && f.Code != fault.Terminated {
		return nil, false
	}
	return f, true
}
