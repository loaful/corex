package core

import (
	"time"

	"github.com/loaful/corex/internal/detect"
)

// SignalSource names where an external or ledger activity signal originated.
type SignalSource string

const (
	SignalNone       SignalSource = ""
	SignalRexStatus  SignalSource = "rex_status"
	SignalSupervisor SignalSource = "supervisor"
	SignalTurnLedger SignalSource = "turn_ledger"
)

// ExternalSignal is an agent's external status report: either Rex's OSC 7501
// program_status record or Claude Code's background-job supervisor state.
type ExternalSignal struct {
	Source       SignalSource
	State        AgentState
	Kind         string
	App          string
	EffectiveApp string
	Msg          string
	UpdatedAt    time.Time
	// OwnerPID is the process that owns Rex's status record, 0 when Rex names
	// none. It is recorded for a stuck report (Seen); no decision reads it.
	OwnerPID int
	// Running are the titles of the commands the status says still run beside
	// the agent's own turn. They are told to the user; no decision reads them.
	Running []string
}

// Present reports whether an external status signal was reported.
func (s ExternalSignal) Present() bool {
	return s.Source != SignalNone && s.State != StateAbsent
}

// ReportsStatus reports whether the signal comes from Rex's OSC 7501 status
// (which flips on terminal writes for confirmation polling; Claude Code's
// supervisor file does not).
func (s ExternalSignal) ReportsStatus() bool {
	return s.Source == SignalRexStatus && s.State != StateAbsent
}

// AgentActivity is the orthogonal verdict of what an agent is doing right now.
// It is a closed sum type: InTurn, AtPrompt, AwaitingUser, or Unknown.
type AgentActivity interface {
	agentActivity()
}

// InTurn means the agent is actively executing a turn.
type InTurn struct {
	Since  time.Time
	Backed bool
	Source SignalSource
}

func (InTurn) agentActivity() {}

// AtPrompt means the agent is at rest at its prompt.
type AtPrompt struct {
	Box      detect.Box
	Source   SignalSource
	RawState AgentState // "idle" | "done" | "error"; empty projects as "idle"
}

func (AtPrompt) agentActivity() {}

// AwaitCause is what shows that an agent waits on the user.
type AwaitCause int

const (
	// AwaitStatus: its status reports blocked.
	AwaitStatus AwaitCause = iota
	// AwaitTrust: a trust dialog is on screen, whatever its status says.
	AwaitTrust
	// AwaitCountdown: Claude Code's self-denying permission countdown.
	AwaitCountdown
)

// TrustScreenKind is the activity kind (agent list, events) of an agent on a
// trust dialog.
const TrustScreenKind = "trust_screen"

// AwaitingUser means the agent waits on the user (a permission/question modal
// or a trust/hook-review screen).
type AwaitingUser struct {
	What    string
	Cause   AwaitCause
	Kind    string         // the OSC blocked kind as reported, for display
	Blocker detect.Blocker // what a blocked agent waits on
	// Trust and TrustText: the trust dialog on screen (detect.Trust*) and
	// its matched text, also under a blocked status.
	Trust, TrustText string
	SelfDenying      bool // Claude Code unattended countdown dialog that self-denies
	Source           SignalSource
	// Msg and ReportedAt are the blocked status's message and time
	// (AwaitStatus). Msg is the harness's own and may hold a whole command.
	Msg        string
	ReportedAt time.Time
}

func (AwaitingUser) agentActivity() {}

// Dialog reports whether the agent waits at a permission or trust dialog,
// which only the user answers. Claude Code's countdown is one: it stands for
// two minutes, and what it asks is refused unless the user answers it.
func (a AwaitingUser) Dialog() bool {
	return a.Trust != "" || a.Blocker == detect.BlockerPermission
}

// Unknown means activity could not be determined as in-turn, at-prompt, or
// awaiting-user (e.g., no external signal, unrecognized OSC state, or quiet
// beyond MaxQuiet).
type Unknown struct {
	Why          string
	Unrecognized AgentState
	Box          detect.Box
	Source       SignalSource
}

func (Unknown) agentActivity() {}

// TurnPhase is whether an agent's hooks last reported a turn open or settled.
type TurnPhase string

const (
	TurnWorking TurnPhase = "working"
	TurnIdle    TurnPhase = "idle"
)

// TurnLedger is the incarnation-verified hook turn ledger snapshot for one agent.
type TurnLedger struct {
	Seq   uint64
	Phase TurnPhase
	At    time.Time
}

// ActivityEvidence is everything observed about an agent at one moment.
type ActivityEvidence struct {
	External ExternalSignal
	Turn     *TurnLedger // nil when absent or discarded on incarnation mismatch
	// Verdict is detect's judgement of the look: its box, dialog and status
	// override. Verdict.Screen is false when the screen was not captured.
	Verdict detect.Verdict
	Now     time.Time
}

// AssessActivity fuses ev under the harness's tuning into one orthogonal
// AgentActivity verdict. Screen and OSC facts arrive only as ev.Verdict.
func AssessActivity(tuning detect.Tuning, ev ActivityEvidence) AgentActivity {
	box := ev.Verdict.Box
	trust, trustText := "", ""
	if ev.Verdict.Dialog.Kind == detect.DialogTrust {
		trust, trustText = ev.Verdict.Dialog.Trust, ev.Verdict.Dialog.Text
	}
	selfDenying := ev.Verdict.Dialog.Kind == detect.DialogPermissionCountdown && ev.Verdict.Dialog.SelfDenying
	trustScreen := func(src SignalSource) AwaitingUser {
		return AwaitingUser{What: "a trust screen is up: " + trustText, Cause: AwaitTrust, Trust: trust, TrustText: trustText, Source: src}
	}
	countdown := func(src SignalSource) AwaitingUser {
		return AwaitingUser{What: "a permission countdown is on screen", Cause: AwaitCountdown, Kind: string(detect.BlockerPermission), Blocker: detect.BlockerPermission, SelfDenying: true, Source: src}
	}

	// 1. Claude job supervisor is authoritative when present.
	if ev.External.Source == SignalSupervisor {
		if ev.External.State == StateWorking {
			return InTurn{Since: ev.External.UpdatedAt, Backed: true, Source: SignalSupervisor}
		}
		if trust != "" {
			return trustScreen(SignalSupervisor)
		}
		if selfDenying {
			return countdown(SignalSupervisor)
		}
		return AtPrompt{Box: box, Source: SignalSupervisor, RawState: ev.External.State}
	}

	// 2. Modal OSC blocked outranks working and the turn ledger, except when
	// a status override of the harness's profile reads it as a passive banner
	// over the agent's own prompt; that normalizes to an at-rest signal.
	ext := ev.External
	if ext.State == StateBlocked {
		if ev.Verdict.Override == detect.OverrideAtRest {
			ext.State = StateIdle
			ext.Kind = ""
			ext.Msg = ""
		} else {
			what := "its status reports blocked"
			if ext.Kind != "" {
				what += " (" + ext.Kind + ")"
			}
			return AwaitingUser{
				What:        what,
				Cause:       AwaitStatus,
				Kind:        ext.Kind,
				Blocker:     ev.Verdict.Blocker,
				Trust:       trust,
				TrustText:   trustText,
				SelfDenying: selfDenying,
				Source:      ext.Source,
				Msg:         ext.Msg,
				ReportedAt:  ext.UpdatedAt,
			}
		}
	}

	// 3. A trust dialog or a self-denying permission countdown on screen
	// outranks working, idle, and absent status. The profiles suppress trust
	// dialogs over an empty box, so quoted transcript text above an empty
	// prompt never triggers this, and the countdown must be the bottom dialog.
	if trust != "" {
		return trustScreen(ext.Source)
	}
	if selfDenying {
		return countdown(ext.Source)
	}

	// 4. Hook turn ledger (when present for the live lease's incarnation).
	if ev.Turn != nil {
		switch ev.Turn.Phase {
		case TurnWorking:
			// An at-rest external signal strictly newer than Turn.At heals a
			// turn that ended without a Stop hook (e.g. Esc cancel).
			if ext.Present() && ext.State.AtRest() && !ext.UpdatedAt.IsZero() && ext.UpdatedAt.After(ev.Turn.At) {
				return AtPrompt{Box: box, Source: ext.Source, RawState: ext.State}
			}
			// A ledger-backed turn that stays quiet past Profile.MaxQuiet
			// degrades to Unknown so watchdog visibility is never silenced
			// indefinitely when a Stop hook was missed.
			if tuning.MaxQuiet > 0 && !ev.Now.IsZero() && !ev.Turn.At.IsZero() && ev.Now.Sub(ev.Turn.At) >= tuning.MaxQuiet {
				return Unknown{Why: string(WhyStaleQuiet), Box: box, Source: SignalTurnLedger}
			}
			return InTurn{Since: ev.Turn.At, Backed: true, Source: SignalTurnLedger}
		case TurnIdle:
			// For harnesses whose OSC working implies an active foreground turn
			// (Claude/Codex, never agy), a strictly newer working signal overrides
			// idle before the next hook writes working. A status that is only
			// the settled turn's background work opens no turn.
			if tuning.OSCWorkingIsTurn && !ev.Verdict.BackgroundWork && ext.Present() && ext.State == StateWorking && !ext.UpdatedAt.IsZero() && ext.UpdatedAt.After(ev.Turn.At) {
				return InTurn{Since: ext.UpdatedAt, Backed: false, Source: ext.Source}
			}
			raw := StateIdle
			if ext.Present() && ext.State.AtRest() {
				raw = ext.State
			}
			return AtPrompt{Box: box, Source: SignalTurnLedger, RawState: raw}
		}
	}

	// 5. Nil ledger: fall back to ExternalSignal with Backed=false.
	switch ext.State {
	case StateWorking:
		return InTurn{Since: ext.UpdatedAt, Backed: false, Source: ext.Source}
	case StateIdle, StateDone, StateError:
		return AtPrompt{Box: box, Source: ext.Source, RawState: ext.State}
	case StateAbsent:
		return Unknown{Why: "no_signal", Box: box, Source: ext.Source}
	default:
		return Unknown{
			Why:          "unknown_state:" + string(ext.State),
			Unrecognized: ext.State,
			Box:          box,
			Source:       ext.Source,
		}
	}
}

// ActivityObservationFrom projects an assessed AgentActivity onto the
// ActivityObservation consumed by Project (agent list and stream events),
// preserving backwards-compatible wire activity.state values.
func ActivityObservationFrom(act AgentActivity, at time.Time) *ActivityObservation {
	src := func(s SignalSource) string {
		if s == SignalNone {
			return string(SignalRexStatus)
		}
		return string(s)
	}
	switch a := act.(type) {
	case InTurn:
		return &ActivityObservation{State: StateWorking, Source: src(a.Source), At: at}
	case AtPrompt:
		st := a.RawState
		if st == StateAbsent {
			st = StateIdle
		}
		return &ActivityObservation{State: st, Source: src(a.Source), At: at}
	case AwaitingUser:
		kind := a.Kind
		if a.Cause == AwaitTrust {
			kind = TrustScreenKind
		}
		return &ActivityObservation{State: StateBlocked, Kind: kind, Source: src(a.Source), At: at}
	case Unknown:
		st := StateAbsent
		if a.Unrecognized != "" {
			st = a.Unrecognized
		}
		return &ActivityObservation{State: st, Source: src(a.Source), At: at}
	default:
		return &ActivityObservation{State: StateAbsent, Source: string(SignalRexStatus), At: at}
	}
}
