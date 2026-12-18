package app

import (
	"errors"
	"fmt"

	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/fault"
	"github.com/loaful/corex/internal/fsutil"
	"github.com/loaful/corex/internal/hub"
	"github.com/loaful/corex/internal/store"
)

// HubDirs resolves the user's Hub directories (internal/hub): ME_HUB, then
// config.toml hub_dirs, then $HOME/me, each canonical. An Env without
// Getenv (a test's) has none.
func (e Env) HubDirs() ([]hub.Dir, error) {
	if e.Getenv == nil {
		return nil, nil
	}
	return hub.Dirs(e.Getenv)
}

// OperatorHubDirs resolves the operator-authorized Hub directories for
// personal-role admission without consulting the invoking command's
// environment (ME_HUB, XDG_CONFIG_HOME, or HOME).
func (e Env) OperatorHubDirs() ([]hub.Dir, error) {
	return e.operatorHubDirs()
}

// admitPersonalHub resolves the operator-configured Hub directory that admits
// a personal agent working in cwd on server, without trusting caller-controlled
// environment variables and without falling back to the first Hub directory.
// When sessionHub is non-empty (the session already has a Hub policy), it
// checks that exact configured Hub explicitly so a nested Hub listed after its
// parent in hub_dirs stays admitted while disjoint Hubs are refused.
func (e Env) admitPersonalHub(server, cwd string, sessionHub core.HubKey) (key core.HubKey, in bool, err error) {
	dirs, err := e.operatorHubDirs()
	if err != nil || len(dirs) == 0 {
		return "", false, err
	}
	if sessionHub != "" {
		for _, d := range dirs {
			if core.NewHubKey(server, d.Path) == sessionHub {
				if fsutil.SameOrWithin(cwd, d.Path) {
					return sessionHub, true, nil
				}
				return "", false, nil
			}
		}
		return "", false, nil
	}
	for _, d := range dirs {
		if fsutil.SameOrWithin(cwd, d.Path) {
			return core.NewHubKey(server, d.Path), true, nil
		}
	}
	return "", false, nil
}

// hubOf is the Hub a personal agent working in cwd on server belongs to:
// the Hub directory cwd is in (symlinks resolved, so a repository linked
// under the Hub is not in it), else the first Hub directory; in is whether
// cwd is inside one. With no Hub directory at all the key is "": the agent
// is a personal agent of no Hub, whose links stay keyed by its session.
func (e Env) hubOf(server, cwd string) (key core.HubKey, in bool, err error) {
	dirs, err := e.HubDirs()
	if err != nil || len(dirs) == 0 {
		return "", false, err
	}
	for _, d := range dirs {
		if fsutil.SameOrWithin(cwd, d.Path) {
			return core.NewHubKey(server, d.Path), true, nil
		}
	}
	return core.NewHubKey(server, dirs[0].Path), false, nil
}

// defaultHubDir is the Hub directory a command outside Rex reads when it
// names none: the first resolved one; "" when there is none.
func (e Env) defaultHubDir() (string, error) {
	dirs, err := e.HubDirs()
	if err != nil || len(dirs) == 0 {
		return "", err
	}
	return dirs[0].Path, nil
}

// sessionFacts is what admission reads of session (core.SessionFacts),
// leaving out the agent self, with the session's policy. An agent counts
// only when it is in session on session's own server; the policy and crew
// are kept by session id, which Rex mints unique. The caller holds
// LockLifecycle so the facts stand until it acts on them.
func (e Env) sessionFacts(session core.SessionKey, recs []agent, self core.Handle) (core.SessionFacts, store.SessionPolicy, error) {
	var f core.SessionFacts
	if session.SessionID == "" {
		return f, store.SessionPolicy{}, nil
	}
	p, _, err := e.Store.SessionPolicy(session.SessionID)
	if err != nil {
		return f, p, err
	}
	f.Policy = p.Host()
	if _, f.Crew, err = e.Store.SessionCrew(session.SessionID); err != nil {
		return f, p, err
	}
	for _, r := range recs {
		if !r.Live() || r.Handle == self || r.sessionKey() != session {
			continue
		}
		f.Count(r.Role)
	}
	return f, p, nil
}

// withSelf is f with the live agent of role counted in.
func withSelf(f core.SessionFacts, role string) core.SessionFacts {
	f.Count(role)
	return f
}

// admissionRefused is the guard refusal of an agent from (its role, ""
// for a new one) taking role to in a session with facts f (the agent itself
// counted in, so a session it already mixes reports the conflict).
func admissionRefused(f core.SessionFacts, h core.Handle, from, to, reason string) *fault.Error {
	var msg string
	switch reason {
	case core.ReasonRoleLocked:
		msg = fmt.Sprintf("%s is a %s agent, and that role is for good: it never becomes %q", h, from, to)
	case core.ReasonSessionPure:
		msg = "this Rex session is a Hub, for personal agents only; multi-agent work opens an Epic"
	case core.ReasonNoPersonal:
		msg = "this Rex session is an Epic's (its policy, its crew, or a live worker), and a personal agent lives only in a Hub session"
	case core.ReasonPlainSession:
		// The v2 reason of a personal agent refused for what runs beside it
		// stays epic_session_no_personal, as before RoleNone told a plain
		// agent from a worker; only the message says which.
		msg = "an agent of no role runs in this Rex session, and a personal agent lives only in a Hub session"
		reason = core.ReasonNoPersonal
	}
	err := fault.New(fault.GuardDenied, "%s", msg).WithCause(ErrRefused).With("reason", reason)
	if f.Conflict() {
		err.With("policy_conflict", true)
	}
	if reason == core.ReasonSessionPure {
		err.WithNext(`corex epic open <name> --cwd <dir> --asked "<the user's words>"`).
			WithHint("a question the user wants to watch in a pane beside the personal agent is a consult: " + core.ConsultOpenCommand + " (L2); an Epic (L3) is for multi-agent work")
	}
	return err
}

// warnConflict reports a session admission found both a Hub's and an
// Epic's: it admits nothing new and changes no role until it is one again,
// and nothing in it is killed or changed.
func warnConflict(session string, f core.SessionFacts) {
	if f.Conflict() {
		fmt.Fprintf(Diagnostics, "policy_conflict: Rex session %s holds personal agents beside other agents; it admits no new agent and no role change until it is one or the other\n", session)
	}
}

// ensureHubPolicy records session as a Hub's, the caller holding
// LockLifecycle, unless it has a policy: the first personal agent a session
// adopts makes it a Hub session, which it stays after that agent leaves.
func (e Env) ensureHubPolicy(session, server string, key core.HubKey, by core.Handle) error {
	if session == "" {
		return nil
	}
	if _, ok, err := e.Store.SessionPolicy(session); err != nil || ok {
		return err
	}
	return e.Store.PutSessionPolicy(store.SessionPolicy{Kind: store.PolicyHub, SessionID: session, Server: server, HubKey: key, CreatedBy: by, CreatedAt: e.Now().UTC()})
}

// hubOfSession is the Hub of session's policy; "" when it is no Hub's.
func (e Env) hubOfSession(session string) (core.HubKey, error) {
	p, ok, err := e.Store.SessionPolicy(session)
	if err != nil || !ok || !p.Hub() {
		return "", err
	}
	return p.HubKey, nil
}

// ErrHubRefused is an adoption refused because the session is a Hub's (or
// an Epic's, for a personal agent): the agent gets no identity, mailbox, or
// lease, and is told why (HubRefusal.Notice).
var ErrHubRefused = errors.New("refused admission to this Rex session")

// HubRefusal is an adoption admission refused, with the notice its hook
// replies.
type HubRefusal struct {
	Reason string
	Notice string
}

func (r *HubRefusal) Error() string { return ErrHubRefused.Error() + ": " + r.Reason }
func (r *HubRefusal) Unwrap() error { return ErrHubRefused }

// refusedHub reports err's admission refusal and logs it: the refused pane's
// hooks run with no identity, and hooks.log is where the user finds why.
func refusedHub(err error) (*HubRefusal, bool) {
	var hr *HubRefusal
	if !errors.As(err, &hr) {
		return nil, false
	}
	fmt.Fprintf(Diagnostics, "%v\n", hr)
	return hr, true
}
