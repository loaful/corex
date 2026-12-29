// Package cli is the one declaration of every public corex
// command (CommandSpec). Parsing, pre-I/O validation, the caller guard, the
// three help tiers, `schema`, --input, --fields, and list bounds are all
// derived from it, so they cannot drift from each other or from dispatch.
package cli

import (
	"context"
	"io"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/fault"
	"github.com/loaful/corex/internal/out"
)

// Tier says how far a command reaches (agent-cli-design R6).
type Tier string

const (
	TierRead        Tier = "read"        // reads only
	TierUndoable    Tier = "undoable"    // a change the caller can undo
	TierRecoverable Tier = "recoverable" // closes or parks something it can bring back
	TierOutward     Tier = "outward"     // mail or a doorbell other agents see
	TierLaunch      Tier = "launch"      // starts billed agents
	TierDestructive Tier = "destructive" // cannot be undone
	TierUser        Tier = "user"        // acts as the user, or on global harness config
)

// Audience is who a command is for.
type Audience string

const (
	AudienceAgent Audience = "agent"
	AudienceHuman Audience = "human"
)

// Guard is the caller check the registry runs before a command does.
type Guard string

const (
	GuardNone Guard = ""
	// GuardOperator refuses (exit 6) every caller but the Operator: the user,
	// their own programs, and their agents (app.Env.OperatorGate), inside Rex
	// and out alike.
	GuardOperator Guard = "operator"
	// GuardOperatorOrSelf is GuardOperator that also admits an Epic's own
	// lead, whose command reads its own session only.
	GuardOperatorOrSelf Guard = "operator_or_epic_self"
	// GuardOperatorOrMember is GuardOperator that also admits any live
	// agent of an Epic (its lead, an architect, a reviewer, an
	// implementer), whose command reads its own Epic only.
	GuardOperatorOrMember Guard = "operator_or_epic_member"
)

// selfReads is which of an Epic's own agents g admits beside the Operator.
func (g Guard) selfReads() core.SelfReads {
	switch g {
	case GuardOperatorOrSelf:
		return core.LeadSelfReads
	case GuardOperatorOrMember:
		return core.MemberSelfReads
	}
	return core.NoSelfReads
}

// Value is the declared kind of an argument or flag value.
type Value struct {
	Kind        Kind     `json:"kind"`
	Enum        []string `json:"enum,omitempty"` // of a path, the words it may be instead
	Min         int      `json:"min,omitempty"`
	Max         int      `json:"max,omitempty"`
	MaxDuration string   `json:"max_duration,omitempty"`
}

// Arg is one positional argument. A Rest arg takes every remaining word and
// must come last; each word is checked as its kind.
type Arg struct {
	Name     string `json:"name"`
	Required bool   `json:"required"`
	Rest     bool   `json:"rest,omitempty"`
	Value
	Help string `json:"help"`
}

// Flag is one --name option. Bool flags take no value.
type Flag struct {
	Name     string   `json:"name"`
	Aliases  []string `json:"aliases,omitempty"`
	Required bool     `json:"required,omitempty"`
	Repeat   bool     `json:"repeatable,omitempty"`
	Default  string   `json:"default,omitempty"`
	// More, of a Repeat flag, says that the word after a value is one more
	// value, so that --name A B says both. It must take no word that could be
	// an argument of the command.
	More func(word string) bool `json:"-"`
	Value
	Help string `json:"help"`
}

// HumanCellWidth is the most runes a HumanFields cell shows: a full id fits,
// and a long subject or reason ends in "…" rather than widen every row.
const HumanCellWidth = 60

// Command is one public command: its words, declaration, and handler.
type Command struct {
	Path       []string `json:"-"`
	Summary    string   `json:"summary"`
	Args       []Arg    `json:"args"`
	Flags      []Flag   `json:"flags"`
	Tier       Tier     `json:"tier"`
	Mutating   bool     `json:"mutating"`
	Idempotent bool     `json:"idempotent"`
	// DryRun commands declare --dry-run: the whole resolution and
	// validation chain runs, and only the final write, send, or launch is
	// skipped.
	DryRun   bool     `json:"supports_dry_run"`
	Audience Audience `json:"audience"`
	Roles    []string `json:"roles,omitempty"`
	Guard    Guard    `json:"guard,omitempty"`
	// Input commands take --input @FILE|-|<json>: one object whose keys are
	// the args and flags, checked and guarded exactly as they are.
	Input bool `json:"input,omitempty"`
	// List commands return a List: --limit, --cursor, and --fields apply.
	List         bool `json:"list,omitempty"`
	DefaultLimit int  `json:"default_limit,omitempty"`
	MaxLimit     int  `json:"max_limit,omitempty"`
	Fields       bool `json:"fields,omitempty"`
	// FieldModel is a zero value of the struct (or list) data type this
	// command returns, used to validate --fields before guards or handlers run.
	FieldModel    any               `json:"-"`
	allowedFields map[string]bool   // populated in Registry.Finish from FieldModel
	renamed       map[string]string // Registry.Renamed
	moved         *Moved            // its form in an earlier version (Registry.Moved)
	// DefaultFields is the projection without --fields.
	DefaultFields []string `json:"default_fields,omitempty"`
	// HumanFields are a list's columns in text without --fields: the few
	// a person reads, each cell cut to HumanCellWidth runes, while the JSON
	// keeps every field and value. A command whose Result renders its own
	// text needs none.
	HumanFields []string `json:"-"`
	// RefusalWritesNoState says a guard's refusal of this command records
	// nothing (no guard_denied row for an Epic agent): the refusal itself,
	// its exit, code, reason, and hint, is unchanged. A command whose whole
	// promise is to leave the state directory untouched declares it.
	RefusalWritesNoState bool `json:"-"`
	Doc                  bool `json:"document,omitempty"`
	Stream               bool `json:"stream,omitempty"`
	Examples             []string
	Guardrails           []string
	Result               string                                 `json:"result"`
	Run                  func(c *Ctx, in Input) (Result, error) `json:"-"`
}

// Name is the command's words joined: "agent list".
func (c *Command) Name() string { return strings.Join(c.Path, " ") }

func (c *Command) flag(name string) *Flag {
	for i := range c.Flags {
		if c.Flags[i].Name == name || slices.Contains(c.Flags[i].Aliases, name) {
			return &c.Flags[i]
		}
	}
	return nil
}

func (c *Command) arg(name string) *Arg {
	for i := range c.Args {
		if c.Args[i].Name == name {
			return &c.Args[i]
		}
	}
	return nil
}

// Input is a parsed, validated invocation.
type Input struct {
	Args  map[string][]string
	Flags map[string][]string
}

// Arg is a positional argument's value or "".
func (in Input) Arg(name string) string {
	if v := in.Args[name]; len(v) > 0 {
		return v[0]
	}
	return ""
}

// Rest is every word of a Rest argument.
func (in Input) Rest(name string) []string { return in.Args[name] }

// Str is a string flag's value or "".
func (in Input) Str(name string) string {
	if v := in.Flags[name]; len(v) > 0 {
		return v[len(v)-1]
	}
	return ""
}

// All is every value of a repeatable flag.
func (in Input) All(name string) []string { return in.Flags[name] }

// Has reports whether a flag was given.
func (in Input) Has(name string) bool { return len(in.Flags[name]) > 0 }

// Bool reports whether a bool flag was set.
func (in Input) Bool(name string) bool { return in.Str(name) == "true" }

// Int is a validated int flag's value, 0 when unset.
func (in Input) Int(name string) int {
	n, _ := strconv.Atoi(in.Str(name))
	return n
}

// Duration is a validated duration flag's value, def when unset.
func (in Input) Duration(name string, def time.Duration) time.Duration {
	if !in.Has(name) {
		return def
	}
	d, _ := time.ParseDuration(in.Str(name))
	return d
}

// DryRun reports whether --dry-run was given.
func (in Input) DryRun() bool { return in.Bool("dry-run") }

// Preview reports whether the command invocation asks for a dry-run preview,
// either via --dry-run or via an inline JSON --input object setting dry_run or
// dry-run to true. It never reads files (@FILE) or stdin (-).
func (in Input) Preview() bool {
	if in.DryRun() {
		return true
	}
	return inlineInputDryRun(in.Str("input"))
}

// MayPreview reports whether the invocation is or may be a dry-run
// preview: Preview, or an --input not read yet (- or @FILE) whose object
// may set dry_run. A guard refuses before any input is read, so what it
// records of a refusal must not take such an input for a live one.
func (in Input) MayPreview() bool {
	raw := in.Str("input")
	return in.Preview() || raw == "-" || strings.HasPrefix(raw, "@")
}

// Result is what a command returns. Data is its envelope data; a partial
// failure (exit 7) returns Data with a *fault.Error.
type Result struct {
	Data       any
	Warnings   []string
	Incomplete bool
	// Human renders Data for a person in human mode.
	Human func(w io.Writer) error
	// Markdown is a document command's text: data.markdown in machine
	// mode, printed raw in human mode.
	Markdown string
	// Streamed says the command already wrote its frames (a stream that
	// connected), so nothing more is printed on success.
	Streamed bool
}

// Ctx is what a command runs with.
type Ctx struct {
	context.Context
	Getenv func(string) string
	Stdin  io.Reader
	Out    out.Printer
	Warn   *out.Warnings
	Cmd    *Command
}

// List is the data of every list command.
type List[T any] struct {
	Items      []T    `json:"items"`
	Total      int    `json:"total"`
	Truncated  bool   `json:"truncated"`
	NextCursor string `json:"next_cursor,omitempty"`
}

// pager is a list page as its text footer counts it; every List is one,
// and so is a list type that embeds one.
type pager interface {
	pageInfo() (shown, total int, truncated bool, next string)
}

func (l List[T]) pageInfo() (int, int, bool, string) {
	return len(l.Items), l.Total, l.Truncated, l.NextCursor
}

// Usage is a usage error pointing at the command's help.
func Usage(c *Command, format string, a ...any) *fault.Error {
	e := fault.New(fault.Usage, format, a...)
	if c != nil {
		help := "corex " + c.Name() + " --help"
		e.WithHint("run `" + help + "`").WithNext(help)
	}
	return e
}
