// Package detect reads an agent's screen (`rex capture --format=vt`) and its
// OSC 7501 status report through one declarative, per-harness profile, and
// returns a typed Verdict naming the rule that decided it. It is pure: no
// I/O, no clock.
//
// Each supported harness has one embedded profile (profiles/<harness>.toml):
// a named prompt-box recognizer and its parameters, ordered status overrides,
// ordered dialogs, and the states the harness can show. Within a section the
// first matching rule wins. A harness UI change, or a new non-modal banner,
// is a profile and fixture change; no consumer reads screen text.
//
// The box recognizers and the trust and countdown rules are ported from
// herdr-projects (src/prompt_box.rs, src/trust_screen.rs), Copyright (c) 2026
// Elias Stravik, MIT License; see testdata/NOTICE.md. Its predicate
// vocabulary is borrowed, not its schema.
package detect

import (
	"errors"
	"fmt"
	"time"
)

// Box is what the harness's input box on screen holds. The zero value is
// BoxMissing, so an unread screen never reads as an empty prompt.
type Box int

const (
	// BoxMissing: no input box was found (a dialog or menu, a scrolled view,
	// an unknown layout, an unidentified harness, or no capture).
	BoxMissing Box = iota
	// BoxEmpty: the box is on screen and holds nothing typed.
	BoxEmpty
	// BoxDraft: the box holds unsent typed text.
	BoxDraft
)

func (b Box) String() string {
	switch b {
	case BoxEmpty:
		return "empty"
	case BoxDraft:
		return "draft"
	default:
		return "missing"
	}
}

func parseBox(s string) (Box, bool) {
	for _, b := range []Box{BoxMissing, BoxEmpty, BoxDraft} {
		if b.String() == s {
			return b, true
		}
	}
	return BoxMissing, false
}

// DialogKind is the type of a dialog on screen.
type DialogKind string

const (
	DialogNone DialogKind = ""
	// DialogTrust: a folder, settings, MCP-server or hooks trust screen. It is
	// an observation only; launch authorization stays with internal/trust.
	DialogTrust DialogKind = "trust"
	// DialogPermissionCountdown: a permission dialog counting down to answer
	// itself.
	DialogPermissionCountdown DialogKind = "permission_countdown"
)

// What a trust dialog asks to trust.
const (
	TrustFolder   = "folder"
	TrustSettings = "settings"
	TrustMCP      = "mcp"
	TrustHooks    = "hooks"
)

// Dialog is the dialog the verdict found, if any.
type Dialog struct {
	Kind DialogKind
	// Trust is what a trust dialog asks to trust (TrustFolder, ...).
	Trust string
	// SelfDenying: the dialog answers itself when its countdown ends, so
	// nobody needs to.
	SelfDenying bool
	// Text is what matched, for display only.
	Text string
	// Rule is the dialog rule's id.
	Rule string
}

// Override is how a status override reinterprets the OSC status.
type Override string

const (
	OverrideNone Override = ""
	// OverrideAtRest: a blocked status that is a passive banner over an
	// interactive prompt; the agent is at rest.
	OverrideAtRest Override = "at_rest"
)

// Blocker is what an agent reporting blocked waits on, read from its OSC
// status kind (or a self-denying countdown, a permission).
type Blocker string

const (
	BlockerNone       Blocker = ""
	BlockerPermission Blocker = "permission"
	BlockerQuestion   Blocker = "question"
	BlockerPlan       Blocker = "plan"
	// BlockerUnknown: blocked on something the status does not name (Codex's
	// approval reports no kind).
	BlockerUnknown Blocker = "unknown"
)

func blockerOf(statusKind string) Blocker {
	switch b := Blocker(statusKind); b {
	case BlockerPermission, BlockerQuestion, BlockerPlan:
		return b
	}
	return BlockerUnknown
}

// Rule ids the engine reports itself, outside any profile.
const (
	// RuleUnmatchedOSCBlocked: the status reports blocked and no status
	// override or dialog of the profile explains it; the agent stays blocked.
	RuleUnmatchedOSCBlocked = "unmatched_osc_blocked"
	// RuleNoBox: the screen was read and no box, dialog or override matched.
	RuleNoBox = "no_box"
	// RuleNoScreen: nothing was captured and no override matched.
	RuleNoScreen = "no_screen"
	// RuleUnidentified: the harness is not known, so no profile applies.
	RuleUnidentified = "unidentified"
)

// Verdict is everything detect concluded from one look.
type Verdict struct {
	// Kind is the harness whose profile judged, "" when unidentified.
	Kind string
	// Screen reports that a capture was evaluated.
	Screen bool
	Box    Box
	// OursInBox: the box provably holds exactly the expected doorbell; the
	// only verdict that authorizes erasing it.
	OursInBox bool
	// MayHoldDoorbell: the box may still hold the expected doorbell, laid
	// out in a way no geometry rules out (its rows are the doorbell's text
	// with only line breaks added). OursInBox implies it. A caller asking
	// whether the doorbell is gone reads this, never !OursInBox.
	MayHoldDoorbell bool
	Dialog          Dialog
	Override        Override
	// BackgroundWork: the status reports working only because commands of a
	// turn that is over still run. It is read from the status alone, so an
	// uncaptured look holds it too.
	BackgroundWork bool
	// Blocker is set when the agent waits on the user: a blocked status no
	// override reads as at rest, or a self-denying countdown.
	Blocker Blocker
	// RuleID names the rule that decided the verdict: the override, else the
	// dialog, else unmatched_osc_blocked for a blocked status, else the box
	// recognizer, else one of the engine's other Rule* ids.
	RuleID string
}

// Status is an OSC 7501 program status report; State "" means none.
type Status struct {
	State, Kind, Msg, App, EffectiveApp string
}

// Input is one look at an agent.
type Input struct {
	Status Status
	// Captured reports that VT was captured; an uncaptured look has no box.
	Captured bool
	VT       string
	// Doorbell is the text whose presence in the box sets OursInBox.
	Doorbell string
}

// Tuning is a harness's observation tuning, used by activity fusion.
type Tuning struct {
	// OSCWorkingIsTurn: OSC working implies an active foreground turn even
	// after a turn-closing hook recorded idle, unless the verdict reads the
	// status as BackgroundWork.
	OSCWorkingIsTurn bool
	// MaxQuiet is how long a ledger-backed turn may stay quiet before the
	// verdict degrades to unknown; 0 never.
	MaxQuiet time.Duration
	// TellsBackgroundWork: the status says so while commands of a turn that is
	// over still run (Verdict.BackgroundWork).
	TellsBackgroundWork bool
}

// ErrNoProfile: the harness has no profile; nothing may be authorized.
var ErrNoProfile = errors.New("no detection profile")

func lookup(kind string) (*profile, error) {
	if loadErr != nil {
		return nil, loadErr
	}
	p, ok := loaded.byKind[kind]
	if !ok {
		return nil, fmt.Errorf("%w for harness %q", ErrNoProfile, kind)
	}
	return p, nil
}

// Identify names the harness whose profile claims st's app or effective
// app, "" when none does or when the two name different harnesses. It is
// the fallback for a pane nothing launched.
func Identify(st Status) string {
	if loadErr != nil {
		return ""
	}
	kind := ""
	for _, app := range []string{st.App, st.EffectiveApp} {
		k, ok := loaded.byApp[app]
		if !ok || app == "" {
			continue
		}
		if kind != "" && k != kind {
			return ""
		}
		kind = k
	}
	return kind
}

// TuningFor is kind's observation tuning; an unidentified harness gets the
// conservative default.
func TuningFor(kind string) Tuning {
	if p, err := lookup(kind); err == nil {
		return p.tuning
	}
	return Tuning{OSCWorkingIsTurn: true}
}

// NeedsScreen reports whether st matches one of kind's status overrides,
// whose decision needs the box: a caller that captures lazily captures then.
func NeedsScreen(kind string, st Status) bool {
	p, err := lookup(kind)
	if err != nil {
		return false
	}
	for _, o := range p.override {
		if o.statusMatches(st) {
			return true
		}
	}
	return false
}

// SelfDenies reports whether kind's profile declares a dialog that answers
// itself.
func SelfDenies(kind string) bool {
	p, err := lookup(kind)
	if err != nil {
		return false
	}
	for _, d := range p.dialogs {
		if d.SelfDenying {
			return true
		}
	}
	return false
}

// States lists each harness's declared states, for the coverage contract.
func States() (map[string][]StateDecl, error) {
	if loadErr != nil {
		return nil, loadErr
	}
	out := map[string][]StateDecl{}
	for k, p := range loaded.byKind {
		for _, s := range p.states {
			out[k] = append(out[k], StateDecl{Name: s.Name, Unsupported: s.Unsupported})
		}
	}
	return out, nil
}

// StateDecl is a declared state; Unsupported names why it has no fixture.
type StateDecl struct {
	Name, Unsupported string
}

// Evaluate judges in under kind's profile. An empty kind is an unidentified
// harness: no box, no dialog, no override. A kind with no profile is an
// error, and authorizes nothing.
func Evaluate(kind string, in Input) (Verdict, error) {
	if kind == "" {
		return Verdict{Screen: in.Captured, RuleID: RuleUnidentified}, nil
	}
	p, err := lookup(kind)
	if err != nil {
		return Verdict{RuleID: RuleUnidentified}, err
	}
	return p.evaluate(in), nil
}
