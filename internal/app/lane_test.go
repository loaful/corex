package app

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/store"
)

// lanePrefix reports whether cmd's env prefix, before its program,
// sets LaneEnv=delegated; anywhere else (a brief quoting it) does not count.
func lanePrefix(cmd []string) bool {
	if len(cmd) == 0 || cmd[0] != "env" {
		return false
	}
	for _, a := range cmd[1:] {
		if !strings.Contains(a, "=") {
			return false
		}
		if a == LaneEnv+"="+LaneDelegated {
			return true
		}
	}
	return false
}

func mentionsLane(cmd []string) bool {
	return strings.Contains(strings.Join(cmd, " "), LaneEnv)
}

// Every Epic is delegated, whoever asked for it: both its agents' commands
// carry the marker in their own env prefix (the program still follows it),
// and the session's policy is recorded with who opened it. The personal
// caller's record and the adapter's own environment are left as they were,
// an inherited marker included.
func TestOpenEpicRunsItsAgentsUnattended(t *testing.T) {
	for name, req := range map[string]func(goal string) EpicRequest{
		"goal contract": func(goal string) EpicRequest { return EpicRequest{Name: "login", Dir: filepath.Dir(goal), Goal: goal} },
		"user's words": func(goal string) EpicRequest {
			return EpicRequest{Name: "login", Dir: filepath.Dir(goal), Asked: "开个 Epic"}
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv(LaneEnv, "1") // the personal agent inherited it
			e, term, loc, goal := openEpicWorld(t)
			now := time.Date(2026, 11, 15, 1, 0, 0, 0, time.UTC)
			e.Now = func() time.Time { return now }
			adoptPane(t, e, "block:epic-1-1", "claude-03", implementerRole)
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			op, err := asPane(e, loc.Block).ResolveOperator(locEnv(loc, LaneEnv, os.Getenv(LaneEnv)))
			if err != nil {
				t.Fatal(err)
			}
			if _, err := e.OpenEpicFor(ctx, op, req(goal)); err != nil {
				t.Fatal(err)
			}
			panes := term.sessions_[0].panes
			if len(panes) != 1 {
				t.Fatalf("%d panes, want the lead's alone", len(panes))
			}
			if cmd := panes[0].Command; !lanePrefix(cmd) || program(cmd)[0] != "claude" {
				t.Errorf("lead command %q: want %s=1 in its env prefix before claude", cmd, LaneEnv)
			}
			p, ok, err := e.Store.SessionPolicy("session:epic-1")
			want := store.SessionPolicy{Kind: store.PolicyEpic, SessionID: "session:epic-1", Server: fakeServer, LeadRole: implementerRole, Delegated: true, CreatedBy: "claude-01", CreatedAt: now}
			if err != nil || !ok || !reflect.DeepEqual(p, want) {
				t.Errorf("policy %+v ok=%v err=%v, want %+v", p, ok, err, want)
			}
			if me, _, _ := e.agentAt(loc.Block); me.Delegated {
				t.Errorf("the personal caller was marked delegated: %+v", me)
			}
			if got := os.Getenv(LaneEnv); got != "1" {
				t.Errorf("the adapter's environment changed: %s=%q", LaneEnv, got)
			}
		})
	}
}

// putPolicy records session as an Epic's, as epic would.
func putPolicy(t *testing.T, e Env, session string) {
	t.Helper()
	if err := e.Store.PutSessionPolicy(store.SessionPolicy{Kind: store.PolicyEpic, SessionID: session, Delegated: true, CreatedBy: "claude-09", CreatedAt: e.Now()}); err != nil {
		t.Fatal(err)
	}
}

// Every agent but a personal one that the adapter starts works in the
// delegated lane: in an Epic's session, for a delegated caller, and for a
// caller outside any Epic alike. The summon token stays the first
// assignment, which binds the launch to its adoption.
func TestSummonStartsDelegated(t *testing.T) {
	asked := func(r *SummonRequest) { r.Asked = "开个 implementer"; r.Harness = "claude" }
	cases := []struct {
		name   string
		setup  func(t *testing.T, e Env, loc Location)
		target string
		want   bool
	}{
		{"epic session", func(t *testing.T, e Env, _ Location) { putPolicy(t, e, "session:s") }, "implementer", true},
		{"delegated caller", func(t *testing.T, e Env, loc Location) {
			me, _, _ := e.agentAt(loc.Block)
			me.Delegated = true
			add(t, e, seedOf(me))
		}, "implementer", true},
		{"no epic", func(*testing.T, Env, Location) {}, "implementer", true},
		{"another session's epic", func(t *testing.T, e Env, _ Location) { putPolicy(t, e, "session:other") }, "implementer", true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			e, term, loc := summonWorld(t)
			c.setup(t, e, loc)
			res := summon(t, e, loc, c.target, asked)
			if res.Action != "start" {
				t.Fatalf("%+v", res)
			}
			l := term.launches[0]
			if got := lanePrefix(l.Command); got != c.want || got != mentionsLane(l.Command) {
				t.Fatalf("launch %q: delegated %v, want %v", l.Command, got, c.want)
			}
			if !strings.HasPrefix(l.Command[1], SummonEnv+"=") || tokenOf(l) != res.Token || launchProgram(l)[0] != "claude" {
				t.Fatalf("launch %q: the token is not the first assignment, or the program moved", l.Command)
			}
			rec := adoptUnattendedLaunch(t, e, term, l, "s-"+c.name)
			if rec.Delegated != c.want {
				t.Errorf("adopted %+v: delegated %v, want %v", rec, rec.Delegated, c.want)
			}
		})
	}
}

// A resumed worker works in the delegated lane, whether or not it was
// recorded so and whatever its session; a resumed personal agent never
// does, whoever resumes it.
func TestSummonResumesDelegatedWorkersButNeverAPersonalAgent(t *testing.T) {
	gone := func(e Env, h core.Handle, role string, delegated bool) seed {
		return departed(seed{Handle: h, Kind: core.Claude, Server: "unix:///fake.sock", BlockID: "block:gone", SessionID: "session:s", Role: role, AgentPID: 7, AgentSessionID: "conv-" + string(h), AdoptedAt: e.Now().Add(-time.Hour), Cwd: workDir(t, e, "app"), Delegated: delegated}, e.Now().Add(-time.Minute))
	}
	t.Run("worker that ran delegated", func(t *testing.T) {
		e, term, loc := summonWorld(t)
		add(t, e, gone(e, "claude-07", "implementer", true))
		if res := summon(t, e, loc, "claude-07"); res.Action != "resume" || !lanePrefix(term.launches[0].Command) {
			t.Fatalf("%+v launch %q", res, term.launches)
		}
		if l := term.launches[0]; tokenOf(l) == "" || launchProgram(l)[0] != "claude" || !strings.Contains(strings.Join(launchProgram(l), " "), "--resume conv-claude-07") {
			t.Fatalf("launch %q", l.Command)
		}
	})
	t.Run("worker recorded outside the delegated lane", func(t *testing.T) {
		e, term, loc := summonWorld(t)
		add(t, e, gone(e, "claude-07", "implementer", false))
		if res := summon(t, e, loc, "claude-07"); res.Action != "resume" || !lanePrefix(term.launches[0].Command) {
			t.Fatalf("%+v launch %q", res, term.launches)
		}
	})
	t.Run("worker in an epic's session", func(t *testing.T) {
		e, term, loc := summonWorld(t)
		putPolicy(t, e, "session:s")
		add(t, e, gone(e, "claude-07", "implementer", false))
		if res := summon(t, e, loc, "claude-07"); res.Action != "resume" || !lanePrefix(term.launches[0].Command) {
			t.Fatalf("%+v launch %q", res, term.launches)
		}
		// Its record learns it at adoption, from the session's policy.
		rec := adoptLaunch(t, e, term, term.launches[0], core.Claude, "conv-claude-07") // its hook without the marker
		if rec.Handle != "claude-07" || !rec.Delegated {
			t.Fatalf("resumed as %+v", rec)
		}
	})
	// The gateway keeps a worker's mail, and so its summon, from a personal
	// agent; the decision refuses it on its own all the same.
	t.Run("personal agent", func(t *testing.T) {
		e, _, _ := summonWorld(t)
		putPolicy(t, e, "session:s")
		if launchDelegated(core.PersonalRole) {
			t.Error("a personal agent resumes in the delegated lane")
		}
		rec := gone(e, "claude-05", core.PersonalRole, true).asAgent()
		if cmd, ok := reviveCommand(rec, core.Launch{}, "P", launchDelegated(rec.Role), slices.Clip); !ok || mentionsLane(cmd) {
			t.Errorf("a personal agent's resume command %q", cmd)
		}
	})
}

// adoptUnattendedLaunch plays the launched pane's first hook, its
// environment carrying the marker exactly when the launch command set it.
func adoptUnattendedLaunch(t *testing.T, e Env, term *fakeTerm, l launch, session string) agent {
	t.Helper()
	term.mu.Lock()
	term.label = l.Label
	term.mu.Unlock()
	a, err := e.Adopt(context.Background(), Location{Block: l.Block}, core.Claude, HookInput{SessionID: session, SummonToken: tokenOf(l), Delegated: lanePrefix(l.Command)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = e.AMQ.RetireHandle(context.Background(), e.Paths.Root(), string(a.Agent.Handle)) })
	return a.Agent
}

// An unreadable Epic policy starts nothing: the launch is not made attended
// by default, and its reservation is released.
func TestSummonStartsNothingOnAnUnreadablePolicy(t *testing.T) {
	e, term, loc := summonWorld(t)
	putPolicy(t, e, "session:s")
	if err := os.WriteFile(filepath.Join(e.Paths.SessionDir("session:s"), "policy.json"), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := e.Summon(context.Background(), loc, SummonRequest{Target: "implementer", Kind: "question", Subject: "s", Body: "b", Asked: "开个 implementer", Harness: "claude"})
	if err == nil || !strings.Contains(err.Error(), "Epic policy") {
		t.Fatalf("err %v", err)
	}
	if len(term.launches) != 0 {
		t.Fatalf("launched: %+v", term.launches)
	}
	if n, _ := e.Store.PendingSummons("session:s", e.Now()); n != 0 {
		t.Fatalf("pending reservations: %d", n)
	}
}

// Adoption records an agent delegated from its hook's environment or its
// session's policy, and keeps it across a repeated hook; a personal agent is
// never recorded so, marker or policy. `env` exports the marker to an
// delegated agent's shells and says nothing of it to anyone else.
func TestAdoptRecordsUnattendedAndEnvExportsIt(t *testing.T) {
	adopt := func(t *testing.T, e Env, term *fakeTerm, block, label, session string, in HookInput) agent {
		t.Helper()
		term.mu.Lock()
		term.label = label
		term.windows[block] = "window:1"
		term.mu.Unlock()
		in.SessionID = session
		a, err := e.Adopt(context.Background(), Location{Block: block}, core.Claude, in)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _, _ = e.AMQ.RetireHandle(context.Background(), e.Paths.Root(), string(a.Agent.Handle)) })
		return a.Agent
	}
	exports := func(t *testing.T, e Env, block string) string {
		t.Helper()
		out, err := e.Exports(Location{Block: block})
		if err != nil {
			t.Fatal(err)
		}
		return out
	}

	e, term, _ := summonWorld(t)
	rec := adopt(t, e, term, "block:w", "implementer | x", "conv-w", HookInput{Delegated: true})
	if !rec.Delegated {
		t.Fatalf("launched with the marker, adopted as %+v", rec)
	}
	if out := exports(t, e, "block:w"); !strings.Contains(out, " "+LaneEnv+"="+LaneDelegated) || !strings.HasPrefix(out, "export ") {
		t.Errorf("env for an delegated worker: %q", out)
	}
	if again := adopt(t, e, term, "block:w", "implementer(claude-02) | x", "conv-w", HookInput{}); !again.Delegated || again.Handle != rec.Handle {
		t.Errorf("a repeated hook without the marker dropped it: %+v", again)
	}

	// A worker outside any Epic is not recorded delegated, but its role is
	// not personal, so its lane is delegated (laneOf) and env exports it.
	plain := adopt(t, e, term, "block:p", "implementer | y", "conv-p", HookInput{})
	if out := exports(t, e, "block:p"); plain.Delegated || !strings.Contains(out, " "+LaneEnv+"="+LaneDelegated) {
		t.Errorf("a worker outside any Epic: %+v, env %q", plain, out)
	}

	e2, term2, _ := summonWorld(t)
	putPolicy(t, e2, "session:s")
	if rec := adopt(t, e2, term2, "block:w", "implementer | x", "conv-w", HookInput{}); !rec.Delegated {
		t.Errorf("a worker adopted in an Epic's session: %+v", rec)
	}
	// A personal agent lives in a session of its own (C25), never the Epic's.
	term2.mu.Lock()
	term2.sessions = map[string]string{"window:1": "session:me"}
	term2.mu.Unlock()
	for _, in := range []HookInput{{}, {Delegated: true}} {
		me := adopt(t, e2, term2, "block:me", "personal", "conv-me", in)
		if me.Role != core.PersonalRole || me.Delegated {
			t.Errorf("a personal agent (hook marker %v) adopted as %+v", in.Delegated, me)
		}
		if out := exports(t, e2, "block:me"); mentionsLane([]string{out}) {
			t.Errorf("env for a personal agent mentions the marker: %q", out)
		}
	}
}
