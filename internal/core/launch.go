package core

import (
	"cmp"
	"fmt"
	"regexp"
	"slices"
	"strings"
)

// Launch is the model and reasoning effort an agent is started on in its
// harness's CLI; an empty field leaves that choice to the CLI. A Launch is
// only built by ParseLaunch, so both values reach a command line checked:
// a model never starts with "-", so it can never be read as a flag.
type Launch struct {
	Model  string `json:"model,omitempty"`
	Effort string `json:"effort,omitempty"`
}

// Efforts are the reasoning-effort levels a routing table may name, lowest
// first. Each CLI takes a subset (harnessEfforts).
var Efforts = []string{"off", "minimal", "low", "medium", "high", "xhigh", "max"}

// harnessEfforts is what each CLI's effort flag accepts, from its --help
// (claude 2.x and agy: low..max; pi --thinking: off..max) and codex-cli
// 0.169.0's ReasoningEffort, which spells off "none".
var harnessEfforts = map[Kind][]string{
	Claude: {"low", "medium", "high", "xhigh", "max"},
	Agy:    {"low", "medium", "high", "xhigh", "max"},
	Codex:  {"off", "minimal", "low", "medium", "high", "xhigh", "max"},
	Pi:     {"off", "minimal", "low", "medium", "high", "xhigh", "max"},
}

var modelRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:/-]{0,127}$`)

// ParseLaunch checks model and effort for kind's CLI: a model of letters,
// digits and ._:/- that starts with a letter or digit, and an effort among
// Efforts that the CLI takes.
func ParseLaunch(kind Kind, model, effort string) (Launch, error) {
	if model != "" && !modelRe.MatchString(model) {
		return Launch{}, fmt.Errorf("model %q is not a model name (want %s)", model, modelRe)
	}
	if effort != "" {
		if !slices.Contains(Efforts, effort) {
			return Launch{}, fmt.Errorf("effort %q is not one of %s", effort, strings.Join(Efforts, "|"))
		}
		allowed, ok := harnessEfforts[kind]
		if !ok {
			return Launch{}, fmt.Errorf("unsupported harness %q", kind)
		}
		if !slices.Contains(allowed, effort) {
			return Launch{}, fmt.Errorf("effort %q is not one %s takes (%s)", effort, kind, strings.Join(allowed, "|"))
		}
	}
	return Launch{Model: model, Effort: effort}, nil
}

// resumeSessionRe is what a harness conversation id looks like: Claude
// Code, Codex, Pi, and Antigravity all name one by a UUID (Pi's and Codex's
// are UUIDv7), so letters, digits, and dashes, starting with a letter or a
// digit, so it can never be read as a flag.
var resumeSessionRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9-]{0,127}$`)

// ValidateResumeSessionID checks session, a conversation id read from an
// identity record on disk, before it goes on a resume command line: one
// that starts with "-" would be read as a flag, and one with a space,
// quote, or control character is no id any harness writes.
func ValidateResumeSessionID(kind Kind, session string) error {
	if session == "" {
		return fmt.Errorf("no %s conversation id is recorded", kind)
	}
	if !resumeSessionRe.MatchString(session) {
		return fmt.Errorf("%s conversation id %q is not one (want %s)", kind, session, resumeSessionRe)
	}
	return nil
}

// Args returns argv, a command of kind's CLI, with l's model and effort
// flags after its program, where each CLI takes them for a start and a
// resume alike: claude and agy --model/--effort, codex -m and
// -c model_reasoning_effort=, pi --model/--thinking.
func (l Launch) Args(kind Kind, argv []string) []string {
	if len(argv) == 0 || l == (Launch{}) {
		return argv
	}
	var flags []string
	switch kind {
	case Claude, Agy:
		flags = pair(flags, "--model", l.Model)
		flags = pair(flags, "--effort", l.Effort)
	case Codex:
		flags = pair(flags, "-m", l.Model)
		effort := l.Effort
		if effort == "off" {
			effort = "none"
		}
		if effort != "" {
			flags = append(flags, "-c", "model_reasoning_effort="+effort)
		}
	case Pi:
		flags = pair(flags, "--model", l.Model)
		flags = pair(flags, "--thinking", l.Effort)
	}
	out := append([]string{argv[0]}, flags...)
	return append(out, argv[1:]...)
}

// LaunchIn is the model and effort argv, a running command of kind's CLI,
// names in the flags Args writes; a field it does not name is empty. The
// values are as given, unchecked, for a comparison and never a command line.
// Only Claude Code's and Codex's flags are read.
func LaunchIn(kind Kind, argv []string) Launch {
	var l Launch
	for i, a := range argv {
		if a == "--" {
			break
		}
		flag, value, joined := strings.Cut(a, "=")
		if !joined {
			if i+1 == len(argv) {
				break
			}
			value = argv[i+1]
		}
		switch {
		case flag == "--model" && (kind == Claude || kind == Codex), flag == "-m" && kind == Codex:
			l.Model = value
		case flag == "--effort" && kind == Claude:
			l.Effort = value
		case (flag == "-c" || flag == "--config") && kind == Codex:
			if v, ok := strings.CutPrefix(value, "model_reasoning_effort="); ok {
				if l.Effort = strings.Trim(v, `"`); l.Effort == "none" {
					l.Effort = "off"
				}
			}
		}
	}
	return l
}

// Runs reports whether an agent started on l may be working on used, what its
// harness recorded: the same model, or the one l names by Claude Code's alias
// (opus for claude-opus-5-6), and the same effort. A field either leaves out
// tells nothing against it.
func (l Launch) Runs(used Launch) bool {
	model := l.Model == "" || used.Model == "" || l.Model == used.Model || strings.HasPrefix(used.Model, "claude-"+l.Model+"-")
	return model && (l.Effort == "" || used.Effort == "" || l.Effort == used.Effort)
}

// String is l as a report names it.
func (l Launch) String() string {
	return strings.TrimSpace(cmp.Or(l.Model, "its CLI's default model") + " " + l.Effort)
}

func pair(flags []string, flag, value string) []string {
	if value == "" {
		return flags
	}
	return append(flags, flag, value)
}

// Model families. A review by the same family misses what that family
// misses, so review roles start on another family than their caller's.
const (
	Anthropic = "anthropic"
	OpenAI    = "openai"
	Google    = "google"
)

// familyPrefixes map a model name's prefix to its family. "fable" is the
// Claude CLI's alias for its latest model.
var familyPrefixes = []struct{ prefix, family string }{
	{"claude", Anthropic}, {"opus", Anthropic}, {"sonnet", Anthropic}, {"haiku", Anthropic}, {"fable", Anthropic},
	{"gpt", OpenAI}, {"o1", OpenAI}, {"o3", OpenAI}, {"o4", OpenAI},
	{"gemini", Google},
}

// Family is the model family an agent of kind runs on model: the family its
// name starts with (after any provider/ prefix, as Pi writes them), else
// the harness's own (Claude Code Anthropic, Codex OpenAI, Antigravity
// Google). "" is unknown (Pi on its user's default), which never counts as
// another family than anyone's.
func Family(kind Kind, model string) string {
	name := strings.ToLower(model)
	if i := strings.LastIndexByte(name, '/'); i >= 0 {
		name = name[i+1:]
	}
	for _, p := range familyPrefixes {
		if strings.HasPrefix(name, p.prefix) {
			return p.family
		}
	}
	switch kind {
	case Claude:
		return Anthropic
	case Codex:
		return OpenAI
	case Agy:
		return Google
	}
	return ""
}

// CrossFamily reports whether role reviews others' work, and so starts by
// default on another model family than the agent that summons it.
func CrossFamily(role string) bool {
	return role == "reviewer"
}

// ReadOnly reports whether role only reads the checkout it works in: the
// reviewer and the architect, which designs and never edits product
// code. Seats of a read-only role on distinct harnesses may share one
// directory, and only a read-only role sits a council.
func ReadOnly(role string) bool {
	return CrossFamily(role) || role == "architect"
}
