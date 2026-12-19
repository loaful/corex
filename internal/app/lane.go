package app

import (
	"fmt"

	"github.com/loaful/corex/internal/core"
)

// An Epic's agents work in the delegated lane (Claim C23): every agent its
// session launches or resumes, other than a personal agent, carries
// ME_LANE=delegated in its own command's environment, so its shell tools
// stage outward writes for the human instead of sending them. Panes Rex
// creates do not inherit the adapter's environment, so the marker always
// goes in the argv's env prefix. The adapter never sets, clears, or reads it
// for a personal agent, nor changes its own process environment: a personal
// agent that inherited the marker keeps it, and its lane stays personal
// (laneOf), since the environment never claims personal.
//
// The lane answers who does the work: personal is the user or their
// personal agent; delegated is an Epic, a consult, a timer, or any other
// background run. It is orthogonal to how far a grant lets the work go.

// LaneEnv marks an agent's shells as working in the delegated lane. The
// adapter writes only LaneDelegated; any non-empty value counts as
// delegated wherever corex reads it, so a misspelled one (ME_LANE=1) is
// delegated too.
const LaneEnv = "ME_LANE"

// The lanes `corex agent env` reports.
const (
	LanePersonal  = "personal"
	LaneDelegated = "delegated"
)

// withLaneEnv adds LaneEnv=delegated to cmd's env prefix, which cmd has
// (withLaunchEnv), so the program stays the first word after the
// assignments.
func withLaneEnv(cmd []string) []string {
	if len(cmd) == 0 || cmd[0] != "env" {
		return append([]string{"env", LaneEnv + "=" + LaneDelegated}, cmd...)
	}
	return append([]string{"env", LaneEnv + "=" + LaneDelegated}, cmd[1:]...)
}

// laneMarker is the assignment that puts this run in the delegated lane
// (LaneEnv with its value as set), "" when the environment carries none.
// LaneEnv is the only delegated marker corex reads.
func laneMarker(getenv func(string) string) string {
	if v := getenv(LaneEnv); v != "" {
		return LaneEnv + "=" + v
	}
	return ""
}

// laneOf is the lane of an agent of role whose record bit is delegated, for
// a command whose environment getenv reads (nil for none): a personal agent
// with the bit unset is personal whatever it inherited; any other role, or
// the bit, is delegated; an agent of no role is delegated when the
// environment carries the marker, personal otherwise.
func laneOf(role string, delegated bool, getenv func(string) string) string {
	switch {
	case delegated, role != "" && role != core.PersonalRole:
		return LaneDelegated
	case role == "" && getenv != nil && laneMarker(getenv) != "":
		return LaneDelegated
	}
	return LanePersonal
}

// launchDelegated reports whether an agent of role launched or resumed in
// session by caller works in the delegated lane: never a personal agent;
// otherwise when the session's Epic policy says so, or the caller or the
// departed agent (nil for a start) is delegated. An unreadable policy is an
// error, never a personal-lane launch.
func (e Env) launchDelegated(session, role string, caller agent, departed *agent) (bool, error) {
	if role == core.PersonalRole {
		return false, nil
	}
	if caller.Delegated || departed != nil && departed.Delegated {
		return true, nil
	}
	p, _, err := e.Store.SessionPolicy(session)
	if err != nil {
		return false, fmt.Errorf("read the policy of session %s: %w", session, err)
	}
	return p.Epic() && p.Delegated, nil
}

// adoptDelegated reports whether an agent of role, being adopted in
// session, works in the delegated lane: never a personal agent; otherwise
// when its hook's environment carries the marker (in), the handle was
// delegated before (was), or the session's Epic policy says so.
func (e Env) adoptDelegated(role, session string, in HookInput, was bool) (bool, error) {
	if role == core.PersonalRole {
		return false, nil
	}
	if in.Delegated || was {
		return true, nil
	}
	p, _, err := e.Store.SessionPolicy(session)
	if err != nil {
		return false, fmt.Errorf("read the policy of session %s: %w", session, err)
	}
	return p.Epic() && p.Delegated, nil
}
