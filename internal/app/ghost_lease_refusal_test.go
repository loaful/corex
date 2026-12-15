package app

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/rex"
	"github.com/loaful/corex/internal/store"
)

func spawnDeadPID(t *testing.T) int {
	t.Helper()
	cmd := exec.Command("/usr/bin/true")
	if err := cmd.Run(); err != nil {
		t.Fatal(err)
	}
	return cmd.Process.Pid
}

func agyAncestors(pid int) func() ([]proc, error) {
	return func() ([]proc, error) {
		return []proc{
			{PID: os.Getpid(), Name: "corex"},
			{PID: pid, Name: "agy"},
			{PID: 1, Name: "launchd"},
		}, nil
	}
}

// Reproduces the live four-part incident's admission poisoning: a dead
// standalone lease (role: "") left on disk in an otherwise empty shell session
// must be probed and reaped before admission so a resuming personal agent can
// take over its handle and establish the Hub session.
func TestGhostLeaseReapedBeforeAdmissionLetsPersonalTakeOver(t *testing.T) {
	t.Run("dead standalone ghost in closed block does not poison personal takeover", func(t *testing.T) {
		diag := captureDiagnostics(t)
		e, term, hubDir := hubWorld(t)
		deadGhost := spawnDeadPID(t)
		deadOldPersonal := spawnDeadPID(t)
		liveAgy := sbAgent(t)

		term.mu.Lock()
		term.windows["block:new"] = "window:new"
		term.sessions["window:new"] = "session:solar"
		term.closed = append(term.closed, "block:ghost", "block:old-personal")
		term.fgs["block:new"] = rex.Process{PID: liveAgy.Process.Pid, Name: "agy", Cwd: hubDir}
		term.mu.Unlock()
		e.Ancestors = agyAncestors(liveAgy.Process.Pid)

		put(t, e,
			seed{Handle: "agy-79", Kind: core.Agy, Role: "", BlockID: "block:ghost", SessionID: "session:solar", WindowID: "window:ghost", AgentPID: deadGhost, AgentSessionID: "conv-79", AdoptedAt: e.Now().Add(-time.Hour)},
			seed{Handle: "agy-61", Kind: core.Agy, Role: core.PersonalRole, BlockID: "block:old-personal", SessionID: "session:old-hub", WindowID: "window:old", AgentPID: deadOldPersonal, AgentSessionID: "conv-61", Cwd: hubDir, AdoptedAt: e.Now().Add(-2 * time.Hour)},
		)

		zero := 0
		r, err := e.Hook(context.Background(), EventPreInvocation, core.Agy, Location{Block: "block:new"}, HookInput{ConversationID: "conv-61", InvocationNum: &zero})
		if err != nil {
			t.Fatalf("PreInvocation failed: %v", err)
		}
		if strings.Contains(r.Notice, "no AMQ identity") || strings.Contains(r.Notice, "Epic") {
			t.Fatalf("personal agent was refused despite only a dead ghost lease: notice=%q", r.Notice)
		}
		ghost := recordNamed(t, e, "agy-79")
		if ghost.Live() {
			t.Fatalf("dead ghost lease agy-79 is still live: %+v", ghost)
		}
		if p := ghost.departure(); p == nil || p.DepartReason != "agent_gone" || p.Unfinished {
			t.Fatalf("dead ghost agy-79 departure not settled cleanly: %+v", p)
		}
		got := recordNamed(t, e, "agy-61")
		if !got.Live() || got.BlockID != "block:new" || got.SessionID != "session:solar" || got.Role != core.PersonalRole {
			t.Fatalf("agy-61 did not take over into session:solar: %+v", got)
		}
		if got.lease.Epoch != 2 {
			t.Fatalf("agy-61 takeover epoch = %d, want 2", got.lease.Epoch)
		}
		if p, ok, err := e.Store.SessionPolicy("session:solar"); err != nil || !ok || !p.Hub() {
			t.Fatalf("session:solar policy = %+v ok=%v err=%v, want Hub", p, ok, err)
		}
		if !strings.Contains(diag.String(), "takes over agy-61") {
			t.Errorf("committed takeover missing from diagnostics:\n%s", diag.String())
		}
	})

	t.Run("dead ghost in same block reaped before AutoPersonal", func(t *testing.T) {
		e, term, hubDir := hubWorld(t)
		deadGhost := spawnDeadPID(t)
		liveAgy := sbAgent(t)

		term.mu.Lock()
		term.windows["block:same"] = "window:same"
		term.sessions["window:same"] = "session:solar"
		term.fgs["block:same"] = rex.Process{PID: liveAgy.Process.Pid, Name: "agy", Cwd: hubDir}
		term.mu.Unlock()
		e.Ancestors = agyAncestors(liveAgy.Process.Pid)

		put(t, e, seed{Handle: "agy-79", Kind: core.Agy, Role: "", BlockID: "block:same", SessionID: "session:solar", WindowID: "window:same", AgentPID: deadGhost, AgentSessionID: "conv-79", AdoptedAt: e.Now().Add(-time.Hour)})

		a, err := e.Adopt(context.Background(), Location{Block: "block:same"}, core.Agy, HookInput{SessionID: "conv-new"})
		if err != nil {
			t.Fatalf("Adopt failed: %v", err)
		}
		if a.Agent.Role != core.PersonalRole {
			t.Fatalf("new agent role = %q, want %q", a.Agent.Role, core.PersonalRole)
		}
		ghost := recordNamed(t, e, "agy-79")
		if ghost.Live() || ghost.departReason() != "agent_gone" {
			t.Fatalf("ghost in same block = live:%v reason:%q", ghost.Live(), ghost.departReason())
		}
	})

	t.Run("closed block ghost with unknown PID reaped via block_gone", func(t *testing.T) {
		e, term, hubDir := hubWorld(t)
		liveAgy := sbAgent(t)

		term.mu.Lock()
		term.windows["block:new"] = "window:new"
		term.sessions["window:new"] = "session:solar"
		term.closed = append(term.closed, "block:closed-ghost")
		term.fgs["block:new"] = rex.Process{PID: liveAgy.Process.Pid, Name: "agy", Cwd: hubDir}
		term.mu.Unlock()
		e.Ancestors = agyAncestors(liveAgy.Process.Pid)

		put(t, e, seed{Handle: "codex-79", Kind: core.Codex, Role: "", BlockID: "block:closed-ghost", SessionID: "session:solar", WindowID: "window:ghost", AgentPID: 0, AgentSessionID: "conv-79", AdoptedAt: e.Now().Add(-time.Hour)})

		a, err := e.Adopt(context.Background(), Location{Block: "block:new"}, core.Agy, HookInput{SessionID: "conv-new"})
		if err != nil {
			t.Fatalf("Adopt failed: %v", err)
		}
		if a.Agent.Role != core.PersonalRole {
			t.Fatalf("new agent role = %q, want %q", a.Agent.Role, core.PersonalRole)
		}
		ghost := recordNamed(t, e, "codex-79")
		if ghost.Live() || ghost.departReason() != core.CodeBlockGone {
			t.Fatalf("closed-block ghost = live:%v reason:%q, want departed %s", ghost.Live(), ghost.departReason(), core.CodeBlockGone)
		}
	})
}

// A ghost lease probed as dead that is resumed by a live process before Commit
// acquires LockLifecycle must trigger errStaleProbe rather than being evicted.
func TestGhostLeaseStaleProbeDoesNotEvictResumedAgent(t *testing.T) {
	e, term, hubDir := hubWorld(t)
	deadGhost := spawnDeadPID(t)
	liveResumed := sbAgent(t)
	liveAgy := sbAgent(t)

	term.mu.Lock()
	term.windows["block:new"] = "window:new"
	term.sessions["window:new"] = "session:solar"
	term.fgs["block:new"] = rex.Process{PID: liveAgy.Process.Pid, Name: "agy", Cwd: hubDir}
	term.mu.Unlock()
	e.Ancestors = agyAncestors(liveAgy.Process.Pid)

	put(t, e, seed{Handle: "agy-79", Kind: core.Agy, Role: "", BlockID: "block:ghost", SessionID: "session:solar", WindowID: "window:ghost", AgentPID: deadGhost, AgentSessionID: "conv-79", AdoptedAt: e.Now().Add(-time.Hour)})

	in := HookInput{SessionID: "conv-new"}
	p, err := e.probeAdoption(context.Background(), Location{Block: "block:new"}, core.Agy, in)
	if err != nil {
		t.Fatal(err)
	}
	// Before Commit acquires LockLifecycle, agy-79 resumes with a live PID.
	old := recordNamed(t, e, "agy-79")
	resumedLease := *old.lease
	resumedLease.Incarnation = incarnation(fakeServer, liveResumed.Process.Pid)
	resumedLease.BlockID = "block:resumed"
	if _, err := e.Store.AcquireLease(resumedLease, e.Now()); err != nil {
		t.Fatal(err)
	}

	if _, err := e.commitAdoption(context.Background(), p, core.Agy, in); !errors.Is(err, errStaleProbe) {
		t.Fatalf("commitAdoption with resumed ghost = %v, want errStaleProbe", err)
	}
	now := recordNamed(t, e, "agy-79")
	if !now.Live() || now.BlockID != "block:resumed" || now.pid() != liveResumed.Process.Pid {
		t.Fatalf("stale probe evicted resumed agent agy-79: %+v", now)
	}
}

// Live crew agents (even when temporarily behind another foreground process,
// such as an editor) and recorded Epic policies still refuse personal agents,
// and Commit must never emit a premature "takes over" log when admission fails.
func TestLiveEpicAndLiveCrewStillRefusePersonalWithoutPrematureTakeoverLog(t *testing.T) {
	t.Run("live crew agent temporarily not foreground still blocks personal", func(t *testing.T) {
		diag := captureDiagnostics(t)
		e, term, hubDir := hubWorld(t)
		liveCrew := sbAgent(t)
		editor := sbAgent(t)
		deadOldPersonal := spawnDeadPID(t)
		liveAgy := sbAgent(t)

		term.mu.Lock()
		term.windows["block:crew"] = "window:crew"
		term.windows["block:new"] = "window:new"
		term.sessions["window:crew"] = "session:epic"
		term.sessions["window:new"] = "session:epic"
		term.closed = append(term.closed, "block:old-personal")
		// Crew agent is alive, but another process holds its pane foreground.
		term.fgs["block:crew"] = rex.Process{PID: editor.Process.Pid, Name: "vim"}
		term.fgs["block:new"] = rex.Process{PID: liveAgy.Process.Pid, Name: "agy", Cwd: hubDir}
		term.mu.Unlock()
		e.Ancestors = agyAncestors(liveAgy.Process.Pid)

		put(t, e,
			seed{Handle: "codex-09", Kind: core.Codex, Role: "implementer", BlockID: "block:crew", SessionID: "session:epic", WindowID: "window:crew", AgentPID: liveCrew.Process.Pid, AgentSessionID: "conv-crew", AdoptedAt: e.Now().Add(-time.Minute)},
			seed{Handle: "agy-61", Kind: core.Agy, Role: core.PersonalRole, BlockID: "block:old-personal", SessionID: "session:old-hub", WindowID: "window:old", AgentPID: deadOldPersonal, AgentSessionID: "conv-61", Cwd: hubDir, AdoptedAt: e.Now().Add(-time.Hour)},
		)
		before := leaseOf(t, e, "agy-61")

		_, err := e.Adopt(context.Background(), Location{Block: "block:new"}, core.Agy, HookInput{SessionID: "conv-61"})
		if hr, ok := errors.AsType[*HubRefusal](err); !ok || hr.Reason != core.ReasonNoPersonal {
			t.Fatalf("Adopt err = %v, want HubRefusal %s", err, core.ReasonNoPersonal)
		}
		if crew := recordNamed(t, e, "codex-09"); !crew.Live() {
			t.Fatalf("live crew agent codex-09 was wrongly reaped: %+v", crew)
		}
		if after := leaseOf(t, e, "agy-61"); after.Epoch != before.Epoch || after.BlockID != before.BlockID {
			t.Fatalf("refused personal lease moved: %+v -> %+v", before, after)
		}
		if strings.Contains(diag.String(), "takes over") {
			t.Errorf("premature takeover logged on refused adoption:\n%s", diag.String())
		}
	})

	t.Run("recorded PolicyEpic still refuses personal with no lease mutation or takeover log", func(t *testing.T) {
		diag := captureDiagnostics(t)
		e, term, hubDir := hubWorld(t)
		deadGhost := spawnDeadPID(t)
		deadOldPersonal := spawnDeadPID(t)
		liveAgy := sbAgent(t)

		term.mu.Lock()
		term.windows["block:new"] = "window:new"
		term.sessions["window:new"] = "session:epic"
		term.closed = append(term.closed, "block:ghost", "block:old-personal")
		term.fgs["block:new"] = rex.Process{PID: liveAgy.Process.Pid, Name: "agy", Cwd: hubDir}
		term.mu.Unlock()
		e.Ancestors = agyAncestors(liveAgy.Process.Pid)

		if err := e.Store.PutSessionPolicy(epicPolicy("session:epic", fakeServer, "", "claude-01", e.Now())); err != nil {
			t.Fatal(err)
		}
		put(t, e,
			seed{Handle: "agy-79", Kind: core.Agy, Role: "", BlockID: "block:ghost", SessionID: "session:epic", WindowID: "window:ghost", AgentPID: deadGhost, AgentSessionID: "conv-79", AdoptedAt: e.Now().Add(-time.Hour)},
			seed{Handle: "agy-61", Kind: core.Agy, Role: core.PersonalRole, BlockID: "block:old-personal", SessionID: "session:old-hub", WindowID: "window:old", AgentPID: deadOldPersonal, AgentSessionID: "conv-61", Cwd: hubDir, AdoptedAt: e.Now().Add(-time.Hour)},
		)
		before := leaseOf(t, e, "agy-61")

		_, err := e.Adopt(context.Background(), Location{Block: "block:new"}, core.Agy, HookInput{SessionID: "conv-61"})
		if hr, ok := errors.AsType[*HubRefusal](err); !ok || hr.Reason != core.ReasonNoPersonal {
			t.Fatalf("Adopt err = %v, want HubRefusal %s", err, core.ReasonNoPersonal)
		}
		if after := leaseOf(t, e, "agy-61"); after.Epoch != before.Epoch || after.BlockID != before.BlockID {
			t.Fatalf("refused personal lease moved: %+v -> %+v", before, after)
		}
		if strings.Contains(diag.String(), "takes over") {
			t.Errorf("premature takeover logged on PolicyEpic refusal:\n%s", diag.String())
		}
	})

	t.Run("dead ghost beside live crew still refuses personal without mutating leases", func(t *testing.T) {
		diag := captureDiagnostics(t)
		e, term, hubDir := hubWorld(t)
		deadGhost := spawnDeadPID(t)
		liveCrew := sbAgent(t)
		deadOldPersonal := spawnDeadPID(t)
		liveAgy := sbAgent(t)

		term.mu.Lock()
		term.windows["block:crew"] = "window:crew"
		term.windows["block:new"] = "window:new"
		term.sessions["window:crew"] = "session:mixed"
		term.sessions["window:new"] = "session:mixed"
		term.closed = append(term.closed, "block:ghost", "block:old-personal")
		term.fgs["block:crew"] = rex.Process{PID: liveCrew.Process.Pid, Name: "codex"}
		term.fgs["block:new"] = rex.Process{PID: liveAgy.Process.Pid, Name: "agy", Cwd: hubDir}
		term.mu.Unlock()
		e.Ancestors = agyAncestors(liveAgy.Process.Pid)

		put(t, e,
			seed{Handle: "agy-79", Kind: core.Agy, Role: "", BlockID: "block:ghost", SessionID: "session:mixed", WindowID: "window:ghost", AgentPID: deadGhost, AgentSessionID: "conv-79", AdoptedAt: e.Now().Add(-time.Hour)},
			seed{Handle: "codex-09", Kind: core.Codex, Role: "implementer", BlockID: "block:crew", SessionID: "session:mixed", WindowID: "window:crew", AgentPID: liveCrew.Process.Pid, AgentSessionID: "conv-crew", AdoptedAt: e.Now().Add(-time.Minute)},
			seed{Handle: "agy-61", Kind: core.Agy, Role: core.PersonalRole, BlockID: "block:old-personal", SessionID: "session:old-hub", WindowID: "window:old", AgentPID: deadOldPersonal, AgentSessionID: "conv-61", Cwd: hubDir, AdoptedAt: e.Now().Add(-time.Hour)},
		)
		before := leaseOf(t, e, "agy-61")

		_, err := e.Adopt(context.Background(), Location{Block: "block:new"}, core.Agy, HookInput{SessionID: "conv-61"})
		if hr, ok := errors.AsType[*HubRefusal](err); !ok || hr.Reason != core.ReasonNoPersonal {
			t.Fatalf("Adopt err = %v, want HubRefusal %s", err, core.ReasonNoPersonal)
		}
		if crew := recordNamed(t, e, "codex-09"); !crew.Live() {
			t.Fatalf("live crew agent codex-09 was wrongly reaped: %+v", crew)
		}
		if after := leaseOf(t, e, "agy-61"); after.Epoch != before.Epoch || after.BlockID != before.BlockID {
			t.Fatalf("refused personal lease moved: %+v -> %+v", before, after)
		}
		if strings.Contains(diag.String(), "takes over") {
			t.Errorf("premature takeover logged on refused adoption:\n%s", diag.String())
		}
	})
}

// Antigravity has no UserPromptSubmit hook; PreInvocation turn starts
// (invocationNum == 0 or omitted) must surface HubRefusal and
// DuplicateSessionError visibly while mid-turn model calls (invocationNum > 0)
// and Stop remain silent, and ErrHubRefused must always be logged to Diagnostics.
func TestAgyPreInvocationSurfacesRefusalsAndLogsDiagnostics(t *testing.T) {
	zero, one := 0, 1

	t.Run("ErrHubRefused surfaced on SessionStart and PreInvocation turn starts and logged", func(t *testing.T) {
		e, term, hubDir := hubWorld(t)
		deadOldPersonal := spawnDeadPID(t)
		liveAgy := sbAgent(t)

		term.mu.Lock()
		term.windows["block:new"] = "window:new"
		term.sessions["window:new"] = "session:epic"
		term.closed = append(term.closed, "block:old-personal")
		term.fgs["block:new"] = rex.Process{PID: liveAgy.Process.Pid, Name: "agy", Cwd: hubDir}
		term.mu.Unlock()
		e.Ancestors = agyAncestors(liveAgy.Process.Pid)

		if err := e.Store.PutSessionPolicy(epicPolicy("session:epic", fakeServer, "", "claude-01", e.Now())); err != nil {
			t.Fatal(err)
		}
		put(t, e, seed{Handle: "agy-61", Kind: core.Agy, Role: core.PersonalRole, BlockID: "block:old-personal", SessionID: "session:old-hub", WindowID: "window:old", AgentPID: deadOldPersonal, AgentSessionID: "conv-61", Cwd: hubDir, AdoptedAt: e.Now().Add(-time.Hour)})

		for _, c := range []struct {
			name       string
			event      string
			in         HookInput
			wantNotice bool
		}{
			{"SessionStart", EventSessionStart, HookInput{ConversationID: "conv-61"}, true},
			{"PreInvocation invocationNum=0", EventPreInvocation, HookInput{ConversationID: "conv-61", InvocationNum: &zero}, true},
			{"PreInvocation invocationNum omitted", EventPreInvocation, HookInput{ConversationID: "conv-61"}, true},
			{"PreInvocation invocationNum=1", EventPreInvocation, HookInput{ConversationID: "conv-61", InvocationNum: &one}, false},
			{"Stop", EventStop, HookInput{ConversationID: "conv-61"}, false},
		} {
			t.Run(c.name, func(t *testing.T) {
				diag := captureDiagnostics(t)
				r, err := e.Hook(context.Background(), c.event, core.Agy, Location{Block: "block:new"}, c.in)
				if err != nil {
					t.Fatalf("Hook %s failed: %v", c.event, err)
				}
				if c.wantNotice {
					if !strings.Contains(r.Notice, "personal agent lives only in a Hub session") {
						t.Errorf("notice = %q, want HubRefusal notice", r.Notice)
					}
					rendered, err := Render(core.Agy, c.event, r)
					if err != nil || !strings.Contains(rendered, "injectSteps") {
						t.Errorf("Render(%s) = %q, err=%v; want injectSteps", c.event, rendered, err)
					}
				} else if r.Notice != "" {
					t.Errorf("notice = %q, want empty", r.Notice)
				}
				if !strings.Contains(diag.String(), core.ReasonNoPersonal) {
					t.Errorf("ErrHubRefused not logged to Diagnostics:\n%s", diag.String())
				}
				if strings.Contains(diag.String(), "takes over") {
					t.Errorf("premature takeover logged to Diagnostics:\n%s", diag.String())
				}
			})
		}
	})

	t.Run("DuplicateSessionError surfaced on agy PreInvocation turn starts", func(t *testing.T) {
		e, term, _ := hubWorld(t)
		incAgy := sbAgent(t)
		dupAgy := sbAgent(t)

		term.mu.Lock()
		term.windows["block:inc"] = "window:inc"
		term.windows["block:dup"] = "window:dup"
		term.sessions["window:inc"] = "session:plain"
		term.sessions["window:dup"] = "session:plain"
		term.fgs["block:inc"] = rex.Process{PID: incAgy.Process.Pid, Name: "agy"}
		term.fgs["block:dup"] = rex.Process{PID: dupAgy.Process.Pid, Name: "agy"}
		term.mu.Unlock()
		e.Ancestors = agyAncestors(dupAgy.Process.Pid)

		put(t, e, seed{Handle: "agy-10", Kind: core.Agy, BlockID: "block:inc", SessionID: "session:plain", WindowID: "window:inc", AgentPID: incAgy.Process.Pid, AgentSessionID: "conv-dup", AdoptedAt: e.Now().Add(-time.Minute)})

		want := "conversation conv-dup is live as agy-10 in block:inc; this pane has no AMQ identity until that pane closes"
		for _, c := range []struct {
			name       string
			event      string
			in         HookInput
			wantNotice string
		}{
			{"PreInvocation invocationNum=0", EventPreInvocation, HookInput{ConversationID: "conv-dup", InvocationNum: &zero}, want},
			{"PreInvocation invocationNum omitted", EventPreInvocation, HookInput{ConversationID: "conv-dup"}, want},
			{"PreInvocation invocationNum=1", EventPreInvocation, HookInput{ConversationID: "conv-dup", InvocationNum: &one}, ""},
			{"Stop", EventStop, HookInput{ConversationID: "conv-dup"}, ""},
		} {
			t.Run(c.name, func(t *testing.T) {
				diag := captureDiagnostics(t)
				r, err := e.Hook(context.Background(), c.event, core.Agy, Location{Block: "block:dup"}, c.in)
				if err != nil {
					t.Fatalf("Hook %s failed: %v", c.event, err)
				}
				if r.Notice != c.wantNotice {
					t.Errorf("notice = %q, want %q", r.Notice, c.wantNotice)
				}
				if !strings.Contains(diag.String(), want) {
					t.Errorf("DuplicateSessionError not logged to Diagnostics:\n%s", diag.String())
				}
			})
		}
	})

	t.Run("ErrHubRefused surfaced on agy PreInvocation when same pane holds stale lease for same conversation", func(t *testing.T) {
		e, term, hubDir := hubWorld(t)
		deadOldPersonal := spawnDeadPID(t)
		liveAgy := sbAgent(t)

		term.mu.Lock()
		term.windows["block:moved"] = "window:moved"
		term.sessions["window:moved"] = "session:epic"
		term.fgs["block:moved"] = rex.Process{PID: liveAgy.Process.Pid, Name: "agy", Cwd: hubDir}
		term.mu.Unlock()
		e.Ancestors = agyAncestors(liveAgy.Process.Pid)

		if err := e.Store.PutSessionPolicy(epicPolicy("session:epic", fakeServer, "", "claude-01", e.Now())); err != nil {
			t.Fatal(err)
		}
		// Same block still holds the stale lease from session:hub before followMoves ran,
		// with the old dead process PID -> recordFit returns staleLease (hasMailbox == true).
		put(t, e, seed{Handle: "agy-61", Kind: core.Agy, Role: core.PersonalRole, BlockID: "block:moved", SessionID: "session:hub", WindowID: "window:old", AgentPID: deadOldPersonal, AgentSessionID: "conv-61", Cwd: hubDir, AdoptedAt: e.Now().Add(-time.Hour)})

		for _, c := range []struct {
			name       string
			event      string
			in         HookInput
			wantNotice bool
		}{
			{"PreInvocation invocationNum=0", EventPreInvocation, HookInput{ConversationID: "conv-61", InvocationNum: &zero}, true},
			{"PreInvocation invocationNum omitted", EventPreInvocation, HookInput{ConversationID: "conv-61"}, true},
			{"PreInvocation invocationNum=1", EventPreInvocation, HookInput{ConversationID: "conv-61", InvocationNum: &one}, false},
			{"Stop", EventStop, HookInput{ConversationID: "conv-61"}, false},
		} {
			t.Run(c.name, func(t *testing.T) {
				diag := captureDiagnostics(t)
				r, err := e.Hook(context.Background(), c.event, core.Agy, Location{Block: "block:moved"}, c.in)
				if err != nil {
					t.Fatalf("Hook %s failed: %v", c.event, err)
				}
				if c.wantNotice {
					if !strings.Contains(r.Notice, "personal agent lives only in a Hub session") {
						t.Errorf("notice = %q, want HubRefusal notice", r.Notice)
					}
				} else if r.Notice != "" {
					t.Errorf("notice = %q, want empty", r.Notice)
				}
				if !strings.Contains(diag.String(), core.ReasonNoPersonal) {
					t.Errorf("ErrHubRefused not logged to Diagnostics:\n%s", diag.String())
				}
			})
		}
	})
	t.Run("ErrHubRefused on own unfinished adoption preserves mailbox fallback and surfaces notice at turn start only", func(t *testing.T) {
		e, term, hubDir := hubWorld(t)
		liveAgy := sbAgent(t)

		term.mu.Lock()
		term.windows["block:own"] = "window:own"
		term.sessions["window:own"] = "session:epic"
		term.label = core.PersonalRole + " | x"
		term.fgs["block:own"] = rex.Process{PID: liveAgy.Process.Pid, Name: "agy", Cwd: hubDir}
		term.mu.Unlock()
		e.Ancestors = agyAncestors(liveAgy.Process.Pid)

		if err := e.Store.PutSessionPolicy(epicPolicy("session:epic", fakeServer, "", "claude-01", e.Now())); err != nil {
			t.Fatal(err)
		}
		// Live roleless agent in session:epic whose adoption is unfinished (Adopting=true)
		// and whose pane label now says "personal | x": recordFit is own, Adopt returns
		// ErrHubRefused (epic_session_no_personal), and its existing mailbox must remain readable.
		put(t, e, seed{Handle: "agy-20", Kind: core.Agy, Role: "", BlockID: "block:own", SessionID: "session:epic", WindowID: "window:own", AgentPID: liveAgy.Process.Pid, AgentSessionID: "conv-own", Adopting: true, AdoptedAt: e.Now().Add(-time.Minute)})
		if err := e.AMQ.EnsureMailbox(context.Background(), e.Paths.Root(), "agy-20"); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(e.Paths.Root(), "agents", "agy-20", "inbox", "new", "2026-12-04T00-00-00.000Z_pid1_aaaa0001.md"),
			[]byte("---json\n{\"schema\":1,\"id\":\"2026-12-04T00-00-00.000Z_pid1_aaaa0001\",\"from\":\"claude-01\",\"to\":[\"agy-20\"],\"thread\":\"t1\",\"subject\":\"hi\",\"created\":\"2026-12-04T00:00:00Z\",\"kind\":\"status\"}\n---\nhello\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		put(t, e, seed{Handle: "claude-01", Kind: core.Claude, Role: implementerRole, BlockID: "block:lead", SessionID: "session:epic", WindowID: "window:lead", AgentPID: os.Getpid(), AdoptedAt: e.Now().Add(-time.Minute)})

		diag := captureDiagnostics(t)
		r0, err := e.Hook(context.Background(), EventPreInvocation, core.Agy, Location{Block: "block:own"}, HookInput{ConversationID: "conv-own", InvocationNum: &zero})
		if err != nil {
			t.Fatalf("PreInvocation(0) failed: %v", err)
		}
		if !strings.Contains(r0.Notice, "personal agent lives only in a Hub session") {
			t.Errorf("PreInvocation(0) missing HubRefusal notice: %q", r0.Notice)
		}
		if !strings.Contains(r0.Notice, "AMQ: 1 unread from ") {
			t.Errorf("PreInvocation(0) dropped mailbox announcement on own unfinished adoption: %q", r0.Notice)
		}
		if !strings.Contains(diag.String(), core.ReasonNoPersonal) {
			t.Errorf("PreInvocation(0) did not log ErrHubRefused:\n%s", diag.String())
		}

		// Mid-turn invocationNum=1 must not repeat the refusal notice.
		r1, err := e.Hook(context.Background(), EventPreInvocation, core.Agy, Location{Block: "block:own"}, HookInput{ConversationID: "conv-own", InvocationNum: &one})
		if err != nil {
			t.Fatalf("PreInvocation(1) failed: %v", err)
		}
		if strings.Contains(r1.Notice, "personal agent lives only in a Hub session") {
			t.Errorf("PreInvocation(1) leaked refusal notice mid-turn: %q", r1.Notice)
		}
	})
	t.Run("ErrHubRefused on own unfinished adoption survives announceMail failure at turn start", func(t *testing.T) {
		e, term, hubDir := hubWorld(t)
		liveAgy := sbAgent(t)

		term.mu.Lock()
		term.windows["block:own"] = "window:own"
		term.sessions["window:own"] = "session:epic"
		term.label = core.PersonalRole + " | x"
		term.fgs["block:own"] = rex.Process{PID: liveAgy.Process.Pid, Name: "agy", Cwd: hubDir}
		term.mu.Unlock()
		e.Ancestors = agyAncestors(liveAgy.Process.Pid)

		if err := e.Store.PutSessionPolicy(epicPolicy("session:epic", fakeServer, "", "claude-01", e.Now())); err != nil {
			t.Fatal(err)
		}
		put(t, e, seed{Handle: "agy-21", Kind: core.Agy, Role: "", BlockID: "block:own", SessionID: "session:epic", WindowID: "window:own", AgentPID: liveAgy.Process.Pid, AgentSessionID: "conv-own-err", Adopting: true, AdoptedAt: e.Now().Add(-time.Minute)})
		// Corrupt the announced ledger JSON so announceMail fails with a decode error.
		ledgerDir := filepath.Join(e.Paths.Home, "ledger")
		if err := os.MkdirAll(ledgerDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(ledgerDir, "agy-21.json"), []byte("{not-json"), 0o600); err != nil {
			t.Fatal(err)
		}

		diag := captureDiagnostics(t)
		r0, err := e.Hook(context.Background(), EventPreInvocation, core.Agy, Location{Block: "block:own"}, HookInput{ConversationID: "conv-own-err", InvocationNum: &zero})
		if err != nil {
			t.Fatalf("PreInvocation(0) returned err=%v, want refusal-only reply despite ledger failure", err)
		}
		if !strings.Contains(r0.Notice, "personal agent lives only in a Hub session") {
			t.Errorf("PreInvocation(0) dropped HubRefusal notice on announceMail error: %q", r0.Notice)
		}
		if !strings.Contains(diag.String(), core.ReasonNoPersonal) || !strings.Contains(diag.String(), "announce mail for agy-21") {
			t.Errorf("Diagnostics missing refusal or mailbox error:\n%s", diag.String())
		}
		// Mid-turn invocationNum=1 has no refusalNotice, so the ledger error still surfaces.
		if _, err := e.Hook(context.Background(), EventPreInvocation, core.Agy, Location{Block: "block:own"}, HookInput{ConversationID: "conv-own-err", InvocationNum: &one}); err == nil {
			t.Errorf("PreInvocation(1) without refusalNotice swallowed announceMail error")
		}
	})
}

// restartAfterFirstWhoami simulates a Rex server restarting right after
// probeAdoption's initial Whoami call and a fresh crew agent acquiring a lease
// on the new server instance before Probe reads agents().
type restartAfterFirstWhoami struct {
	*fakeTerm
	mu          sync.Mutex
	whoamiCalls int
	instance    string
	onRestart   func()
}

func (r *restartAfterFirstWhoami) Whoami(ctx context.Context) (rex.Server, error) {
	s, err := r.fakeTerm.Whoami(ctx)
	r.mu.Lock()
	r.whoamiCalls++
	call := r.whoamiCalls
	if call == 1 {
		s.InstanceID = "i-old"
		r.instance = "i-new"
		cb := r.onRestart
		r.onRestart = nil
		r.mu.Unlock()
		if cb != nil {
			cb()
		}
		return s, err
	}
	s.InstanceID = r.instance
	r.mu.Unlock()
	return s, err
}

// Review finding S1: a stale pre-read Whoami instance must never cause
// ghostReason to evict a live crew agent acquired on the new Rex instance, and
// a positively bound local foreground must always win as observeBinding does.
func TestGhostProbeDoesNotEvictFreshLeaseAfterRexRestart(t *testing.T) {
	t.Run("fresh crew lease on restarted instance is not evicted by stale Probe Whoami", func(t *testing.T) {
		e, term, hubDir := hubWorld(t)
		liveCrew := sbAgent(t)
		liveAgy := sbAgent(t)
		deadOldPersonal := spawnDeadPID(t)

		term.mu.Lock()
		term.windows["block:crew"] = "window:crew"
		term.windows["block:new"] = "window:new"
		term.sessions["window:crew"] = "session:solar"
		term.sessions["window:new"] = "session:solar"
		term.closed = append(term.closed, "block:old-personal")
		term.fgs["block:crew"] = rex.Process{PID: liveCrew.Process.Pid, Name: "codex"}
		term.fgs["block:new"] = rex.Process{PID: liveAgy.Process.Pid, Name: "agy", Cwd: hubDir}
		term.mu.Unlock()
		e.Ancestors = agyAncestors(liveAgy.Process.Pid)

		put(t, e, seed{Handle: "agy-61", Kind: core.Agy, Role: core.PersonalRole, BlockID: "block:old-personal", SessionID: "session:old-hub", WindowID: "window:old", AgentPID: deadOldPersonal, AgentSessionID: "conv-61", Cwd: hubDir, AdoptedAt: e.Now().Add(-time.Hour)})

		rt := &restartAfterFirstWhoami{
			fakeTerm: term,
			instance: "i-old",
			onRestart: func() {
				// Rex restarted to "i-new" and a live crew agent acquired its lease on "i-new"
				// before probeAdoption read e.agents().
				if err := e.Store.PutIdentity(store.Identity{Handle: "codex-09", Kind: core.Codex, Role: "implementer", FirstAdoptedAt: e.Now(), Sessions: []string{"conv-crew"}}); err != nil {
					t.Errorf("PutIdentity fresh crew: %v", err)
					return
				}
				if _, err := e.Store.AcquireLease(store.Lease{
					Handle:         "codex-09",
					Place:          store.Place{Server: fakeServer, SessionID: "session:solar", WindowID: "window:crew", BlockID: "block:crew"},
					ServerInstance: "i-new",
					Incarnation:    incarnation(fakeServer, liveCrew.Process.Pid),
					AcquiredAt:     e.Now(),
				}, e.Now()); err != nil {
					t.Errorf("AcquireLease fresh crew: %v", err)
				}
			},
		}
		e.Rex = rt
		e.RexOn = func(string) Terminal { return rt }

		_, err := e.Adopt(context.Background(), Location{Block: "block:new"}, core.Agy, HookInput{SessionID: "conv-61"})
		if hr, ok := errors.AsType[*HubRefusal](err); !ok || hr.Reason != core.ReasonNoPersonal {
			t.Fatalf("Adopt err = %v, want HubRefusal %s", err, core.ReasonNoPersonal)
		}
		crew := recordNamed(t, e, "codex-09")
		if !crew.Live() {
			t.Fatalf("fresh live crew agent codex-09 was evicted: %+v", crew)
		}
	})

	t.Run("positively bound local foreground wins even if ServerInstance differs", func(t *testing.T) {
		e, term, hubDir := hubWorld(t)
		liveCrew := sbAgent(t)
		liveAgy := sbAgent(t)
		deadOldPersonal := spawnDeadPID(t)

		term.mu.Lock()
		term.windows["block:crew"] = "window:crew"
		term.windows["block:new"] = "window:new"
		term.sessions["window:crew"] = "session:solar"
		term.sessions["window:new"] = "session:solar"
		term.closed = append(term.closed, "block:old-personal")
		term.fgs["block:crew"] = rex.Process{PID: liveCrew.Process.Pid, Name: "codex"}
		term.fgs["block:new"] = rex.Process{PID: liveAgy.Process.Pid, Name: "agy", Cwd: hubDir}
		term.mu.Unlock()
		e.Ancestors = agyAncestors(liveAgy.Process.Pid)

		put(t, e, seed{Handle: "agy-61", Kind: core.Agy, Role: core.PersonalRole, BlockID: "block:old-personal", SessionID: "session:old-hub", WindowID: "window:old", AgentPID: deadOldPersonal, AgentSessionID: "conv-61", Cwd: hubDir, AdoptedAt: e.Now().Add(-time.Hour)})
		if err := e.Store.PutIdentity(store.Identity{Handle: "codex-09", Kind: core.Codex, Role: "implementer", FirstAdoptedAt: e.Now(), Sessions: []string{"conv-crew"}}); err != nil {
			t.Fatal(err)
		}
		if _, err := e.Store.AcquireLease(store.Lease{
			Handle:         "codex-09",
			Place:          store.Place{Server: fakeServer, SessionID: "session:solar", WindowID: "window:crew", BlockID: "block:crew"},
			ServerInstance: "i-older",
			Incarnation:    incarnation(fakeServer, liveCrew.Process.Pid),
			AcquiredAt:     e.Now(),
		}, e.Now()); err != nil {
			t.Fatal(err)
		}

		_, err := e.Adopt(context.Background(), Location{Block: "block:new"}, core.Agy, HookInput{SessionID: "conv-61"})
		if hr, ok := errors.AsType[*HubRefusal](err); !ok || hr.Reason != core.ReasonNoPersonal {
			t.Fatalf("Adopt err = %v, want HubRefusal %s", err, core.ReasonNoPersonal)
		}
		if crew := recordNamed(t, e, "codex-09"); !crew.Live() {
			t.Fatalf("positively bound local crew agent was evicted: %+v", crew)
		}
	})

	t.Run("ServerInstance update between Probe and Commit triggers errStaleProbe via sameGhost", func(t *testing.T) {
		e, term, hubDir := hubWorld(t)
		liveAgy := sbAgent(t)
		deadOldPersonal := spawnDeadPID(t)

		term.mu.Lock()
		term.windows["block:ghost"] = "window:ghost"
		term.windows["block:new"] = "window:new"
		term.sessions["window:ghost"] = "session:solar"
		term.sessions["window:new"] = "session:solar"
		term.closed = append(term.closed, "block:old-personal")
		// Block exists, PID=0 (unknown), so observeBinding checks serverRestarted
		// and finds ServerInstance "i-old" != fakeTerm's "i".
		term.fgs["block:new"] = rex.Process{PID: liveAgy.Process.Pid, Name: "agy", Cwd: hubDir}
		term.mu.Unlock()
		e.Ancestors = agyAncestors(liveAgy.Process.Pid)

		put(t, e, seed{Handle: "agy-61", Kind: core.Agy, Role: core.PersonalRole, BlockID: "block:old-personal", SessionID: "session:old-hub", WindowID: "window:old", AgentPID: deadOldPersonal, AgentSessionID: "conv-61", Cwd: hubDir, AdoptedAt: e.Now().Add(-time.Hour)})
		if err := e.Store.PutIdentity(store.Identity{Handle: "codex-09", Kind: core.Codex, Role: "implementer", FirstAdoptedAt: e.Now(), Sessions: []string{"conv-crew"}}); err != nil {
			t.Fatal(err)
		}
		if _, err := e.Store.AcquireLease(store.Lease{
			Handle:         "codex-09",
			Place:          store.Place{Server: fakeServer, SessionID: "session:solar", WindowID: "window:ghost", BlockID: "block:ghost"},
			ServerInstance: "i-old",
			AcquiredAt:     e.Now(),
		}, e.Now()); err != nil {
			t.Fatal(err)
		}

		in := HookInput{SessionID: "conv-61"}
		p, err := e.probeAdoption(context.Background(), Location{Block: "block:new"}, core.Agy, in)
		if err != nil {
			t.Fatal(err)
		}
		if len(p.ghosts) != 1 || p.ghosts[0].holder.Handle != "codex-09" {
			t.Fatalf("setup: Probe should detect restarted-server ghost codex-09, got %+v", p.ghosts)
		}
		// Before Commit, codex-09 re-acquires on the current server instance "i"
		// with the same epoch (same process / PID=0 in-place refresh).
		cur := leaseOf(t, e, "codex-09")
		cur.ServerInstance = "i"
		if _, err := e.Store.AcquireLease(cur, e.Now()); err != nil {
			t.Fatal(err)
		}
		if _, err := e.commitAdoption(context.Background(), p, core.Agy, in); !errors.Is(err, errStaleProbe) {
			t.Fatalf("commitAdoption after ghost ServerInstance refresh = %v, want errStaleProbe", err)
		}
		if after := leaseOf(t, e, "codex-09"); after.ServerInstance != "i" {
			t.Fatalf("refreshed ghost lease lost: %+v", after)
		}
	})
}

// Review finding S3: when a live crew peer decides admission the same way in
// both the original and ghost-filtered views (it refuses the newcomer the
// personal role it intends, OWL-36), Adopt must not reap the unrelated dead
// ghost lease (leaving it for Collect).
func TestGhostNotReapedWhenLivePeerMakesAdmissionOutcomeIdentical(t *testing.T) {
	e, term, hubDir := hubWorld(t)
	liveCrew := sbAgent(t)
	deadGhost := spawnDeadPID(t)
	liveAgy := sbAgent(t)

	term.mu.Lock()
	term.windows["block:crew"] = "window:crew"
	term.windows["block:new"] = "window:new"
	term.sessions["window:crew"] = "session:plain"
	term.sessions["window:new"] = "session:plain"
	term.closed = append(term.closed, "block:ghost")
	term.fgs["block:crew"] = rex.Process{PID: liveCrew.Process.Pid, Name: "codex"}
	term.fgs["block:new"] = rex.Process{PID: liveAgy.Process.Pid, Name: "agy", Cwd: hubDir}
	term.mu.Unlock()
	e.Ancestors = agyAncestors(liveAgy.Process.Pid)

	put(t, e,
		seed{Handle: "codex-09", Kind: core.Codex, Role: "implementer", BlockID: "block:crew", SessionID: "session:plain", WindowID: "window:crew", AgentPID: liveCrew.Process.Pid, AgentSessionID: "conv-crew", AdoptedAt: e.Now().Add(-time.Minute)},
		seed{Handle: "agy-79", Kind: core.Agy, Role: "", BlockID: "block:ghost", SessionID: "session:plain", WindowID: "window:ghost", AgentPID: deadGhost, AgentSessionID: "conv-79", AdoptedAt: e.Now().Add(-time.Hour)},
	)

	_, err := e.Adopt(context.Background(), Location{Block: "block:new"}, core.Agy, HookInput{SessionID: "conv-new"})
	if hr, ok := errors.AsType[*HubRefusal](err); !ok || hr.Reason != core.ReasonNoPersonal {
		t.Fatalf("Adopt beside a live worker = %v, want the personal role refused (%s)", err, core.ReasonNoPersonal)
	}
	if ghost := recordNamed(t, e, "agy-79"); !ghost.Live() {
		t.Fatalf("unrelated dead ghost agy-79 was reaped even though admission outcome did not change: %+v", ghost)
	}
}

// Review finding S4: a valid consult authenticated by ancestry alone (without
// COREX_CONSULT token) in a Hub session with a ghost crew peer must agree
// between Probe and Commit and reap the ghost rather than exhausting retries.
func TestTokenlessConsultReapsGhostCrewWithoutStaleProbeExhaustion(t *testing.T) {
	e, term, hubDir := hubWorld(t)
	e.FenceDir = filepath.Join(t.TempDir(), "fence")
	deadGhost := spawnDeadPID(t)
	liveConsult := sbAgent(t)

	term.mu.Lock()
	term.windows["block:consult"] = "window:consult"
	term.sessions["window:consult"] = "session:hub"
	term.label = "consultant | ask"
	term.closed = append(term.closed, "block:ghost")
	term.fgs["block:consult"] = rex.Process{PID: liveConsult.Process.Pid, Name: "agy", Cwd: hubDir}
	term.mu.Unlock()
	e.Ancestors = agyAncestors(liveConsult.Process.Pid)

	putHub(t, e, "session:hub", core.NewHubKey(fakeServer, hubDir))
	put(t, e, seed{Handle: "agy-79", Kind: core.Agy, Role: "", BlockID: "block:ghost", SessionID: "session:hub", WindowID: "window:ghost", AgentPID: deadGhost, AgentSessionID: "conv-79", AdoptedAt: e.Now().Add(-time.Hour)})

	const receiptID = "consult-tokenless-1"
	if err := e.Store.PutConsult(store.ConsultReceipt{
		ID:        receiptID,
		Server:    fakeServer,
		SessionID: "session:hub",
		State:     store.ConsultBound,
		Window:    "window:consult",
		Block:     "block:consult",
		Harness:   core.Agy,
		OpenedAt:  e.Now(),
	}); err != nil {
		t.Fatal(err)
	}
	if err := e.bindConsultProcess(context.Background(), receiptID, liveConsult.Process.Pid); err != nil {
		t.Fatal(err)
	}

	// Empty Consult token: consultOfAdoption authenticates via ancestry alone.
	a, err := e.Adopt(context.Background(), Location{Block: "block:consult"}, core.Agy, HookInput{SessionID: "conv-consult"})
	if err != nil {
		t.Fatalf("tokenless consult Adopt failed: %v", err)
	}
	if a.Agent.Role != core.ConsultantRole {
		t.Fatalf("consult role = %q, want %q", a.Agent.Role, core.ConsultantRole)
	}
	if ghost := recordNamed(t, e, "agy-79"); ghost.Live() {
		t.Fatalf("ghost crew lease agy-79 was not reaped for tokenless consult: %+v", ghost)
	}
}
