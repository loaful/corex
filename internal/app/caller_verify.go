package app

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/fault"
	"github.com/loaful/corex/internal/store"
)

// sessionVars are the variables each harness sets afresh in its tool shells,
// naming the session that runs the command: an inherited value is
// overwritten. REX_BLOCK there is inherited, so it names whichever pane
// started the process that hosts the session: for a Claude Code background
// job the supervisor's first terminal, for a command run by a nested agent
// the outer agent's pane.
var sessionVars = []struct {
	name string
	kind core.Kind
}{
	{"CLAUDE_CODE_SESSION_ID", core.Claude},
	{"CODEX_THREAD_ID", core.Codex},
	{"PI_SESSION_ID", core.Pi},
	{"ANTIGRAVITY_CONVERSATION_ID", core.Agy},
}

// envSession is one harness session variable set in a command's environment.
type envSession struct {
	envVar  string
	kind    core.Kind
	session string
}

// envSessions returns the harness session variables set in getenv, in
// sessionVars order.
func envSessions(getenv func(string) string) []envSession {
	var out []envSession
	for _, v := range sessionVars {
		if id := getenv(v.name); id != "" {
			out = append(out, envSession{envVar: v.name, kind: v.kind, session: id})
		}
	}
	return out
}

// sessionMatch pairs an envSession with the unique live agent record it named.
type sessionMatch struct {
	envSession
	rec agent
}

// envSessionMatches partitions every harness session variable set in getenv
// against live records in recs.
type envSessionMatches struct {
	matched   []sessionMatch // unique live agent matches, in sessionVars order
	unadopted []envSession   // set session variables matching no live agent
	ambiguous []envSession   // set session variables matching >1 live agents
}

// matchEnvSessions resolves every harness session variable set in getenv
// against live agents in recs: the agent whose current session it is, or
// else one whose process runs it as another adopted session (runsAs).
func matchEnvSessions(recs []agent, getenv func(string) string) envSessionMatches {
	var out envSessionMatches
	for _, s := range envSessions(getenv) {
		var hits []agent
		for _, a := range recs {
			if a.Live() && a.Kind == s.kind && a.Session() == s.session {
				hits = append(hits, a)
			}
		}
		if len(hits) == 0 {
			for _, a := range recs {
				if a.Live() && a.Kind == s.kind && a.runsAs(s.session) {
					hits = append(hits, a)
				}
			}
		}
		switch len(hits) {
		case 0:
			out.unadopted = append(out.unadopted, s)
		case 1:
			out.matched = append(out.matched, sessionMatch{envSession: s, rec: hits[0]})
		default:
			out.ambiguous = append(out.ambiguous, s)
		}
	}
	return out
}

// claudeJobStatus reports whether a matched agent session is a Claude Code
// background job and, if so, whether its Rex pane currently shows it.
type claudeJobStatus int

const (
	claudeJobNotBackground claudeJobStatus = iota
	claudeJobShown
	claudeJobNoRex
	claudeJobNotShown
)

// isClaudeBackgroundJob reports whether (kind, session) names a Claude Code
// background job in the supervisor roster. Non-Claude kinds return false.
func (e Env) isClaudeBackgroundJob(kind core.Kind, session string) (bool, error) {
	if kind != core.Claude || session == "" {
		return false, nil
	}
	_, isJob, err := e.claudeJob(session)
	return isJob, err
}

// verifyClaudeJobShown checks whether rec (when it is a Claude Code background
// job for session) is currently shown in its Rex pane. When e has no Rex client
// configured at all (store-only Env: both Rex and RexOn nil), it returns
// (claudeJobNoRex, ErrNoRexClient). When e has Rex configured but lacks a
// client for rec.Server, e.envOn's ErrNoRexClient error is returned with
// claudeJobNotBackground so callers preserve rex_unavailable.
func (e Env) verifyClaudeJobShown(ctx context.Context, rec agent, session string) (claudeJobStatus, error) {
	if rec.Kind != core.Claude || session == "" {
		return claudeJobNotBackground, nil
	}
	job, isJob, err := e.claudeJob(session)
	if err != nil {
		return claudeJobNotBackground, err
	}
	if !isJob {
		return claudeJobNotBackground, nil
	}
	if e.Rex == nil && e.RexOn == nil {
		return claudeJobNoRex, fault.New(fault.RexUnavailable, "%v: %q", ErrNoRexClient, rec.Server).WithCause(ErrNoRexClient)
	}
	on, err := e.envOn(rec.Server)
	if err != nil {
		return claudeJobNotBackground, err
	}
	if shown, err := on.showsJob(ctx, rec.BlockID, rec, job); err != nil || !shown {
		return claudeJobNotShown, nil
	}
	return claudeJobShown, nil
}

// checkLocalLeaseAncestry verifies from ancestors that this command runs under
// rec's live local process incarnation, returning nil when verified or
// *StaleLeaseError / *DuplicateSessionError when not. Callers handle remote or
// zero-PID leases before calling.
//
// When strictStart is true, a non-zero StartTime requires a readable matching
// start time (incarnationMatches / sameStartStrict); when false, an unreadable
// start time does not fail the match (sameStart).
func checkLocalLeaseAncestry(rec agent, session string, ancestors []proc, strictStart bool) error {
	hasAnc := slices.ContainsFunc(ancestors, func(p proc) bool { return p.PID == rec.pid() })
	startOK := sameStart(rec.lease.Incarnation)
	if strictStart {
		startOK = incarnationMatches(rec.lease.Incarnation)
	}
	if hasAnc && startOK {
		return nil
	}
	if reason, gone := incarnationGone(rec.Server, rec.lease.Incarnation); gone {
		return staleLeaseOf(session, rec, reason)
	}
	return duplicateOf(session, rec)
}

// incarnationMatches checks that inc still refers to the same process start
// time. StartTime == 0 (when unreadable at adoption or in synthetic test
// leases) matches by PID alone, consistent with store.Incarnation.Same.
func incarnationMatches(inc store.Incarnation) bool {
	if inc.StartTime == 0 {
		return true
	}
	return sameStartStrict(inc)
}

// attachStaleLeaseDetails adds stale-lease metadata to a refusal fault.
func attachStaleLeaseDetails(f *fault.Error, stale *StaleLeaseError) *fault.Error {
	f = f.WithCause(errors.Join(ErrRefused, stale)).With("stale_lease", true)
	if stale.RexSession != "" {
		f = f.With("lease_session", stale.RexSession)
	}
	return f
}

// sameLiveLease reports whether cur still holds the exact live placed lease
// previously verified as prev (same placement, epoch, incarnation, active start
// time, and — when session is non-empty — conversation session).
func sameLiveLease(cur, prev agent, session string) bool {
	if !cur.Live() || !placed(cur) {
		return false
	}
	if cur.Place != prev.Place || cur.lease.Epoch != prev.lease.Epoch {
		return false
	}
	if !cur.lease.Incarnation.Same(prev.lease.Incarnation) || !incarnationMatches(cur.lease.Incarnation) {
		return false
	}
	return session == "" || cur.runsAs(session)
}

// nearestInAncestors picks the record in recs whose agent process appears
// nearest to this command in ancestors (this process first).
func nearestInAncestors(recs []agent, ancestors []proc) (agent, error) {
	for _, p := range ancestors {
		if i := slices.IndexFunc(recs, func(r agent) bool { return r.pid() == p.PID }); i >= 0 {
			return recs[i], nil
		}
	}
	handles := make([]string, len(recs))
	for i, r := range recs {
		handles[i] = string(r.Handle)
	}
	return agent{}, fmt.Errorf("this command's environment names the sessions of %v, and it descends from none of their agents", handles)
}

// liveAgentAncestors returns the distinct live records in recs whose recorded
// agent PID (> 1) appears in ancestors, ordered nearest-first. When localOnly
// is true, only records on a local Rex server are included. When exclude is
// non-empty, that handle is omitted.
func liveAgentAncestors(ancestors []proc, recs []agent, localOnly bool, exclude core.Handle) []agent {
	var out []agent
	for _, p := range ancestors {
		for _, a := range recs {
			if !a.Live() || a.pid() <= 1 || a.pid() != p.PID {
				continue
			}
			if exclude != "" && a.Handle == exclude {
				continue
			}
			if localOnly && !localServer(a.Server) {
				continue
			}
			if slices.ContainsFunc(out, func(o agent) bool { return o.Handle == a.Handle }) {
				continue
			}
			out = append(out, a)
		}
	}
	return out
}

// nestedHarness reports a harness process between this command and rec's agent
// process in ancestors: a nested agent rec started (`codex exec` under a
// Claude lead, or a second Codex in a Codex worker's tool shell), which is
// not rec. Only a direct native binary of rec's own kind right below rec's
// script-runtime launcher, with no shell or other harness between them, is
// rec's (a launcher-hosted Codex records its node launcher, with the codex
// binary right below it), as runsUnder draws the same line.
func nestedHarness(ancestors []proc, rec agent) (proc, core.Kind, bool) {
	idx := slices.IndexFunc(ancestors, func(p proc) bool { return p.PID == rec.pid() })
	if idx <= 1 {
		return proc{}, "", false
	}
	_, recIsRuntime := runtimeProcName(ancestors[idx])
	for i := 1; i < idx; i++ {
		kind, ok := harnessKind(ancestors[i])
		if !ok {
			continue
		}
		launcher := kind == rec.Kind &&
			rec.Kind != core.Agy &&
			recIsRuntime &&
			isNativeLauncherChild(ancestors[i], kind) &&
			!slices.ContainsFunc(ancestors[i+1:idx], func(p proc) bool {
				return isShell(p.Name) || harnessProcess(p)
			})
		if !launcher {
			return ancestors[i], kind, true
		}
	}
	return proc{}, "", false
}

// isNativeLauncherChild reports whether p is positively a native binary of
// kind launched directly by a script-runtime parent (for example npm's
// `node .../codex.js` exec'ing the native `codex` binary). A script runtime
// whose comm or argv[0] was overwritten via process.title (such as Linux Node
// setting comm="codex" and argv=["codex"] with /proc/<pid>/exe -> node) is
// rejected. When argv was collected (Linux /proc/<pid>/cmdline) or executable
// inspection failed, require positive non-runtime executable evidence matching
// kind rather than trusting comm/argv[0] alone.
func isNativeLauncherChild(p proc, kind core.Kind) bool {
	if p.ExeUnreadable {
		return false
	}
	if _, isRuntime := runtimeProcName(p); isRuntime {
		return false
	}
	if strings.TrimPrefix(p.Name, "-") != string(kind) {
		return false
	}
	if p.Exe != "" {
		return procExeBase(p.Exe) == string(kind)
	}
	// macOS collects Args only for runtime processes (where runtimeProcName
	// is true above); a native binary there has Args == nil and immutable
	// P_comm. If Args is populated without Exe, we lack positive native
	// executable evidence.
	return len(p.Args) == 0
}
