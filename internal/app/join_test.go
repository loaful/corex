package app

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/crew"
	"github.com/loaful/corex/internal/store"
)

// joinWorld has a Pi agent adopted in block:a of window:1; mates puts more
// agents in the same tab.
func joinWorld(t *testing.T, tab string, mates ...string) (Env, *fakeTerm) {
	t.Helper()
	windows := map[string]string{"block:a": "window:1", "block:z": "window:2"}
	for _, b := range mates {
		windows[b] = "window:1"
	}
	term := &fakeTerm{state: "idle", windows: windows, tabs: map[string]string{"window:1": tab, "window:2": "elsewhere"}}
	e := realAmqEnv(t, term)
	e.Crews = func(string) crew.Library { return testCrews() }
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	startPi(t, e, "block:a", "s1")
	for i, b := range mates {
		startPi(t, e, b, "m"+string(rune('1'+i)))
	}
	startPi(t, e, "block:z", "z1") // another tab: never in the way
	return e, term
}

// Joining a crew claims it for the Rex session, not the tab: the tab keeps
// following its one agent, and an agent in another tab of the session is
// briefed with the crew's conventions.
func TestJoiningACrewClaimsTheSessionAndTakesTheLead(t *testing.T) {
	e, term := joinWorld(t, "Window 1a2b3c4d")
	j, err := e.Join(context.Background(), Location{Block: "block:a"}, "Pair", "")
	if err != nil {
		t.Fatal(err)
	}
	if j.Agent.Role != "implementer" || j.Label != "implementer(pi-01)" || term.renamed["block:a"] != j.Label {
		t.Errorf("joined as %q, label %q, pane %q", j.Agent.Role, j.Label, term.renamed["block:a"])
	}
	if slices.Contains(term.renamedTabs, "window:1=pair") || term.tabs["window:1"] != "implementer(pi-01)" {
		t.Errorf("the tab should follow its agent, not name the crew: renamed %v, now %q", term.renamedTabs, term.tabs["window:1"])
	}
	if c, ok, err := e.Store.SessionCrew("session:s"); err != nil || !ok || c.Crew != "pair" || c.ClaimedBy != "pi-01" {
		t.Errorf("session crew = %+v, %v, %v; want pair claimed by pi-01", c, ok, err)
	}
	for _, want := range []string{`crew "pair"`, "shared by the agents in this Rex session", "the implementer builds, the reviewer critiques", "Your role here is implementer", "still needs reviewer", "in a new tab of this session"} {
		if !strings.Contains(j.Briefing, want) {
			t.Errorf("briefing lacks %q:\n%s", want, j.Briefing)
		}
	}
	if strings.Contains(j.Briefing, "lead:") || strings.Contains(j.Briefing, "rex split") {
		t.Errorf("the briefing carries the crew header or a split:\n%s", j.Briefing)
	}
	if r := recordOf(t, e, j.Agent.Handle); r.Role != "implementer" {
		t.Errorf("record role %q", r.Role)
	}
	notice(t, e, EventSessionStart, core.Pi, "block:a", "s1")
	if r := recordOf(t, e, j.Agent.Handle); r.Role != "implementer" {
		t.Errorf("a repeated adoption dropped the role: %q", r.Role)
	}
	// block:z is in window:2 of the same session.
	if _, n := startPi(t, e, "block:z", "z1"); !strings.Contains(n, `crew "pair"`) {
		t.Errorf("an agent in another tab of the session was not briefed with the crew:\n%s", n)
	}
}

// A session that works as one crew refuses another while other agents are in
// it, whose conventions would change under them.
func TestJoiningAnotherCrewRefusesWhileOthersAreInTheSession(t *testing.T) {
	e, term := joinWorld(t, "Window 1a2b3c4d", "block:b")
	ctx := context.Background()
	if _, err := e.Join(ctx, Location{Block: "block:a"}, "pair", ""); err != nil {
		t.Fatal(err)
	}
	_, err := e.Join(ctx, Location{Block: "block:b"}, "ship", "")
	if !errors.Is(err, ErrCrewTaken) || !strings.Contains(err.Error(), "pair") || !strings.Contains(err.Error(), "pi-01") {
		t.Fatalf("err = %v, want ErrCrewTaken naming the crew and its agents", err)
	}
	if c, _, _ := e.Store.SessionCrew("session:s"); c.Crew != "pair" {
		t.Errorf("a refused join changed the session crew to %q", c.Crew)
	}
	if r, _, _ := e.agentAt("block:b"); r.Role != "" {
		t.Errorf("a refused join took the role %q", r.Role)
	}
	if len(term.renamedTabs) > 0 && slices.Contains(term.renamedTabs, "window:1=ship") {
		t.Errorf("a tab was named after the crew: %v", term.renamedTabs)
	}
}

// The session's own crew is joined as it stands, others in it or not, and a
// role is taken without a crew; it is still briefed with the session's crew.
func TestJoiningTheSessionsOwnCrewOrARole(t *testing.T) {
	e, _ := joinWorld(t, "Window 1a2b3c4d", "block:b")
	if err := e.Store.PutSessionCrew("session:s", store.SessionCrew{Crew: "ship"}); err != nil {
		t.Fatal(err)
	}
	j, err := e.Join(context.Background(), Location{Block: "block:b"}, "ship", "qa")
	if err != nil {
		t.Fatal(err)
	}
	if j.Agent.Role != "qa" || !strings.Contains(j.Briefing, "still needs implementer, reviewer") {
		t.Errorf("joined %+v, briefing:\n%s", j.Agent, j.Briefing)
	}
	j, err = e.Join(context.Background(), Location{Block: "block:a"}, "", "Reviewer")
	if err != nil {
		t.Fatal(err)
	}
	if j.Agent.Role != "reviewer" || j.Crew.Name != "" || !strings.Contains(j.Briefing, `crew "ship"`) || strings.Contains(j.Briefing, "still needs") {
		t.Errorf("a role in a crew's session: %+v\n%s", j.Agent, j.Briefing)
	}
}

// A personal agent or a consultant never joins a crew, and a refused join
// claims nothing.
func TestStealthAgentsTakeNoCrew(t *testing.T) {
	e, _ := joinWorld(t, "Window 1a2b3c4d", "block:b")
	ctx := context.Background()
	for _, role := range []string{core.ConsultantRole, core.PersonalRole} {
		if _, err := e.Join(ctx, Location{Block: "block:a"}, "pair", role); !errors.Is(err, ErrRefused) {
			t.Errorf("join pair --role %s: %v, want ErrRefused", role, err)
		}
	}
	if _, ok, _ := e.Store.SessionCrew("session:s"); ok {
		t.Error("a refused stealth join claimed the crew")
	}
}

// Joining as the role an Epic's policy names its lead makes the agent the
// lead, whose join starts the session's watcher.
func TestJoiningAsTheLeadStartsItsWatcher(t *testing.T) {
	e, _ := joinWorld(t, "Window 1a2b")
	if err := e.Store.PutSessionPolicy(epicPolicy("session:s", fakeServer, "", "claude-90", e.Now())); err != nil {
		t.Fatal(err)
	}
	started := filepath.Join(t.TempDir(), "started")
	self := filepath.Join(t.TempDir(), "self.sh")
	if err := os.WriteFile(self, []byte("#!/bin/sh\necho \"$*\" >>'"+started+"'\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	e.SelfBin = self
	if _, err := e.Join(context.Background(), Location{Block: "block:a"}, "", implementerRole); err != nil {
		t.Fatal(err)
	}
	for end := time.Now().Add(3 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		if b, _ := os.ReadFile(started); strings.Contains(string(b), "watch") {
			return
		}
		if time.Now().After(end) {
			t.Fatal("joining as the lead did not start its watcher")
		}
	}
}

func TestJoiningNeedsACrewOrARoleThatExists(t *testing.T) {
	e, _ := joinWorld(t, "Window 1a2b")
	ctx := context.Background()
	if _, err := e.Join(ctx, Location{Block: "block:a"}, "nosuch", ""); err == nil || !strings.Contains(err.Error(), "crew list") {
		t.Errorf("unknown crew: %v", err)
	}
	if _, err := e.Join(ctx, Location{Block: "block:a"}, "", ""); err == nil {
		t.Error("a join with neither crew nor role")
	}
	if _, err := e.Join(ctx, Location{Block: "block:none"}, "pair", ""); err == nil {
		t.Error("a block without an agent joined a crew")
	}
}

// C-06: A standalone agent outside any configured Hub must not self-promote to
// the personal role via fallback to the first Hub directory or via caller-set
// ME_HUB; an unattended or summoned/launched agent must not take personal even
// inside a configured Hub; a legitimate attended agent inside a configured Hub
// (config.toml hub_dirs or $HOME/me) still takes personal and records the Hub
// policy. PreviewJoin must enforce the same boundary.
func TestTakeRolePersonalEnforcesConfiguredHubAndAttended(t *testing.T) {
	ctx := context.Background()

	mkWorld := func(t *testing.T) (Env, *fakeTerm, string, string, string) {
		t.Helper()
		hubDir, err := filepath.EvalSymlinks(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		outside, err := filepath.EvalSymlinks(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		xdg := t.TempDir()
		term := &fakeTerm{
			state:    "idle",
			windows:  map[string]string{"block:a": "window:1"},
			sessions: map[string]string{"window:1": "session:s"},
		}
		e := realAmqEnv(t, term)
		e.Crews = func(string) crew.Library { return testCrews() }
		return e, term, hubDir, outside, xdg
	}

	writeHubConfig := func(t *testing.T, xdg string, dirs ...string) {
		t.Helper()
		cfgDir := filepath.Join(xdg, "corex")
		if err := os.MkdirAll(cfgDir, 0o700); err != nil {
			t.Fatal(err)
		}
		var quoted []string
		for _, d := range dirs {
			quoted = append(quoted, `"`+d+`"`)
		}
		content := "hub_dirs = [" + strings.Join(quoted, ", ") + "]\n"
		if err := os.WriteFile(filepath.Join(cfgDir, "config.toml"), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	t.Run("outside configured hub refused without fallback to first hub", func(t *testing.T) {
		e, _, hubDir, outside, xdg := mkWorld(t)
		writeHubConfig(t, xdg, hubDir)
		e.Getenv = func(k string) string {
			if k == "XDG_CONFIG_HOME" {
				return xdg
			}
			return ""
		}
		put(t, e, seed{Handle: "pi-01", Kind: core.Pi, BlockID: "block:a", WindowID: "window:1", SessionID: "session:s", Cwd: outside, AgentPID: os.Getpid()})

		if _, err := e.PreviewJoin(ctx, Location{Block: "block:a"}, "", core.PersonalRole); err == nil {
			t.Fatal("PreviewJoin allowed outside agent to take personal role")
		}
		_, err := e.Join(ctx, Location{Block: "block:a"}, "", core.PersonalRole)
		code, reason := guardReason(err)
		if !errors.Is(err, ErrRefused) || code != "guard_denied" || reason != "personal_outside_hub" {
			t.Fatalf("Join outside hub = %v (code=%q reason=%q), want guard_denied personal_outside_hub", err, code, reason)
		}
		if r := recordOf(t, e, "pi-01"); r.Role != "" {
			t.Errorf("refused join mutated role to %q", r.Role)
		}
		if p, ok, _ := e.Store.SessionPolicy("session:s"); ok {
			t.Errorf("refused join recorded session policy %+v", p)
		}
	})

	t.Run("caller-controlled ME_HUB cannot forge Hub membership", func(t *testing.T) {
		e, _, hubDir, outside, xdg := mkWorld(t)
		writeHubConfig(t, xdg, hubDir)
		e.Getenv = func(k string) string {
			switch k {
			case "XDG_CONFIG_HOME":
				return xdg
			case "ME_HUB":
				return outside
			}
			return ""
		}
		put(t, e, seed{Handle: "pi-01", Kind: core.Pi, BlockID: "block:a", WindowID: "window:1", SessionID: "session:s", Cwd: outside, AgentPID: os.Getpid()})

		if _, err := e.PreviewJoin(ctx, Location{Block: "block:a"}, "", core.PersonalRole); err == nil {
			t.Fatal("PreviewJoin trusted caller-controlled ME_HUB")
		}
		_, err := e.Join(ctx, Location{Block: "block:a"}, "", core.PersonalRole)
		code, reason := guardReason(err)
		if !errors.Is(err, ErrRefused) || code != "guard_denied" || reason != "personal_outside_hub" {
			t.Fatalf("Join with forged ME_HUB = %v (code=%q reason=%q), want guard_denied personal_outside_hub", err, code, reason)
		}
		if r := recordOf(t, e, "pi-01"); r.Role != "" {
			t.Errorf("refused ME_HUB join mutated role to %q", r.Role)
		}
	})

	t.Run("symlink under hub pointing outside is refused", func(t *testing.T) {
		e, _, hubDir, outside, xdg := mkWorld(t)
		writeHubConfig(t, xdg, hubDir)
		link := filepath.Join(hubDir, "linked-repo")
		if err := os.Symlink(outside, link); err != nil {
			t.Fatal(err)
		}
		e.Getenv = func(k string) string {
			if k == "XDG_CONFIG_HOME" {
				return xdg
			}
			return ""
		}
		put(t, e, seed{Handle: "pi-01", Kind: core.Pi, BlockID: "block:a", WindowID: "window:1", SessionID: "session:s", Cwd: link, AgentPID: os.Getpid()})

		_, err := e.Join(ctx, Location{Block: "block:a"}, "", core.PersonalRole)
		code, reason := guardReason(err)
		if !errors.Is(err, ErrRefused) || code != "guard_denied" || reason != "personal_outside_hub" {
			t.Fatalf("Join in symlinked outside dir = %v (code=%q reason=%q), want guard_denied personal_outside_hub", err, code, reason)
		}
	})

	t.Run("unattended or launched agent inside configured hub is refused", func(t *testing.T) {
		for _, tc := range []struct {
			name       string
			seed       func(hubDir string) seed
			unattended bool
			wantReason string
		}{
			{
				name: "recorded unattended",
				seed: func(hubDir string) seed {
					return seed{Handle: "pi-01", Kind: core.Pi, BlockID: "block:a", WindowID: "window:1", SessionID: "session:s", Cwd: hubDir, Unattended: true, AgentPID: os.Getpid()}
				},
				wantReason: GuardUnattended,
			},
			{
				name: "env unattended marker",
				seed: func(hubDir string) seed {
					return seed{Handle: "pi-01", Kind: core.Pi, BlockID: "block:a", WindowID: "window:1", SessionID: "session:s", Cwd: hubDir, AgentPID: os.Getpid()}
				},
				unattended: true,
				wantReason: GuardUnattended,
			},
			{
				name: "summoned child agent",
				seed: func(hubDir string) seed {
					return seed{Handle: "pi-01", Kind: core.Pi, BlockID: "block:a", WindowID: "window:1", SessionID: "session:s", Cwd: hubDir, Parent: "claude-01", Depth: 1, AgentPID: os.Getpid()}
				},
				wantReason: core.ReasonNoPersonal,
			},
			{
				name: "launched agent",
				seed: func(hubDir string) seed {
					return seed{Handle: "pi-01", Kind: core.Pi, BlockID: "block:a", WindowID: "window:1", SessionID: "session:s", Cwd: hubDir, Launched: true, AgentPID: os.Getpid()}
				},
				wantReason: core.ReasonNoPersonal,
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				e, _, hubDir, _, xdg := mkWorld(t)
				writeHubConfig(t, xdg, hubDir)
				e.Getenv = func(k string) string {
					switch k {
					case "XDG_CONFIG_HOME":
						return xdg
					case UnattendedEnv:
						if tc.unattended {
							return "1"
						}
					}
					return ""
				}
				put(t, e, tc.seed(hubDir))
				_, err := e.Join(ctx, Location{Block: "block:a"}, "", core.PersonalRole)
				code, reason := guardReason(err)
				if !errors.Is(err, ErrRefused) || code != "guard_denied" || reason != tc.wantReason {
					t.Fatalf("%s: Join = %v (code=%q reason=%q), want guard_denied %s", tc.name, err, code, reason, tc.wantReason)
				}
			})
		}
	})

	t.Run("attended agent inside configured hub or HOME/me succeeds", func(t *testing.T) {
		// Case 1: configured in config.toml hub_dirs (subdirectory of Hub, even with bogus ME_HUB set).
		e, _, hubDir, outside, xdg := mkWorld(t)
		sub := filepath.Join(hubDir, "notes")
		if err := os.MkdirAll(sub, 0o700); err != nil {
			t.Fatal(err)
		}
		writeHubConfig(t, xdg, hubDir)
		e.Getenv = func(k string) string {
			switch k {
			case "XDG_CONFIG_HOME":
				return xdg
			case "ME_HUB":
				return outside // ignored by configuredHubOf
			}
			return ""
		}
		put(t, e, seed{Handle: "pi-01", Kind: core.Pi, BlockID: "block:a", WindowID: "window:1", SessionID: "session:s", Cwd: sub, AgentPID: os.Getpid()})

		if _, err := e.PreviewJoin(ctx, Location{Block: "block:a"}, "", core.PersonalRole); err != nil {
			t.Fatalf("PreviewJoin inside configured hub: %v", err)
		}
		j, err := e.Join(ctx, Location{Block: "block:a"}, "", core.PersonalRole)
		if err != nil {
			t.Fatalf("Join inside configured hub: %v", err)
		}
		if j.Agent.Role != core.PersonalRole {
			t.Fatalf("role = %q, want personal", j.Agent.Role)
		}
		p, ok, err := e.Store.SessionPolicy("session:s")
		if err != nil || !ok || !p.Hub() || p.HubKey != core.NewHubKey(fakeServer, hubDir) {
			t.Fatalf("policy = %+v %v %v, want HubKey %s", p, ok, err, core.NewHubKey(fakeServer, hubDir))
		}

		// Case 2: default $HOME/me when config.toml has no hub_dirs.
		e2, _, _, _, xdg2 := mkWorld(t)
		home, err := filepath.EvalSymlinks(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		homeMe := filepath.Join(home, "me")
		if err := os.MkdirAll(homeMe, 0o700); err != nil {
			t.Fatal(err)
		}
		e2.Getenv = func(k string) string {
			switch k {
			case "XDG_CONFIG_HOME":
				return xdg2
			case "HOME":
				return home
			}
			return ""
		}
		put(t, e2, seed{Handle: "pi-02", Kind: core.Pi, BlockID: "block:a", WindowID: "window:1", SessionID: "session:s", Cwd: homeMe, AgentPID: os.Getpid()})
		if _, err := e2.Join(ctx, Location{Block: "block:a"}, "", core.PersonalRole); err != nil {
			t.Fatalf("Join inside $HOME/me: %v", err)
		}
		p2, ok, err := e2.Store.SessionPolicy("session:s")
		if err != nil || !ok || !p2.Hub() || p2.HubKey != core.NewHubKey(fakeServer, homeMe) {
			t.Fatalf("HOME/me policy = %+v %v %v", p2, ok, err)
		}
	})

	t.Run("cross-hub session policy mismatch is refused", func(t *testing.T) {
		e, _, hubDir, _, xdg := mkWorld(t)
		otherHub, err := filepath.EvalSymlinks(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		writeHubConfig(t, xdg, hubDir, otherHub)
		e.Getenv = func(k string) string {
			if k == "XDG_CONFIG_HOME" {
				return xdg
			}
			return ""
		}
		putHub(t, e, "session:s", core.NewHubKey(fakeServer, otherHub))
		put(t, e, seed{Handle: "pi-01", Kind: core.Pi, BlockID: "block:a", WindowID: "window:1", SessionID: "session:s", Cwd: hubDir, AgentPID: os.Getpid()})

		_, err = e.Join(ctx, Location{Block: "block:a"}, "", core.PersonalRole)
		code, reason := guardReason(err)
		if !errors.Is(err, ErrRefused) || code != "guard_denied" || reason != core.ReasonPersonalOutsideHub {
			t.Fatalf("cross-hub Join = %v (code=%q reason=%q), want guard_denied %s", err, code, reason, core.ReasonPersonalOutsideHub)
		}
		if r := recordOf(t, e, "pi-01"); r.Role != "" {
			t.Errorf("refused cross-hub join mutated role to %q", r.Role)
		}
	})
}
