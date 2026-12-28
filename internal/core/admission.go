package core

import (
	"fmt"
	"strings"
)

// Admission (Claim C25): a Rex session is a Hub's or an Epic's, never both.
// A session with a Hub policy or a live personal agent holds only personal
// agents; a personal agent lives only in such a session. Adoption, join, and
// summon all ask AdmitRole, under the lifecycle lock, before anything
// changes. It is the adapter's admission policy, not an OS sandbox.

// Reasons an admission refuses (details.reason of a guard_denied refusal).
const (
	// ReasonRoleLocked: a personal agent never takes another role (a one-way
	// lock).
	ReasonRoleLocked = "personal_role_locked"
	// ReasonSessionPure: a Hub session holds personal agents only; work
	// for other agents opens an Epic.
	ReasonSessionPure = "personal_session_pure"
	// ReasonNoPersonal: an Epic session (its policy, crew, or a live worker)
	// holds no personal agent.
	ReasonNoPersonal = "epic_session_no_personal"
	// ReasonConsultLaunchOnly: a consultant is admitted only from its
	// launch receipt, in a Hub session; a label or a join never makes one.
	ReasonConsultLaunchOnly = "consultant_launch_only"
	// ReasonPlainSession: a session where a plain agent (RoleNone) runs, and
	// no Epic's policy or crew, holds no personal agent beside it (OWL-36).
	// An adoption's refusal names it (hooks.log); agent join reports it as
	// ReasonNoPersonal, the v2 reason it had before.
	ReasonPlainSession = "plain_session_no_personal"
	// ReasonPersonalOutsideHub: taking the personal role requires working
	// inside a configured Hub directory (config.toml hub_dirs or ~/me), not
	// outside or via caller-controlled ME_HUB.
	ReasonPersonalOutsideHub = "personal_outside_hub"
)

// RoleNone is the role of an agent that no label, summon, or record gives
// one: a plain agent. It is an admission classification only
// (SessionFacts.Plain): RoleCaps(RoleNone) is an ordinary crew member's row
// for every other question (Crew, StartsPeers, supervision, the gateway).
const RoleNone = ""

// HostMode is what a Rex session's recorded policy makes it: a Hub's, an
// Epic's, or neither (no policy recorded yet). It is resolved once, from the
// policy alone; what the session's live agents make it is SessionFacts.Live.
type HostMode uint8

const (
	HostNone HostMode = iota
	HostHub
	HostEpic
)

// SessionFacts is what admission reads of one Rex session, leaving out the
// agent being admitted.
type SessionFacts struct {
	Policy HostMode // what the session's recorded policy makes it
	Crew   bool     // the session works as a crew
	// Live is the placements its live agents of a role hold
	// (RoleCaps(role).Standing).
	Live Standings
	// Plain: a live agent of no role (RoleNone) is in the session. It is
	// neither the Hub's nor an Epic's, and it keeps a personal agent out.
	Plain bool
}

// Count adds a live agent of role to f.
func (f *SessionFacts) Count(role string) {
	if role == RoleNone {
		f.Plain = true
		return
	}
	f.Live.Add(RoleCaps(role).Standing)
}

// Hub reports whether the session is a Hub's: its policy says so, or a
// personal agent lives in it.
func (f SessionFacts) Hub() bool { return f.Policy == HostHub || f.Live.Has(StandPersonal) }

// Epic reports whether the session is an Epic's for a personal agent's
// admission: its policy, its crew, or a live crew member says so.
func (f SessionFacts) Epic() bool { return f.Policy == HostEpic || f.Crew || f.Live.Has(StandCrew) }

// Conflict reports a session that is both a Hub's and something else (an
// Epic's, or one a plain agent runs in): one mixed before admission was
// enforced. It admits nothing new and changes no role; nothing in it is
// killed or changed.
func (f SessionFacts) Conflict() bool {
	return f.Hub() && (f.Epic() || f.Plain)
}

// AdmitRole decides whether an agent whose role is from ("" for none, or a
// new agent) may hold role to in a session with facts f, on its record, its
// pane label, a role join, or a summon: "" admits it, otherwise the reason
// it is refused. A consultant is never admitted so (AdmitConsultant is its
// one way in), and a personal agent and a consultant never take another
// role.
func AdmitRole(f SessionFacts, from, to string) string {
	switch {
	case roleLocked(from) && ClassOf(to) != ClassOf(from):
		return ReasonRoleLocked
	case to == ConsultantRole && f.Hub():
		return ReasonSessionPure
	case to == ConsultantRole:
		return ReasonConsultLaunchOnly
	case IsPersonal(to) && f.Epic():
		return ReasonNoPersonal
	case IsPersonal(to) && f.Plain:
		return ReasonPlainSession
	case !IsPersonal(to) && f.Hub():
		return ReasonSessionPure
	}
	return ""
}

// AdmitConsultant decides whether an agent whose role is from ("" for a new
// one) is admitted as the consultant whose open launch receipt its adoption
// matched, in the session the receipt names, with facts f: only in a Hub
// session that is not mixed.
func AdmitConsultant(f SessionFacts, from string) string {
	switch {
	case from != "" && from != ConsultantRole:
		return ReasonRoleLocked
	case !f.Hub() || f.Conflict():
		return ReasonSessionPure
	}
	return ""
}

// roleLocked reports whether an agent of role keeps it for good.
func roleLocked(role string) bool {
	return IsPersonal(role) || role == ConsultantRole
}

// IntendedRole resolves the role an arriving agent means to hold, before
// admission (AdmitRole) decides whether its session may hold it: role, the
// one its record or pane label gives it, else personal when nothing launched
// it for another purpose (no summon, not delegated), the session is no
// Epic's by its policy or crew (an Epic opened in the Hub stays an Epic), and
// it works in a Hub directory or the session is a Hub's already. The
// session's live agents never change what it intends: a plain agent or a
// worker running there makes admission refuse it, not demote it (OWL-36).
func IntendedRole(f SessionFacts, role string, summoned, delegated, inHub bool) string {
	if role == RoleNone && !summoned && !delegated && f.Policy != HostEpic && !f.Crew && (inHub || f.Hub()) {
		return PersonalRole
	}
	return role
}

// HubRefusalNotice is what an agent refused admission to a Hub session is
// told instead of an identity.
const HubRefusalNotice = "AMQ: this Rex session is a Hub, for personal agents only, so this agent got no AMQ identity, mailbox, or lease. A question to watch in a pane beside the personal agent is a consult: `corex consult open <name> --cwd <dir> --asked \"<the user's words>\"` (L2); multi-agent work opens an Epic: `corex epic open <name> --cwd <dir> --asked \"<the user's words>\"` (L3)."

// Blocker is a live agent whose presence refuses an arriving agent the
// personal role it intends, in a session of no Epic policy or crew: a plain
// agent (ReasonPlainSession) or a worker (ReasonNoPersonal). Window is the
// Rex window its block is in; Alone reports that its block is the only one
// of that window as Rex listed the session (false when Rex could not say).
type Blocker struct {
	Handle Handle
	Role   string
	Window string
	Alone  bool
}

// PersonalRefusalNotice is what an agent refused the personal role beside
// blockers in session (on Rex server) is told instead of an identity: who
// blocks it and where. When the one blocker is a plain agent alone in its
// window, moving that window to a session of its own frees this one, and the
// notice gives the two commands (the operator runs them; the adapter moves
// nothing, and a move keeps the window's blocks and their agents running).
// Otherwise a move would carry another pane or a crew along, and the agent
// is told to start in a Rex session of its own.
func PersonalRefusalNotice(server, session string, blockers []Blocker) string {
	var b strings.Builder
	b.WriteString("AMQ: this agent would be the user's personal agent, but Rex session " + session + " on " + server + " already runs ")
	for i, x := range blockers {
		if i > 0 {
			b.WriteString(", ")
		}
		what := "a plain agent"
		if x.Role != RoleNone {
			what = "a " + x.Role
		}
		window := x.Window
		if window == "" {
			window = "an unknown window"
		}
		fmt.Fprintf(&b, "%s (%s, in %s)", x.Handle, what, window)
	}
	b.WriteString(", and a personal agent's session holds personal agents only, so this agent got no AMQ identity, mailbox, or lease.")
	if len(blockers) == 1 && blockers[0].Role == RoleNone && blockers[0].Alone && blockers[0].Window != "" {
		srv := ShellWord(server)
		fmt.Fprintf(&b, " To give this session to the personal agent, move that window to a session of its own: `rex -S %s session new` prints the new session's id, then `rex -S %s window move -s %s %s --to <new session>`. This agent is admitted at its next prompt, with no restart.", srv, srv, ShellWord(session), ShellWord(blockers[0].Window))
		return b.String()
	}
	b.WriteString(" Start the personal agent in a Rex session of its own, in the Hub directory.")
	return b.String()
}

// ShellWord is s as one POSIX shell word: as it is when every character is
// one a shell keeps, else single-quoted. zsh reads a leading = as the path of
// a command.
func ShellWord(s string) string {
	if s != "" && s[0] != '=' && strings.IndexFunc(s, func(r rune) bool {
		return !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || strings.ContainsRune("-_.:@+=,", r))
	}) < 0 {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// ObligationNotice is the start-notice line for n (> 0) Epics linked to a
// personal agent's Hub whose hand-back waits for it; "" for none.
func ObligationNotice(n int) string {
	switch {
	case n <= 0:
		return ""
	case n == 1:
		return "1 linked Epic has a pending hand-back: `corex epic list`."
	}
	return fmt.Sprintf("%d linked Epics have pending hand-backs: `corex epic list`.", n)
}

// UnownedNotice is the start-notice line for n (> 0) Epics of a personal
// agent's Hub that wait with no live owner; "" for none.
func UnownedNotice(n int) string {
	switch {
	case n <= 0:
		return ""
	case n == 1:
		return "1 Epic waits with no owner: `corex hub take` names it, and `corex hub take <session_id>` makes it yours."
	}
	return fmt.Sprintf("%d Epics wait with no owner: `corex hub take` lists them, and `corex hub take <session_id>` makes one yours.", n)
}
