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
// ME_HUB, XDG_CONFIG_HOME, or HOME; an unattended or summoned/launched agent
// must not take personal even inside a configured Hub; a legitimate attended
// agent inside an operator-configured Hub (config.toml hub_dirs or operator
// home ~/me) still takes personal and preserves nested session Hub policies.
// PreviewJoin must enforce the same boundary.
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

	writeHubConfig := func(t *testing.T, e Env, xdg string, dirs ...string) string {
		t.Helper()
		cfgDir := filepath.Join(xdg, "corex")
		if err := os.MkdirAll(cfgDir, 0o700); err != nil {
			t.Fatal(err)
		}
		var quoted []string
		for _, d := range dirs {
			quoted = append(quoted, `"`+d+`"`)
		}
		cfgPath := filepath.Join(cfgDir, "config.toml")
		content := "hub_dirs = [" + strings.Join(quoted, ", ") + "]\n"
		if err := os.WriteFile(cfgPath, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := recordOperatorHubConfig(e.HubRegistryDir, cfgPath); err != nil {
			t.Fatal(err)
		}
		return cfgPath
	}

	t.Run("outside configured hub refused without fallback to first hub", func(t *testing.T) {
		e, _, hubDir, outside, xdg := mkWorld(t)
		writeHubConfig(t, e, xdg, hubDir)
		put(t, e, seed{Handle: "pi-01", Kind: core.Pi, BlockID: "block:a", WindowID: "window:1", SessionID: "session:s", Cwd: outside, AgentPID: os.Getpid()})

		if _, err := e.PreviewJoin(ctx, Location{Block: "block:a"}, "", core.PersonalRole); err == nil {
			t.Fatal("PreviewJoin allowed outside agent to take personal role")
		}
		_, err := e.Join(ctx, Location{Block: "block:a"}, "", core.PersonalRole)
		code, reason := guardReason(err)
		if !errors.Is(err, ErrRefused) || code != "guard_denied" || reason != core.ReasonPersonalOutsideHub {
			t.Fatalf("Join outside hub = %v (code=%q reason=%q), want guard_denied %s", err, code, reason, core.ReasonPersonalOutsideHub)
		}
		if r := recordOf(t, e, "pi-01"); r.Role != "" {
			t.Errorf("refused join mutated role to %q", r.Role)
		}
		if p, ok, _ := e.Store.SessionPolicy("session:s"); ok {
			t.Errorf("refused join recorded session policy %+v", p)
		}
	})

	t.Run("caller environment ME_HUB XDG_CONFIG_HOME and HOME cannot forge admission", func(t *testing.T) {
		e, _, hubDir, outside, xdg := mkWorld(t)
		writeHubConfig(t, e, xdg, hubDir)

		// Attacker crafts a hostile XDG_CONFIG_HOME listing outside AND a hostile HOME with me -> outside.
		evilXDG := t.TempDir()
		if err := os.MkdirAll(filepath.Join(evilXDG, "corex"), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(evilXDG, "corex", "config.toml"), []byte("hub_dirs = [\""+outside+"\"]\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		evilHome := t.TempDir()
		if err := os.Symlink(outside, filepath.Join(evilHome, "me")); err != nil {
			t.Fatal(err)
		}
		e.Getenv = func(k string) string {
			switch k {
			case "ME_HUB":
				return outside
			case "XDG_CONFIG_HOME":
				return evilXDG
			case "HOME":
				return evilHome
			}
			return ""
		}
		put(t, e, seed{Handle: "pi-01", Kind: core.Pi, BlockID: "block:a", WindowID: "window:1", SessionID: "session:s", Cwd: outside, AgentPID: os.Getpid()})

		if _, err := e.PreviewJoin(ctx, Location{Block: "block:a"}, "", core.PersonalRole); err == nil {
			t.Fatal("PreviewJoin trusted caller-controlled environment")
		}
		_, err := e.Join(ctx, Location{Block: "block:a"}, "", core.PersonalRole)
		code, reason := guardReason(err)
		if !errors.Is(err, ErrRefused) || code != "guard_denied" || reason != core.ReasonPersonalOutsideHub {
			t.Fatalf("Join with forged env = %v (code=%q reason=%q), want guard_denied %s", err, code, reason, core.ReasonPersonalOutsideHub)
		}
		if r := recordOf(t, e, "pi-01"); r.Role != "" {
			t.Errorf("refused forged-env join mutated role to %q", r.Role)
		}

		// Even with no hub registry entry, hostile HOME/XDG_CONFIG_HOME/ME_HUB cannot bypass OperatorHome.
		e2, _, _, outside2, _ := mkWorld(t)
		e2.Getenv = e.Getenv
		put(t, e2, seed{Handle: "pi-02", Kind: core.Pi, BlockID: "block:a", WindowID: "window:1", SessionID: "session:s", Cwd: outside2, AgentPID: os.Getpid()})
		_, err = e2.Join(ctx, Location{Block: "block:a"}, "", core.PersonalRole)
		code, reason = guardReason(err)
		if !errors.Is(err, ErrRefused) || code != "guard_denied" || reason != core.ReasonPersonalOutsideHub {
			t.Fatalf("Join with forged env and no registry = %v (code=%q reason=%q), want guard_denied %s", err, code, reason, core.ReasonPersonalOutsideHub)
		}
	})

	t.Run("tampered hub registry fails closed", func(t *testing.T) {
		e, _, hubDir, _, _ := mkWorld(t)
		if err := os.MkdirAll(e.HubRegistryDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink("/etc/hosts", filepath.Join(e.HubRegistryDir, "config.json")); err != nil {
			t.Fatal(err)
		}
		put(t, e, seed{Handle: "pi-01", Kind: core.Pi, BlockID: "block:a", WindowID: "window:1", SessionID: "session:s", Cwd: hubDir, AgentPID: os.Getpid()})
		if _, err := e.Join(ctx, Location{Block: "block:a"}, "", core.PersonalRole); err == nil {
			t.Fatal("symlinked hub registry entry did not fail closed")
		}
	})

	t.Run("symlink under hub pointing outside is refused", func(t *testing.T) {
		e, _, hubDir, outside, xdg := mkWorld(t)
		writeHubConfig(t, e, xdg, hubDir)
		link := filepath.Join(hubDir, "linked-repo")
		if err := os.Symlink(outside, link); err != nil {
			t.Fatal(err)
		}
		put(t, e, seed{Handle: "pi-01", Kind: core.Pi, BlockID: "block:a", WindowID: "window:1", SessionID: "session:s", Cwd: link, AgentPID: os.Getpid()})

		_, err := e.Join(ctx, Location{Block: "block:a"}, "", core.PersonalRole)
		code, reason := guardReason(err)
		if !errors.Is(err, ErrRefused) || code != "guard_denied" || reason != core.ReasonPersonalOutsideHub {
			t.Fatalf("Join in symlinked outside dir = %v (code=%q reason=%q), want guard_denied %s", err, code, reason, core.ReasonPersonalOutsideHub)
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
				writeHubConfig(t, e, xdg, hubDir)
				e.Getenv = func(k string) string {
					if k == UnattendedEnv && tc.unattended {
						return "1"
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

	t.Run("attended agent inside operator-configured hub or operator home/me succeeds", func(t *testing.T) {
		// Case 1: configured in operator config.toml hub_dirs (subdirectory of Hub, even with hostile env vars).
		e, _, hubDir, outside, xdg := mkWorld(t)
		sub := filepath.Join(hubDir, "notes")
		if err := os.MkdirAll(sub, 0o700); err != nil {
			t.Fatal(err)
		}
		writeHubConfig(t, e, xdg, hubDir)
		e.Getenv = func(k string) string {
			switch k {
			case "ME_HUB", "XDG_CONFIG_HOME", "HOME":
				return outside // ignored by operatorHubDirs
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

		// Case 2: default operatorHome/me when no registry entry or config.toml exists, ignoring caller env.
		e2, _, _, outside2, _ := mkWorld(t)
		opHome, err := filepath.EvalSymlinks(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		homeMe := filepath.Join(opHome, "me")
		if err := os.MkdirAll(homeMe, 0o700); err != nil {
			t.Fatal(err)
		}
		e2.OperatorHome = func() (string, error) { return opHome, nil }
		e2.Getenv = func(k string) string {
			switch k {
			case "ME_HUB", "XDG_CONFIG_HOME", "HOME":
				return outside2
			}
			return ""
		}
		put(t, e2, seed{Handle: "pi-02", Kind: core.Pi, BlockID: "block:a", WindowID: "window:1", SessionID: "session:s", Cwd: homeMe, AgentPID: os.Getpid()})
		if _, err := e2.Join(ctx, Location{Block: "block:a"}, "", core.PersonalRole); err != nil {
			t.Fatalf("Join inside operatorHome/me: %v", err)
		}
		p2, ok, err := e2.Store.SessionPolicy("session:s")
		if err != nil || !ok || !p2.Hub() || p2.HubKey != core.NewHubKey(fakeServer, homeMe) {
			t.Fatalf("operatorHome/me policy = %+v %v %v", p2, ok, err)
		}
	})

	t.Run("nested configured hub preserves existing session policy when parent appears earlier", func(t *testing.T) {
		e, _, parentHub, _, xdg := mkWorld(t)
		nestedHub := filepath.Join(parentHub, "team")
		if err := os.MkdirAll(nestedHub, 0o700); err != nil {
			t.Fatal(err)
		}
		// Parent listed before nested Hub in config.toml hub_dirs.
		writeHubConfig(t, e, xdg, parentHub, nestedHub)
		nestedKey := core.NewHubKey(fakeServer, nestedHub)
		putHub(t, e, "session:s", nestedKey)
		put(t, e, seed{Handle: "pi-01", Kind: core.Pi, BlockID: "block:a", WindowID: "window:1", SessionID: "session:s", Cwd: nestedHub, AgentPID: os.Getpid()})

		if _, err := e.PreviewJoin(ctx, Location{Block: "block:a"}, "", core.PersonalRole); err != nil {
			t.Fatalf("PreviewJoin in nested session hub: %v", err)
		}
		j, err := e.Join(ctx, Location{Block: "block:a"}, "", core.PersonalRole)
		if err != nil {
			t.Fatalf("Join in nested session hub: %v", err)
		}
		if j.Agent.Role != core.PersonalRole {
			t.Fatalf("role = %q, want personal", j.Agent.Role)
		}
		if p, ok, _ := e.Store.SessionPolicy("session:s"); !ok || p.HubKey != nestedKey {
			t.Fatalf("session policy = %+v %v, want preserved %s", p, ok, nestedKey)
		}
	})

	t.Run("cross-hub session policy mismatch is refused", func(t *testing.T) {
		e, _, hubDir, _, xdg := mkWorld(t)
		otherHub, err := filepath.EvalSymlinks(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		writeHubConfig(t, e, xdg, hubDir, otherHub)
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

	t.Run("no-env passwd lookup and durable custom XDG registry", func(t *testing.T) {
		// 1. Real defaultOperatorHome() ignores a poisoned HOME env variable:
		// returns the OS account home (not fakeHome) or fails closed if the
		// passwd database has no entry for the current UID (e.g. osusergo on macOS).
		fakeHome := t.TempDir()
		t.Setenv("HOME", fakeHome)
		gotHome, err := defaultOperatorHome()
		if err != nil {
			if !strings.Contains(err.Error(), "no passwd entry") {
				t.Fatalf("defaultOperatorHome() unexpected err: %v", err)
			}
			if gotHome != "" {
				t.Fatalf("defaultOperatorHome() returned %q alongside error %v", gotHome, err)
			}
		} else if gotHome == "" || gotHome == fakeHome {
			t.Fatalf("defaultOperatorHome() = %q, must not return poisoned HOME %q", gotHome, fakeHome)
		}

		// 2. Linux CGO_ENABLED=0 passwd parser matches numeric UID and fails closed when absent.
		passwdData := "# comment\nroot:x:0:0:root:/root:/bin/sh\nalice:x:1001:1001:Alice:/home/alice:/bin/zsh\n"
		if h, err := lookupPasswdHomeFrom(strings.NewReader(passwdData), 1001); err != nil || h != "/home/alice" {
			t.Fatalf("lookupPasswdHomeFrom(1001) = %q, %v; want /home/alice", h, err)
		}
		if h, err := lookupPasswdHomeFrom(strings.NewReader(passwdData), 9999); err == nil {
			t.Fatalf("lookupPasswdHomeFrom(9999) = %q, nil; want error for absent UID", h)
		}

		// 3. Missing account home with no recorded config fails closed even with hostile HOME/ME_HUB/XDG_CONFIG_HOME.
		e, _, hubDir, outside, xdg := mkWorld(t)
		e.OperatorHome = func() (string, error) { return "", errors.New("no passwd entry for uid") }
		e.Getenv = func(k string) string {
			switch k {
			case "HOME", "ME_HUB", "XDG_CONFIG_HOME":
				return outside
			}
			return ""
		}
		put(t, e, seed{Handle: "pi-01", Kind: core.Pi, BlockID: "block:a", WindowID: "window:1", SessionID: "session:s", Cwd: outside, AgentPID: os.Getpid()})
		if _, err := e.Join(ctx, Location{Block: "block:a"}, "", core.PersonalRole); err == nil {
			t.Fatal("missing passwd entry with no recorded config must fail closed")
		}

		// When an operator config IS recorded, admission works even without a passwd entry.
		writeHubConfig(t, e, xdg, hubDir)
		put(t, e, seed{Handle: "pi-02", Kind: core.Pi, BlockID: "block:a", WindowID: "window:1", SessionID: "session:s", Cwd: hubDir, AgentPID: os.Getpid()})
		if _, err := e.Join(ctx, Location{Block: "block:a"}, "", core.PersonalRole); err != nil {
			t.Fatalf("recorded operator config without passwd entry: %v", err)
		}

		// 4. Durable production registry path lives under operator home (outside /tmp), surviving /tmp wipes.
		opHome, err := filepath.EvalSymlinks(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		durableDir := operatorHubRegistryDirFor(defaultFenceRoot, opHome, nil)
		wantDurable := filepath.Join(opHome, ".config", "corex", "operator-hub")
		if durableDir != wantDurable {
			t.Fatalf("operatorHubRegistryDirFor(/tmp, opHome, nil) = %q, want %q", durableDir, wantDurable)
		}
		customXDG := t.TempDir()
		customCfg := filepath.Join(customXDG, "corex", "config.toml")
		if err := os.MkdirAll(filepath.Dir(customCfg), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(customCfg, []byte("hub_dirs = [\""+hubDir+"\"]\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := recordOperatorHubConfig(durableDir, customCfg); err != nil {
			t.Fatalf("recordOperatorHubConfig(durable): %v", err)
		}
		e3, _, _, _, _ := mkWorld(t)
		e3.HubRegistryDir = durableDir
		e3.OperatorHome = func() (string, error) { return opHome, nil }
		put(t, e3, seed{Handle: "pi-03", Kind: core.Pi, BlockID: "block:a", WindowID: "window:1", SessionID: "session:s", Cwd: hubDir, AgentPID: os.Getpid()})
		if _, err := e3.Join(ctx, Location{Block: "block:a"}, "", core.PersonalRole); err != nil {
			t.Fatalf("Join using durable custom XDG registry: %v", err)
		}
	})
}
