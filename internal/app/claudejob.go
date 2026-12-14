package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/rex"
)

// A Claude Code background session ("agent view", code.claude.com/docs/en/
// agent-view.md) runs under Claude Code's supervisor, which the first terminal
// that needed it started. Every session it hosts inherits that terminal's
// environment, so REX_BLOCK and REX_SESSION name the starting terminal's pane,
// not the one showing the session; and a terminal client can switch the
// session it shows in agent view. The pane showing a job is the one whose
// terminal title is the job's name (docs/research/claude-background-sessions.md).

// claudeJob is a background session: its short id, current name, and
// state ("working", or at rest: "done", "blocked" waiting for the user's
// reply, "failed", "stopped"; observed in ~/.claude/jobs/*/state.json).
type claudeJob struct {
	Short, Name, State string
}

// claudeJob reports whether session runs under Claude Code's supervisor,
// from the supervisor's roster (~/.claude/daemon/roster.json, documented as
// the list of running background sessions), and the job's current name
// (~/.claude/jobs/<id>/state.json), which follows a rename.
func (e Env) claudeJob(session string) (claudeJob, bool, error) {
	if session == "" || e.ClaudeDir == "" {
		return claudeJob{}, false, nil
	}
	b, err := os.ReadFile(filepath.Join(e.ClaudeDir, "daemon", "roster.json"))
	if errors.Is(err, fs.ErrNotExist) {
		return claudeJob{}, false, nil
	}
	if err != nil {
		return claudeJob{}, false, err
	}
	var roster struct {
		Workers map[string]struct {
			SessionID string `json:"sessionId"`
		} `json:"workers"`
	}
	if err := json.Unmarshal(b, &roster); err != nil {
		return claudeJob{}, false, fmt.Errorf("read Claude Code's supervisor roster: %w", err)
	}
	for short, w := range roster.Workers {
		if w.SessionID != session {
			continue
		}
		job := claudeJob{Short: short}
		b, err := os.ReadFile(filepath.Join(e.ClaudeDir, "jobs", short, "state.json"))
		if err != nil {
			return job, true, err
		}
		var state struct {
			Name  string `json:"name"`
			State string `json:"state"`
		}
		if err := json.Unmarshal(b, &state); err != nil {
			return job, true, fmt.Errorf("read the state of job %s: %w", short, err)
		}
		job.Name, job.State = state.Name, state.State
		return job, true, nil
	}
	return claudeJob{}, false, nil
}

// ErrJobNotShown: no pane, or more than one, shows the job by its title. The
// job has no pane until one does, and its inherited Rex location names
// another pane.
var ErrJobNotShown = errors.New("no single Rex pane shows this Claude Code background session")

// titleNames is the binding invariant for Claude Code panes: a pane shows an
// agent when its terminal title, without its state glyph, names it. Once
// adopted, the agent's title is its pane label (syncTitle), whose handle
// names it whatever task the harness last drew; before that, a background
// job's title is its current name. Which Claude Code path wrote which file
// does not matter: either counts.
func titleNames(title string, rec agent, job claudeJob) bool {
	t := core.ShownTitle(title)
	return t != "" && (core.TitleNamesHandle(t, rec.Handle) || job.Name != "" && t == core.ShownTitle(job.Name))
}

// showsJob reports whether block's foreground is a Claude Code terminal
// client whose title names the job (and rec, its record, if it has one).
func (e Env) showsJob(ctx context.Context, block string, rec agent, job claudeJob) (bool, error) {
	fg, ok, err := e.Rex.Foreground(ctx, block)
	if err != nil {
		return false, err
	}
	return e.showsJobWith(ctx, block, fg, ok, rec, job)
}

// showsJobWith is showsJob for a caller that has read block's foreground.
func (e Env) showsJobWith(ctx context.Context, block string, fg rex.Process, ok bool, rec agent, job claudeJob) (bool, error) {
	if !ok || fg.Name != "claude" {
		return false, nil
	}
	title, err := e.Rex.Title(ctx, block)
	if err != nil {
		return false, err
	}
	return titleNames(title, rec, job), nil
}

// locateJob finds the one block that shows the job. Every block of every
// session is asked, so this is for hooks that run once a turn, not for every
// tool call. Only a block whose foreground is a Claude Code client can match,
// so a shell or an editor with the same title never does.
func (e Env) locateJob(ctx context.Context, rec agent, job claudeJob) (string, error) {
	sessions, err := e.Rex.ListSessions(ctx)
	if err != nil {
		return "", err
	}
	var found []string
	for _, s := range sessions {
		blocks, err := e.Rex.ListBlocks(ctx, s)
		if err != nil {
			return "", err
		}
		for _, b := range blocks {
			if shown, err := e.showsJob(ctx, b.ID, rec, job); err == nil && shown {
				found = append(found, b.ID)
			}
		}
	}
	if len(found) != 1 {
		return "", ErrJobNotShown
	}
	return found[0], nil
}

// namesAnother reports whether title names a Claude conversation other than
// rec's: a background job by its current name, or another record by its
// handle.
func (e Env) namesAnother(title string, rec agent) (bool, error) {
	names, err := e.jobNames()
	if err != nil {
		return false, err
	}
	if names[core.ShownTitle(title)] {
		return true, nil
	}
	recs, err := e.agents()
	if err != nil {
		return false, err
	}
	for _, r := range recs {
		// A departed record counts too: a job whose pane closed keeps running.
		if r.Kind == core.Claude && r.Handle != rec.Handle && core.TitleNamesHandle(title, r.Handle) {
			return true, nil
		}
	}
	return false, nil
}

// jobNames are the current names of every background session the supervisor
// runs: a terminal client titled with one of them shows that session.
func (e Env) jobNames() (map[string]bool, error) {
	names := map[string]bool{}
	if e.ClaudeDir == "" {
		return names, nil
	}
	b, err := os.ReadFile(filepath.Join(e.ClaudeDir, "daemon", "roster.json"))
	if errors.Is(err, fs.ErrNotExist) {
		return names, nil
	}
	if err != nil {
		return nil, err
	}
	var roster struct {
		Workers map[string]struct {
			SessionID string `json:"sessionId"`
		} `json:"workers"`
	}
	if err := json.Unmarshal(b, &roster); err != nil {
		return nil, err
	}
	for _, w := range roster.Workers {
		if job, ok, err := e.claudeJob(w.SessionID); err == nil && ok && job.Name != "" {
			names[core.ShownTitle(job.Name)] = true
		}
	}
	return names, nil
}

// claudeBinding fills in what a Claude Code record's pane title says. A
// terminal session's process stays its pane's foreground after it moved its
// conversation to the background (`←`), so a matching pid alone proves
// nothing: agent view in the title means the conversation left the pane, and
// another job's name means the pane shows that job. A background job is never
// its pane's foreground; the title alone says whether the pane shows it.
func (e Env) claudeBinding(ctx context.Context, rec agent, b *core.Binding) error {
	title, err := e.Rex.Title(ctx, rec.BlockID)
	if err != nil {
		return err
	}
	job, isJob, err := e.claudeJob(rec.Session())
	if err != nil {
		return err
	}
	if b.ForegroundPID == b.RecordPID {
		// A terminal session's process that shows agent view, or another
		// conversation, is a client now: its own conversation moved to the
		// background for good (`←`), and it departs.
		switch {
		case core.AgentViewTitle(title):
			b.LeftPane = true
		case !titleNames(title, rec, job):
			other, err := e.namesAnother(title, rec)
			if err != nil {
				return err
			}
			b.LeftPane = other
		}
		return nil
	}
	if isJob && !b.AgentGone {
		b.JobShown, err = e.showsJob(ctx, rec.BlockID, rec, job)
	}
	return err
}

// liveRecordOf is the live record of session, the identity a background
// job's tool shell has when its inherited REX_BLOCK names another pane.
// Leases are read first (matching Env.agents and Env.agentIn): every writer
// creates an identity before its lease and removes a lease before its
// identity, so a lock-free reader never sees a lease without an identity.
func (e Env) liveRecordOf(kind core.Kind, session string) (agent, bool, error) {
	if session == "" {
		return agent{}, false, nil
	}
	leases, err := e.Store.Leases()
	if err != nil {
		return agent{}, false, err
	}
	var match agent
	var matched bool
	for i := range leases {
		l := leases[i]
		id, ok, err := e.Store.IdentityOf(l.Handle)
		if err != nil {
			return agent{}, false, err
		}
		if !ok {
			return agent{}, false, fmt.Errorf("the lease of %s has no identity", l.Handle)
		}
		if !matched && id.Kind == kind && id.Session() == session {
			match = newAgent(id, &leases[i])
			matched = true
		}
	}
	return match, matched, nil
}

// jobLocation is where the agent of a Claude hook is, and whether it is a
// background job (in.Job). A terminal session is at loc, its REX_BLOCK. A job
// is in the block of its live record while that block shows it; hooks that
// run once a turn check that and otherwise look for the block that does,
// where the job is then adopted again. shown is false when no block is known,
// and the hook then does nothing: REX_BLOCK names another agent's pane.
// SessionEnd finds the record by session first: the supervisor may have
// dropped the job from its roster already. It goes there only from the
// record's own process (endsOwnLease): another pane that resumed the same
// conversation was refused a lease, and its end ends nothing of the
// incumbent's. A roster that
// cannot be read leaves loc as it was, and is reported.
func (e Env) jobLocation(ctx context.Context, event string, loc Location, in HookInput) (Location, HookInput, bool) {
	job, isJob, err := e.claudeJob(in.SessionID)
	if err != nil {
		fmt.Fprintf(Diagnostics, "Claude Code background session %s: %v\n", in.SessionID, err)
	}
	if !isJob && event != EventSessionEnd {
		return loc, in, true
	}
	rec, hasRec, err := e.liveRecordOf(core.Claude, in.SessionID)
	if err != nil {
		fmt.Fprintf(Diagnostics, "records of %s: %v\n", in.SessionID, err)
	}
	at := func(block string) Location { return Location{Server: loc.Server, Block: block} }
	if event == EventSessionEnd && hasRec {
		if !e.endsOwnLease(rec, in) {
			return loc, in, false
		}
		return at(rec.BlockID), in, true
	}
	if !isJob {
		return loc, in, event != EventSessionEnd || !hasRec
	}
	// Another live process that runs the job's conversation is a terminal
	// that resumed it: no job, so its hooks are its own pane's, where it is
	// refused as a duplicate (Adopt). A job whose process exited and came back
	// under another pid, or whose pid another process now reuses, is still
	// placed by its record.
	if hasRec && in.AgentPID > 0 && !e.sameProcess(rec, in) {
		if _, gone := incarnationGone(rec.Server, rec.lease.Incarnation); !gone {
			return loc, in, true
		}
	}
	in.Job = true
	// A tool call trusts the record of its own adopted process: looking
	// through every pane on each call would cost too much. A record that is
	// not, such as an older adapter's bound to another pane, is checked and
	// moved like at a prompt, so the hook never adopts, or records a failed
	// adoption, in a pane that does not show the job.
	if hasRec && !onceATurn(event) && rec.Adopted() && e.sameProcess(rec, in) {
		return at(rec.BlockID), in, true
	}
	if !onceATurn(event) && !hasRec {
		return loc, in, false
	}
	if hasRec {
		if shown, err := e.showsJob(ctx, rec.BlockID, rec, job); err == nil && shown {
			return at(rec.BlockID), in, true
		}
	} else if event == EventStop {
		// A first adoption tells the agent who it is; a Stop hook would
		// drop that when it has no mail to hold the turn for.
		return loc, in, false
	}
	block, err := e.locateJob(ctx, rec, job)
	if err != nil {
		fmt.Fprintf(Diagnostics, "Claude Code background session %s (%q): %v\n", job.Short, job.Name, err)
		return loc, in, false
	}
	return at(block), in, true
}

// onceATurn: hooks that run at most once a turn, where looking through every
// pane for a background job costs little.
func onceATurn(event string) bool {
	return event == EventSessionStart || event == EventPrompt || event == EventStop
}

// jobStatus is the supervisor signal for a Claude Code background job. The
// terminal client showing a background job reports no OSC 7501 status of its
// own, or a stale one from before its conversation moved to the background, so
// a job's status comes from its supervisor state: working or idle.
func (e Env) jobStatus(rec agent) (sig core.ExternalSignal, isJob bool, err error) {
	if rec.Kind != core.Claude {
		return core.ExternalSignal{}, false, nil
	}
	job, isJob, err := e.claudeJob(rec.Session())
	if err != nil || !isJob {
		return core.ExternalSignal{}, false, err
	}
	state := core.StateIdle
	if job.State == "working" {
		state = core.StateWorking
	}
	return core.ExternalSignal{Source: core.SignalSupervisor, State: state}, true, nil
}
