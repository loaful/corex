package app

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/rex"
	"github.com/loaful/corex/internal/store"
)

// OWL-11: retrying a departed handle resume after a prior launch timed out
// before adoption reaps the prior unadopted pane and its stale summon token
// instead of leaving duplicate side-by-side panes, both before and after
// PendingSummonFor expires.
func TestSummonResumeRetryReapsPriorUnadoptedPaneAndStaleToken(t *testing.T) {
	e, term, loc := summonWorld(t)
	now := e.Now()
	e.Now = func() time.Time { return now }
	dir := workDir(t, e, "app")
	add(t, e, departed(seed{
		Handle: "codex-02", Kind: core.Codex, Server: "unix:///fake.sock",
		BlockID: "block:gone", SessionID: "session:s", Role: architectRole,
		Parent: "claude-01", Depth: 1, AgentPID: 2, AgentSessionID: "thread-2",
		AdoptedAt: now.Add(-time.Hour), Cwd: dir,
	}, now.Add(-time.Minute)))

	first := summon(t, e, loc, "codex-02")
	if first.Action != "resume" || first.Block != "block:launch-1" || len(term.launches) != 1 {
		t.Fatalf("first resume: %+v launches=%d", first, len(term.launches))
	}
	tok1 := tokenOf(term.launches[0])
	if sm, ok, err := e.Store.Summon(tok1); err != nil || !ok || sm.Resume != "codex-02" || sm.Server != "unix:///fake.sock" || sm.Block != "block:launch-1" {
		t.Fatalf("recorded summon token %s = %+v (ok=%v err=%v)", tok1, sm, ok, err)
	}

	// Retry 50s later (after 45s AwaitStartup timeout, still within 2m PendingSummonFor).
	now = now.Add(50 * time.Second)
	second := summon(t, e, loc, "codex-02")
	if second.Action != "resume" || second.Block != "block:launch-2" || len(term.launches) != 2 {
		t.Fatalf("retry before expiry: %+v launches=%d", second, len(term.launches))
	}
	if !slices.Equal(term.closed, []string{"block:launch-1"}) {
		t.Fatalf("closed panes = %v, want [block:launch-1]", term.closed)
	}
	if _, ok, err := e.Store.Summon(tok1); err != nil || ok {
		t.Fatalf("stale token %s still present: ok=%v err=%v", tok1, ok, err)
	}
	if n, err := e.Store.PendingSummons("session:s", now); err != nil || n != 1 {
		t.Fatalf("pending summons = %d (err %v), want 1 (only the retry token)", n, err)
	}

	// Retry again after PendingSummonFor expires (3m later): stale expired launch
	// pane and token are still reaped.
	tok2 := tokenOf(term.launches[1])
	now = now.Add(store.PendingSummonFor + time.Minute)
	third := summon(t, e, loc, "codex-02")
	if third.Action != "resume" || third.Block != "block:launch-3" || len(term.launches) != 3 {
		t.Fatalf("retry after expiry: %+v launches=%d", third, len(term.launches))
	}
	if !slices.Equal(term.closed, []string{"block:launch-1", "block:launch-2"}) {
		t.Fatalf("closed panes = %v, want [block:launch-1 block:launch-2]", term.closed)
	}
	if _, ok, err := e.Store.Summon(tok2); err != nil || ok {
		t.Fatalf("expired token %s still present: ok=%v err=%v", tok2, ok, err)
	}

	rec := adoptLaunch(t, e, term, term.launches[2], core.Codex, "thread-2")
	if rec.Handle != "codex-02" || rec.BlockID != "block:launch-3" {
		t.Fatalf("adopted retry: %+v", rec)
	}
	if n, err := e.Store.PendingSummons("session:s", now); err != nil || n != 0 {
		t.Fatalf("pending summons after adoption = %d (err %v), want 0", n, err)
	}
}

// Retrying a timed-out resume at SummonCap succeeds by replacing its own stale
// pending reservation instead of tripping cap_reached.
func TestSummonResumeRetryAtSessionCapSucceedsByReapingOwnStaleToken(t *testing.T) {
	e, term, loc := summonWorld(t)
	now := e.Now()
	e.Now = func() time.Time { return now }
	for i := 0; i < 4; i++ {
		add(t, e, seed{
			Handle: core.Handle(fmt.Sprintf("pi-%02d", i+2)), Kind: core.Pi,
			Server: "unix:///fake.sock", BlockID: fmt.Sprintf("block:peer-%d", i),
			SessionID: "session:s", Role: "qa", AgentPID: 10 + i, AdoptedAt: now,
		})
	}
	add(t, e, departed(seed{
		Handle: "codex-02", Kind: core.Codex, Server: "unix:///fake.sock",
		BlockID: "block:gone", SessionID: "session:s", Role: "reviewer",
		AgentPID: 2, AgentSessionID: "thread-2", AdoptedAt: now.Add(-time.Hour),
		Cwd: workDir(t, e, "app"),
	}, now.Add(-time.Minute)))

	first := summon(t, e, loc, "codex-02")
	if first.Action != "resume" || first.Block != "block:launch-1" {
		t.Fatalf("first resume at cap: %+v", first)
	}
	now = now.Add(50 * time.Second)
	second := summon(t, e, loc, "codex-02")
	if second.Action != "resume" || second.Block != "block:launch-2" {
		t.Fatalf("retry at cap: %+v", second)
	}
	if !slices.Equal(term.closed, []string{"block:launch-1"}) {
		t.Fatalf("closed = %v, want [block:launch-1]", term.closed)
	}
	if n, err := e.Store.PendingSummons("session:s", now); err != nil || n != 1 {
		t.Fatalf("pending = %d (err %v), want 1", n, err)
	}
}

// Retry cleanup must never close a pane that holds a live adopted agent (either
// the resumed handle itself adopting mid-race, another live agent occupying the
// block, a block adopted since the summon, or a block outside the session).
func TestSummonResumeRetryNeverClosesLiveAdoptedPane(t *testing.T) {
	t.Run("target adopted before reserve lock becomes deliver without closing pane", func(t *testing.T) {
		e, term, loc := summonWorld(t)
		now := e.Now()
		e.Now = func() time.Time { return now }
		add(t, e, departed(seed{
			Handle: "codex-02", Kind: core.Codex, Server: "unix:///fake.sock",
			BlockID: "block:gone", SessionID: "session:s", Role: architectRole,
			AgentPID: 2, AgentSessionID: "thread-2", AdoptedAt: now.Add(-time.Hour),
			Cwd: workDir(t, e, "app"),
		}, now.Add(-time.Minute)))

		first := summon(t, e, loc, "codex-02")
		if first.Action != "resume" || first.Block != "block:launch-1" {
			t.Fatalf("first resume: %+v", first)
		}
		tok1 := tokenOf(term.launches[0])
		// Adopt codex-02 in block:launch-1 right after Summon's initial unlocked
		// FindSession/agents snapshot and before reserve acquires LockLifecycle.
		calls := 0
		term.listing = func(string) {
			calls++
			if calls == 2 {
				// Second ListBlocks is loadSession inside reserve (under LockLifecycle):
				// simulate codex-02 having adopted right before reserve took the lock by
				// writing its live lease directly (matching commitAdoption's effect).
				if err := putSeed(e.Store, seed{
					Handle: "codex-02", Kind: core.Codex, Server: "unix:///fake.sock",
					BlockID: "block:launch-1", SessionID: "session:s", WindowID: "window:launch-1",
					Role: architectRole, AgentPID: 22, AgentSessionID: "thread-2",
					AdoptedAt: now.Add(10 * time.Second), Cwd: workDir(t, e, "app"),
				}); err != nil {
					t.Errorf("seed live codex-02: %v", err)
				}
				// Even if the token were somehow still on disk (e.g. adopted without COREX_SUMMON),
				// retry must never close block:launch-1.
				_ = tok1
			}
		}

		res := summon(t, e, loc, "codex-02")
		if res.Action != "deliver" || !res.Mailed || res.Block != "" {
			t.Fatalf("retry after concurrent adoption: %+v", res)
		}
		if len(term.closed) != 0 {
			t.Fatalf("closed live adopted pane: %v", term.closed)
		}
		if len(term.launches) != 1 {
			t.Fatalf("opened duplicate pane after adoption: %+v", term.launches)
		}
	})

	t.Run("target adopted in another pane reaps unadopted prior pane without touching live pane", func(t *testing.T) {
		e, term, loc := summonWorld(t)
		now := e.Now()
		e.Now = func() time.Time { return now }
		add(t, e, departed(seed{
			Handle: "codex-02", Kind: core.Codex, Server: "unix:///fake.sock",
			BlockID: "block:gone", SessionID: "session:s", Role: architectRole,
			AgentPID: 2, AgentSessionID: "thread-2", AdoptedAt: now.Add(-time.Hour),
			Cwd: workDir(t, e, "app"),
		}, now.Add(-time.Minute)))

		first := summon(t, e, loc, "codex-02")
		if first.Action != "resume" || first.Block != "block:launch-1" {
			t.Fatalf("first resume: %+v", first)
		}
		tok1 := tokenOf(term.launches[0])
		// Simulate codex-02 resuming manually in block:manual right before reserve
		// takes LockLifecycle, while block:launch-1 stays open and unadopted.
		calls := 0
		term.listing = func(string) {
			calls++
			if calls == 2 {
				term.mu.Lock()
				term.windows["block:manual"] = "window:1"
				term.mu.Unlock()
				if err := putSeed(e.Store, seed{
					Handle: "codex-02", Kind: core.Codex, Server: "unix:///fake.sock",
					BlockID: "block:manual", SessionID: "session:s", WindowID: "window:1",
					Role: architectRole, AgentPID: 24, AgentSessionID: "thread-2",
					AdoptedAt: now.Add(10 * time.Second), Cwd: workDir(t, e, "app"),
				}); err != nil {
					t.Errorf("seed live codex-02 in block:manual: %v", err)
				}
			}
		}

		res := summon(t, e, loc, "codex-02")
		if res.Action != "deliver" || !res.Mailed || res.Block != "" {
			t.Fatalf("retry after adoption in another pane: %+v", res)
		}
		if !slices.Equal(term.closed, []string{"block:launch-1"}) {
			t.Fatalf("closed = %v, want [block:launch-1]", term.closed)
		}
		if _, ok := term.windows["block:manual"]; !ok {
			t.Fatal("live adopted block:manual was closed")
		}
		if _, ok, err := e.Store.Summon(tok1); err != nil || ok {
			t.Fatalf("orphan token %s still present: ok=%v err=%v", tok1, ok, err)
		}
	})

	t.Run("explicit handle retry reaps orphan pane when handle already adopted elsewhere before retry", func(t *testing.T) {
		e, term, loc := summonWorld(t)
		now := e.Now()
		e.Now = func() time.Time { return now }
		cwd := workDir(t, e, "app")
		add(t, e, departed(seed{
			Handle: "codex-02", Kind: core.Codex, Server: "unix:///fake.sock",
			BlockID: "block:gone", SessionID: "session:s", Role: architectRole,
			AgentPID: 2, AgentSessionID: "thread-2", AdoptedAt: now.Add(-time.Hour),
			Cwd: cwd,
		}, now.Add(-time.Minute)))

		first := summon(t, e, loc, "codex-02")
		if first.Action != "resume" || first.Block != "block:launch-1" {
			t.Fatalf("first resume: %+v", first)
		}
		tok1 := tokenOf(term.launches[0])

		// Advance clock and adopt codex-02 in a different pane via real Env.Adopt
		// without consuming tok1 BEFORE the retry begins.
		now = now.Add(50 * time.Second)
		term.mu.Lock()
		term.windows["block:manual"] = "window:1"
		term.mu.Unlock()
		adopted, err := e.Adopt(context.Background(), Location{Block: "block:manual"}, core.Codex, HookInput{
			SessionID: "thread-2",
		})
		if err != nil || adopted.Agent.Handle != "codex-02" || adopted.Agent.BlockID != "block:manual" {
			t.Fatalf("adopt codex-02 in block:manual: %+v err=%v", adopted, err)
		}

		// Dry-run must not close the orphan pane or delete the orphan token.
		dry, err := e.Summon(context.Background(), loc, SummonRequest{
			Target: "codex-02", Kind: "todo", Subject: "dry", Body: "check", DryRun: true,
		})
		if err != nil || dry.Action != "deliver" || dry.Mailed {
			t.Fatalf("dry-run explicit handle deliver: %+v err=%v", dry, err)
		}
		if len(term.closed) != 0 {
			t.Fatalf("dry-run closed panes: %v", term.closed)
		}
		if _, ok, err := e.Store.Summon(tok1); err != nil || !ok {
			t.Fatalf("dry-run removed orphan token %s: ok=%v err=%v", tok1, ok, err)
		}

		// Live explicit handle delivery must mail codex-02, close the unadopted
		// prior pane, delete tok1, and leave block:manual intact.
		res := summon(t, e, loc, "codex-02")
		if res.Action != "deliver" || !res.Mailed || res.Block != "" {
			t.Fatalf("retry after prior adoption in another pane: %+v", res)
		}
		if !slices.Equal(term.closed, []string{"block:launch-1"}) {
			t.Fatalf("closed = %v, want [block:launch-1]", term.closed)
		}
		if _, ok := term.windows["block:manual"]; !ok {
			t.Fatal("live adopted block:manual was closed")
		}
		if _, ok, err := e.Store.Summon(tok1); err != nil || ok {
			t.Fatalf("orphan token %s still present: ok=%v err=%v", tok1, ok, err)
		}
	})

	t.Run("explicit handle live delivery succeeds even when orphan pane close fails", func(t *testing.T) {
		e, term, loc := summonWorld(t)
		now := e.Now()
		e.Now = func() time.Time { return now }
		cwd := workDir(t, e, "app")
		add(t, e, departed(seed{
			Handle: "codex-02", Kind: core.Codex, Server: "unix:///fake.sock",
			BlockID: "block:gone", SessionID: "session:s", Role: architectRole,
			AgentPID: 2, AgentSessionID: "thread-2", AdoptedAt: now.Add(-time.Hour),
			Cwd: cwd,
		}, now.Add(-time.Minute)))

		first := summon(t, e, loc, "codex-02")
		if first.Action != "resume" || first.Block != "block:launch-1" {
			t.Fatalf("first resume: %+v", first)
		}
		tok1 := tokenOf(term.launches[0])

		now = now.Add(50 * time.Second)
		term.mu.Lock()
		term.windows["block:manual"] = "window:1"
		term.mu.Unlock()
		if _, err := e.Adopt(context.Background(), Location{Block: "block:manual"}, core.Codex, HookInput{
			SessionID: "thread-2",
		}); err != nil {
			t.Fatalf("adopt codex-02: %v", err)
		}

		term.closeErr = errors.New("rex close transient")
		res := summon(t, e, loc, "codex-02")
		if res.Action != "deliver" || !res.Mailed {
			t.Fatalf("live delivery failed on cleanup error: %+v", res)
		}
		// Token stays on disk so a later retry can still close the unadopted pane.
		if _, ok, err := e.Store.Summon(tok1); err != nil || !ok {
			t.Fatalf("orphan token %s should stay after CloseBlock error: ok=%v err=%v", tok1, ok, err)
		}
		// Once CloseBlock recovers, a subsequent live delivery reaps the pane and token.
		term.closeErr = nil
		res2 := summon(t, e, loc, "codex-02")
		if res2.Action != "deliver" || !res2.Mailed {
			t.Fatalf("second live delivery after CloseBlock recovery: %+v", res2)
		}
		if !slices.Equal(term.closed, []string{"block:launch-1"}) {
			t.Fatalf("closed after recovery = %v, want [block:launch-1]", term.closed)
		}
		if _, ok, err := e.Store.Summon(tok1); err != nil || ok {
			t.Fatalf("orphan token %s still present after recovery: ok=%v err=%v", tok1, ok, err)
		}
	})

	t.Run("explicit handle live delivery preserves non-expired unlaunched reservation and prevents duplicate launch", func(t *testing.T) {
		e, term, loc := summonWorld(t)
		now := e.Now()
		e.Now = func() time.Time { return now }
		cwd := workDir(t, e, "app")
		add(t, e, departed(seed{
			Handle: "codex-02", Kind: core.Codex, Server: "unix:///fake.sock",
			BlockID: "block:gone", SessionID: "session:s", Role: architectRole,
			AgentPID: 2, AgentSessionID: "thread-2", AdoptedAt: now.Add(-time.Hour),
			Cwd: cwd,
		}, now.Add(-time.Minute)))

		caller, ok, err := e.agentIn(loc)
		if err != nil || !ok {
			t.Fatalf("caller agentIn: ok=%v err=%v", ok, err)
		}
		s, err := e.loadSession(context.Background(), caller.Server, caller.SessionID)
		if err != nil {
			t.Fatalf("loadSession: %v", err)
		}
		dep, ok, err := e.agentOf("codex-02")
		if err != nil || !ok {
			t.Fatalf("departed agentOf: ok=%v err=%v", ok, err)
		}

		// Caller A reserves codex-02 (unlaunched: Block == "") and pauses before Env.resume.
		tokens, err := e.reserve(context.Background(), caller, s, "todo", nil, "codex-02", []*agent{&dep}, false, nil, false)
		if err != nil || len(tokens) != 1 {
			t.Fatalf("reserve A: tokens=%v err=%v", tokens, err)
		}
		tokA := tokens[0]

		// codex-02 adopts manually in another pane while A is paused before launch.
		now = now.Add(10 * time.Second)
		term.mu.Lock()
		term.windows["block:manual"] = "window:1"
		term.mu.Unlock()
		if _, err := e.Adopt(context.Background(), Location{Block: "block:manual"}, core.Codex, HookInput{
			SessionID: "thread-2",
		}); err != nil {
			t.Fatalf("manual adopt codex-02: %v", err)
		}

		// Caller B delivers by explicit live handle: must deliver and preserve A's in-flight reservation.
		resB := summon(t, e, loc, "codex-02")
		if resB.Action != "deliver" || !resB.Mailed {
			t.Fatalf("caller B live delivery: %+v", resB)
		}
		if _, ok, err := e.Store.Summon(tokA); err != nil || !ok {
			t.Fatalf("caller B reaped A's active unlaunched reservation %s: ok=%v err=%v", tokA, ok, err)
		}

		// Manual pane departs before A resumes.
		now = now.Add(5 * time.Second)
		if err := e.Depart(context.Background(), Location{Block: "block:manual"}, HookInput{SessionID: "thread-2"}); err != nil {
			t.Fatalf("depart manual pane: %v", err)
		}

		// Caller C tries to summon now-departed codex-02: must be refused because A's reservation is still in flight.
		resC := summon(t, e, loc, "codex-02")
		if resC.Action != "refused" || !strings.Contains(resC.Reason, "already in progress") {
			t.Fatalf("caller C should be refused while A is in flight: %+v", resC)
		}

		// Caller A continues through Env.resume: launches exactly once.
		resA, err := e.resume(context.Background(), caller, s, SummonRequest{
			Target: "codex-02", Kind: "todo", Subject: "resume", Body: "go",
		}, dep, SummonResult{Parent: caller.Handle, Depth: caller.Depth + 1, Token: tokA})
		if err != nil || resA.Action != "resume" {
			t.Fatalf("caller A resume: %+v err=%v", resA, err)
		}
		if len(term.launches) != 1 {
			t.Fatalf("launches = %d, want 1", len(term.launches))
		}
	})

	t.Run("explicit handle live delivery reaps expired unlaunched reservation", func(t *testing.T) {
		e, term, loc := summonWorld(t)
		now := e.Now()
		e.Now = func() time.Time { return now }
		cwd := workDir(t, e, "app")
		add(t, e, departed(seed{
			Handle: "codex-02", Kind: core.Codex, Server: "unix:///fake.sock",
			BlockID: "block:gone", SessionID: "session:s", Role: architectRole,
			AgentPID: 2, AgentSessionID: "thread-2", AdoptedAt: now.Add(-time.Hour),
			Cwd: cwd,
		}, now.Add(-time.Minute)))

		caller, ok, err := e.agentIn(loc)
		if err != nil || !ok {
			t.Fatalf("caller agentIn: ok=%v err=%v", ok, err)
		}
		s, err := e.loadSession(context.Background(), caller.Server, caller.SessionID)
		if err != nil {
			t.Fatalf("loadSession: %v", err)
		}
		dep, ok, err := e.agentOf("codex-02")
		if err != nil || !ok {
			t.Fatalf("departed agentOf: ok=%v err=%v", ok, err)
		}
		tokens, err := e.reserve(context.Background(), caller, s, "todo", nil, "codex-02", []*agent{&dep}, false, nil, false)
		if err != nil || len(tokens) != 1 {
			t.Fatalf("reserve: tokens=%v err=%v", tokens, err)
		}
		tok := tokens[0]

		// Expire the unlaunched reservation and adopt codex-02 in another pane.
		now = now.Add(store.PendingSummonFor + time.Second)
		term.mu.Lock()
		term.windows["block:manual"] = "window:1"
		term.mu.Unlock()
		if _, err := e.Adopt(context.Background(), Location{Block: "block:manual"}, core.Codex, HookInput{
			SessionID: "thread-2",
		}); err != nil {
			t.Fatalf("manual adopt codex-02: %v", err)
		}

		res := summon(t, e, loc, "codex-02")
		if res.Action != "deliver" || !res.Mailed {
			t.Fatalf("live delivery: %+v", res)
		}
		if _, ok, err := e.Store.Summon(tok); err != nil || ok {
			t.Fatalf("expired unlaunched reservation %s was not reaped: ok=%v err=%v", tok, ok, err)
		}
	})

	t.Run("target adopted between reserve and launchLocked becomes deliver without duplicate pane", func(t *testing.T) {
		e, term, loc := summonWorld(t)
		now := e.Now()
		e.Now = func() time.Time { return now }
		add(t, e, departed(seed{
			Handle: "codex-02", Kind: core.Codex, Server: "unix:///fake.sock",
			BlockID: "block:gone", SessionID: "session:s", Role: architectRole,
			AgentPID: 2, AgentSessionID: "thread-2", AdoptedAt: now.Add(-time.Hour),
			Cwd: workDir(t, e, "app"),
		}, now.Add(-time.Minute)))

		// ListBlocks calls in Summon: 1=FindSession, 2=reserve, 3=launchLocked.
		// Simulate codex-02 adopting in another pane right before launchLocked reads layout.
		calls := 0
		term.listing = func(string) {
			calls++
			if calls == 3 {
				term.mu.Lock()
				term.windows["block:manual"] = "window:1"
				term.mu.Unlock()
				if err := putSeed(e.Store, seed{
					Handle: "codex-02", Kind: core.Codex, Server: "unix:///fake.sock",
					BlockID: "block:manual", SessionID: "session:s", WindowID: "window:1",
					Role: architectRole, AgentPID: 29, AgentSessionID: "thread-2",
					AdoptedAt: now.Add(5 * time.Second), Cwd: workDir(t, e, "app"),
				}); err != nil {
					t.Errorf("seed live codex-02: %v", err)
				}
			}
		}

		res := summon(t, e, loc, "codex-02")
		if res.Action != "deliver" || !res.Mailed || res.Block != "" {
			t.Fatalf("adopted before launchLocked: %+v", res)
		}
		if len(term.launches) != 0 || len(term.closed) != 0 {
			t.Fatalf("unexpected Rex side effects: launches=%v closed=%v", term.launches, term.closed)
		}
		if n, err := e.Store.PendingSummons("session:s", now); err != nil || n != 0 {
			t.Fatalf("pending token leaked after errAlreadyLive in launchLocked: %d err=%v", n, err)
		}
	})

	t.Run("another live agent occupying the prior launch pane is never closed", func(t *testing.T) {
		e, term, loc := summonWorld(t)
		now := e.Now()
		e.Now = func() time.Time { return now }
		add(t, e, departed(seed{
			Handle: "codex-02", Kind: core.Codex, Server: "unix:///fake.sock",
			BlockID: "block:gone", SessionID: "session:s", Role: architectRole,
			AgentPID: 2, AgentSessionID: "thread-2", AdoptedAt: now.Add(-time.Hour),
			Cwd: workDir(t, e, "app"),
		}, now.Add(-time.Minute)))

		first := summon(t, e, loc, "codex-02")
		if first.Action != "resume" || first.Block != "block:launch-1" {
			t.Fatalf("first resume: %+v", first)
		}
		tok1 := tokenOf(term.launches[0])
		// Another live agent (pi-05) now occupies block:launch-1 while codex-02 stays departed.
		add(t, e, seed{
			Handle: "pi-05", Kind: core.Pi, Server: "unix:///fake.sock",
			BlockID: "block:launch-1", SessionID: "session:s", WindowID: "window:launch-1",
			Role: "qa", AgentPID: 55, AdoptedAt: now.Add(5 * time.Second),
		})
		// Restore window mapping in fakeTerm (add sets window:1).
		term.windows["block:launch-1"] = "window:launch-1"

		now = now.Add(50 * time.Second)
		second := summon(t, e, loc, "codex-02")
		if second.Action != "resume" || second.Block != "block:launch-2" {
			t.Fatalf("retry when another live agent holds prior pane: %+v", second)
		}
		if len(term.closed) != 0 {
			t.Fatalf("closed pane occupied by live agent pi-05: %v", term.closed)
		}
		if _, ok, err := e.Store.Summon(tok1); err != nil || ok {
			t.Fatalf("stale token %s was not removed: ok=%v err=%v", tok1, ok, err)
		}
	})

	t.Run("prior launch pane adopted and then departed since summon is never closed", func(t *testing.T) {
		e, term, loc := summonWorld(t)
		now := e.Now()
		e.Now = func() time.Time { return now }
		add(t, e, departed(seed{
			Handle: "codex-02", Kind: core.Codex, Server: "unix:///fake.sock",
			BlockID: "block:gone", SessionID: "session:s", Role: architectRole,
			AgentPID: 2, AgentSessionID: "thread-2", AdoptedAt: now.Add(-time.Hour),
			Cwd: workDir(t, e, "app"),
		}, now.Add(-time.Minute)))

		first := summon(t, e, loc, "codex-02")
		if first.Action != "resume" || first.Block != "block:launch-1" {
			t.Fatalf("first resume: %+v", first)
		}
		tok1 := tokenOf(term.launches[0])
		// pi-05 adopted in block:launch-1 after tok1 was written and then departed.
		add(t, e, departed(seed{
			Handle: "pi-05", Kind: core.Pi, Server: "unix:///fake.sock",
			BlockID: "block:launch-1", SessionID: "session:s", WindowID: "window:launch-1",
			Role: "qa", AgentPID: 55, AdoptedAt: now.Add(5 * time.Second),
		}, now.Add(20*time.Second)))

		now = now.Add(50 * time.Second)
		second := summon(t, e, loc, "codex-02")
		if second.Action != "resume" || second.Block != "block:launch-2" {
			t.Fatalf("retry: %+v", second)
		}
		if len(term.closed) != 0 {
			t.Fatalf("closed pane that had been adopted since summon: %v", term.closed)
		}
		if _, ok, err := e.Store.Summon(tok1); err != nil || ok {
			t.Fatalf("stale token %s was not removed: ok=%v err=%v", tok1, ok, err)
		}
	})

	t.Run("prior launch pane moved outside session is never closed", func(t *testing.T) {
		e, term, loc := summonWorld(t)
		now := e.Now()
		e.Now = func() time.Time { return now }
		add(t, e, departed(seed{
			Handle: "codex-02", Kind: core.Codex, Server: "unix:///fake.sock",
			BlockID: "block:gone", SessionID: "session:s", Role: architectRole,
			AgentPID: 2, AgentSessionID: "thread-2", AdoptedAt: now.Add(-time.Hour),
			Cwd: workDir(t, e, "app"),
		}, now.Add(-time.Minute)))

		first := summon(t, e, loc, "codex-02")
		if first.Action != "resume" || first.Block != "block:launch-1" {
			t.Fatalf("first resume: %+v", first)
		}
		tok1 := tokenOf(term.launches[0])
		term.sessions["window:launch-1"] = "session:other"

		now = now.Add(50 * time.Second)
		second := summon(t, e, loc, "codex-02")
		if second.Action != "resume" || second.Block != "block:launch-2" {
			t.Fatalf("retry: %+v", second)
		}
		if len(term.closed) != 0 {
			t.Fatalf("closed pane outside session: %v", term.closed)
		}
		if _, ok, err := e.Store.Summon(tok1); err != nil || ok {
			t.Fatalf("stale token %s was not removed: ok=%v err=%v", tok1, ok, err)
		}
	})

	t.Run("other live peers in the session are untouched", func(t *testing.T) {
		e, term, loc := summonWorld(t)
		now := e.Now()
		e.Now = func() time.Time { return now }
		add(t, e, seed{
			Handle: "agy-03", Kind: core.Agy, Server: "unix:///fake.sock",
			BlockID: "block:agy", SessionID: "session:s", Role: architectRole,
			AgentPID: 3, AgentSessionID: "agy-3", AdoptedAt: now, Cwd: workDir(t, e, "app"),
		})
		add(t, e, departed(seed{
			Handle: "codex-02", Kind: core.Codex, Server: "unix:///fake.sock",
			BlockID: "block:gone", SessionID: "session:s", Role: architectRole,
			AgentPID: 2, AgentSessionID: "thread-2", AdoptedAt: now.Add(-time.Hour),
			Cwd: workDir(t, e, "app"),
		}, now.Add(-time.Minute)))

		summon(t, e, loc, "codex-02")
		now = now.Add(50 * time.Second)
		summon(t, e, loc, "codex-02")
		if !slices.Equal(term.closed, []string{"block:launch-1"}) {
			t.Fatalf("closed = %v, want only [block:launch-1]", term.closed)
		}
		if _, ok := term.windows["block:agy"]; !ok {
			t.Fatal("live peer agy-03 pane was removed")
		}
		if _, ok := term.windows[block]; !ok {
			t.Fatal("caller pane was removed")
		}
	})
}

// An unlaunched non-expired resume token for the same handle belongs to an
// in-flight summon between reserve and launchLocked: a racing handle retry is
// refused instead of opening a duplicate pane, until the token expires.
func TestSummonResumeRetryRefusesConcurrentUnlaunchedResume(t *testing.T) {
	e, term, loc := summonWorld(t)
	now := e.Now()
	e.Now = func() time.Time { return now }
	add(t, e, departed(seed{
		Handle: "codex-02", Kind: core.Codex, Server: "unix:///fake.sock",
		BlockID: "block:gone", SessionID: "session:s", Role: "reviewer",
		AgentPID: 2, AgentSessionID: "thread-2", AdoptedAt: now.Add(-time.Hour),
		Cwd: workDir(t, e, "app"),
	}, now.Add(-time.Minute)))

	const inFlight = "inflight-tok"
	if err := e.Store.PutSummon(inFlight, store.Summon{
		Parent: "claude-01", Depth: 1, For: "codex-02", Session: "session:s", At: now,
	}); err != nil {
		t.Fatal(err)
	}

	res := summon(t, e, loc, "codex-02")
	if res.Action != "refused" || !strings.Contains(res.Reason, "already in progress") || len(term.launches) != 0 {
		t.Fatalf("concurrent unlaunched resume: %+v launches=%d", res, len(term.launches))
	}
	if _, ok, err := e.Store.Summon(inFlight); err != nil || !ok {
		t.Fatalf("in-flight token was deleted: ok=%v err=%v", ok, err)
	}

	// Once expired, retry cleans up the stale unlaunched token and resumes.
	now = now.Add(store.PendingSummonFor + time.Second)
	res = summon(t, e, loc, "codex-02")
	if res.Action != "resume" || res.Block != "block:launch-1" || len(term.launches) != 1 {
		t.Fatalf("retry after unlaunched token expired: %+v launches=%d", res, len(term.launches))
	}
	if _, ok, err := e.Store.Summon(inFlight); err != nil || ok {
		t.Fatalf("expired unlaunched token still present: ok=%v err=%v", ok, err)
	}
}

// If closing the prior unadopted pane fails (other than ErrNotFound), retry
// aborts with an error without deleting the stale token or opening a duplicate
// pane.
func TestSummonResumeRetryAbortsWithoutDuplicateWhenCloseBlockFails(t *testing.T) {
	e, term, loc := summonWorld(t)
	now := e.Now()
	e.Now = func() time.Time { return now }
	add(t, e, departed(seed{
		Handle: "codex-02", Kind: core.Codex, Server: "unix:///fake.sock",
		BlockID: "block:gone", SessionID: "session:s", Role: "reviewer",
		AgentPID: 2, AgentSessionID: "thread-2", AdoptedAt: now.Add(-time.Hour),
		Cwd: workDir(t, e, "app"),
	}, now.Add(-time.Minute)))

	first := summon(t, e, loc, "codex-02")
	if first.Action != "resume" || first.Block != "block:launch-1" {
		t.Fatalf("first resume: %+v", first)
	}
	tok1 := tokenOf(term.launches[0])
	term.closeErr = errors.New("rex ipc timeout")

	now = now.Add(50 * time.Second)
	_, err := e.Summon(context.Background(), loc, SummonRequest{Target: "codex-02", Kind: "question", Subject: "retry", Body: "retry"})
	if err == nil || !strings.Contains(err.Error(), "block:launch-1") {
		t.Fatalf("expected close error naming block:launch-1, got %v", err)
	}
	if len(term.launches) != 1 {
		t.Fatalf("opened duplicate pane despite close failure: %+v", term.launches)
	}
	if _, ok, serr := e.Store.Summon(tok1); serr != nil || !ok {
		t.Fatalf("token %s deleted despite close failure: ok=%v err=%v", tok1, ok, serr)
	}
}

// Cross-path retry cleanup:
//   - a prior role-summon resume cleaned up by a subsequent handle retry;
//   - a council retry cleaning up a departed seat's unadopted pane without touching live seats;
//   - a design lead's single-seat role retry still refused before PendingSummonFor,
//     then reaping the expired zombie pane once PendingSummonFor elapses.
func TestSummonResumeRetryAcrossRoleHandleCouncilAndLeadExpiry(t *testing.T) {
	t.Run("role resume reaped by handle retry", func(t *testing.T) {
		e, term, loc := designLeadWorld(t)
		now := e.Now()
		e.Now = func() time.Time { return now }
		add(t, e, departed(seed{
			Handle: "codex-03", Kind: core.Codex, Server: "unix:///fake.sock",
			BlockID: "block:gone", SessionID: "session:s", Role: architectRole,
			Parent: "claude-01", Depth: 1, AgentPID: 3, AgentSessionID: "thread-3",
			AdoptedAt: now.Add(-time.Hour), Cwd: workDir(t, e, "app"),
		}, now.Add(-time.Minute)))

		first := summon(t, e, loc, architectRole, leadSeat("", "codex"))
		if first.Action != "resume" || first.Block != "block:launch-1" {
			t.Fatalf("role resume: %+v", first)
		}
		tok1 := tokenOf(term.launches[0])

		now = now.Add(50 * time.Second)
		retry := summon(t, e, loc, "codex-03", leadSeat("", ""))
		if retry.Action != "resume" || retry.Block != "block:launch-2" {
			t.Fatalf("handle retry: %+v", retry)
		}
		if !slices.Equal(term.closed, []string{"block:launch-1"}) {
			t.Fatalf("closed = %v, want [block:launch-1]", term.closed)
		}
		if _, ok, err := e.Store.Summon(tok1); err != nil || ok {
			t.Fatalf("role resume token %s still present: ok=%v err=%v", tok1, ok, err)
		}
	})

	t.Run("council retry reaps departed seat zombie pane without touching live seats", func(t *testing.T) {
		e, term, loc := summonWorld(t)
		now := e.Now()
		e.Now = func() time.Time { return now }
		e.LookPath = installedOnly(core.Codex, core.Agy, core.Claude)
		wt := workDir(t, e, "app")
		add(t, e, seed{Handle: "codex-10", Kind: core.Codex, Server: "unix:///fake.sock", BlockID: "block:seat-0", SessionID: "session:s", Role: "reviewer", AgentPID: 20, AgentSessionID: "seat-0", AdoptedAt: now, Cwd: wt})
		add(t, e, departed(seed{Handle: "agy-11", Kind: core.Agy, Server: "unix:///fake.sock", BlockID: "block:seat-1-gone", SessionID: "session:s", Role: "reviewer", AgentPID: 21, AgentSessionID: "seat-1", AdoptedAt: now.Add(-time.Hour), Cwd: wt}, now.Add(-time.Minute)))
		add(t, e, seed{Handle: "claude-12", Kind: core.Claude, Server: "unix:///fake.sock", BlockID: "block:seat-2", SessionID: "session:s", Role: "reviewer", AgentPID: 22, AgentSessionID: "seat-2", AdoptedAt: now, Cwd: wt})

		first := summon(t, e, loc, "reviewer", councilOf())
		if first.Action != "council" || seatActions(first) != "codex:deliver agy:resume claude:deliver" || first.Seats[1].Block != "block:launch-1" {
			t.Fatalf("first council: %+v", first)
		}
		tok1 := tokenOf(term.launches[0])

		now = now.Add(50 * time.Second)
		second := summon(t, e, loc, "reviewer", councilOf())
		if second.Action != "council" || seatActions(second) != "codex:deliver agy:resume claude:deliver" || second.Seats[1].Block != "block:launch-2" {
			t.Fatalf("second council: %+v", second)
		}
		if !slices.Equal(term.closed, []string{"block:launch-1"}) {
			t.Fatalf("closed = %v, want only [block:launch-1]", term.closed)
		}
		if _, ok, err := e.Store.Summon(tok1); err != nil || ok {
			t.Fatalf("stale council token %s still present: ok=%v err=%v", tok1, ok, err)
		}
		for _, liveBlock := range []string{"block:seat-0", "block:seat-2"} {
			if _, ok := term.windows[liveBlock]; !ok {
				t.Fatalf("live council seat %s was closed", liveBlock)
			}
		}
	})

	t.Run("lead role retry waits until PendingSummonFor then reaps expired zombie pane", func(t *testing.T) {
		e, term, loc := designLeadWorld(t)
		now := e.Now()
		e.Now = func() time.Time { return now }
		add(t, e, departed(seed{
			Handle: "codex-03", Kind: core.Codex, Server: "unix:///fake.sock",
			BlockID: "block:gone", SessionID: "session:s", Role: architectRole,
			Parent: "claude-01", Depth: 1, AgentPID: 3, AgentSessionID: "thread-3",
			AdoptedAt: now.Add(-time.Hour), Cwd: workDir(t, e, "app"),
		}, now.Add(-time.Minute)))

		first := summon(t, e, loc, architectRole, leadSeat("", "codex"))
		if first.Action != "resume" || first.Block != "block:launch-1" {
			t.Fatalf("first lead resume: %+v", first)
		}
		tok1 := tokenOf(term.launches[0])

		// Before expiry: seatTaken refuses and leaves pane/token intact.
		now = now.Add(50 * time.Second)
		refused := summon(t, e, loc, architectRole, leadSeat("", "codex"))
		if refused.Action != "refused" || !strings.Contains(refused.Reason, "not adopted yet") || len(term.closed) != 0 {
			t.Fatalf("lead role retry before expiry: %+v closed=%v", refused, term.closed)
		}

		// After expiry: lead role retry succeeds and cleans up expired zombie pane/token.
		now = now.Add(store.PendingSummonFor)
		retried := summon(t, e, loc, architectRole, leadSeat("", "codex"))
		if retried.Action != "resume" || retried.Block != "block:launch-2" {
			t.Fatalf("lead role retry after expiry: %+v", retried)
		}
		if !slices.Equal(term.closed, []string{"block:launch-1"}) {
			t.Fatalf("closed = %v, want [block:launch-1]", term.closed)
		}
		if _, ok, err := e.Store.Summon(tok1); err != nil || ok {
			t.Fatalf("expired token %s still present: ok=%v err=%v", tok1, ok, err)
		}
	})
}

// A dry run of a retry at SummonCap predicts resume without closing any pane or
// deleting any summon token.
func TestSummonResumeRetryDryRunTouchesNothing(t *testing.T) {
	e, term, loc := summonWorld(t)
	now := e.Now()
	e.Now = func() time.Time { return now }
	for i := 0; i < 4; i++ {
		add(t, e, seed{
			Handle: core.Handle(fmt.Sprintf("pi-%02d", i+2)), Kind: core.Pi,
			Server: "unix:///fake.sock", BlockID: fmt.Sprintf("block:peer-%d", i),
			SessionID: "session:s", Role: "qa", AgentPID: 10 + i, AdoptedAt: now,
		})
	}
	add(t, e, departed(seed{
		Handle: "codex-02", Kind: core.Codex, Server: "unix:///fake.sock",
		BlockID: "block:gone", SessionID: "session:s", Role: "reviewer",
		AgentPID: 2, AgentSessionID: "thread-2", AdoptedAt: now.Add(-time.Hour),
		Cwd: workDir(t, e, "app"),
	}, now.Add(-time.Minute)))

	first := summon(t, e, loc, "codex-02")
	if first.Action != "resume" || first.Block != "block:launch-1" {
		t.Fatalf("first resume: %+v", first)
	}
	tok1 := tokenOf(term.launches[0])
	// CloseBlock ErrNotFound simulation not needed; verify dry run closes nothing.
	now = now.Add(50 * time.Second)
	dry := summon(t, e, loc, "codex-02", func(r *SummonRequest) { r.DryRun = true })
	if dry.Action != "resume" || !dry.DryRun {
		t.Fatalf("dry-run retry: %+v", dry)
	}
	if len(term.closed) != 0 || len(term.launches) != 1 {
		t.Fatalf("dry run mutated Rex: closed=%v launches=%d", term.closed, len(term.launches))
	}
	if _, ok, err := e.Store.Summon(tok1); err != nil || !ok {
		t.Fatalf("dry run deleted token %s: ok=%v err=%v", tok1, ok, err)
	}

	// If CloseBlock reports ErrNotFound (pane closed concurrently), retry still
	// cleans up the stale token and opens the replacement pane.
	term.closeErr = rex.ErrNotFound
	retry := summon(t, e, loc, "codex-02")
	if retry.Action != "resume" || retry.Block != "block:launch-2" {
		t.Fatalf("retry when prior block already gone (ErrNotFound): %+v", retry)
	}
	if _, ok, err := e.Store.Summon(tok1); err != nil || ok {
		t.Fatalf("stale token %s still present after ErrNotFound: ok=%v err=%v", tok1, ok, err)
	}
}
