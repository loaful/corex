package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/loaful/corex/internal/amq"
	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/crew"
	"github.com/loaful/corex/internal/hub"
	"github.com/loaful/corex/internal/store"
)

// summonLogLines reads summon.log entries made by handle h, newest last.
func summonLogLines(e Env, h core.Handle) ([]string, error) {
	b, err := os.ReadFile(filepath.Join(e.Paths.Logs(), "summon.log"))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []string
	for _, line := range strings.Split(strings.TrimSpace(string(b)), "\n") {
		var m map[string]any
		if json.Unmarshal([]byte(line), &m) != nil || m["summoner"] != string(h) {
			continue
		}
		var hs []string
		if arr, ok := m["handles"].([]any); ok {
			for _, x := range arr {
				hs = append(hs, fmt.Sprint(x))
			}
		}
		slices.Sort(hs)
		out = append(out, fmt.Sprintf("%s %s %s -> %s: %s", m["at"], m["action"], m["target"], strings.Join(hs, ","), m["subject"]))
	}
	return out, nil
}

// summonWorld is a session with the caller claude-01 (the user's agent,
// depth 0) in block:a, and records the test adds. Mailboxes are real amq.
func summonWorld(t *testing.T) (Env, *fakeTerm, Location) {
	t.Helper()
	term := &fakeTerm{state: "idle", windows: map[string]string{block: "window:1"}, tabs: map[string]string{"window:1": "Work"}, rows: map[string]int{block: 40}}
	e := realAmqEnv(t, term)
	now := time.Date(2026, 11, 10, 3, 0, 0, 0, time.UTC)
	e.Now = func() time.Time { return now }
	e.TranscriptHome = t.TempDir()
	trustTemp(t, e)
	trustAgy(t, e, workDir(t, e, "app"))
	add(t, e, seed{Handle: "claude-01", Kind: core.Claude, Server: "unix:///fake.sock", BlockID: block, SessionID: "session:s", WindowID: "window:1", AgentPID: term.fgPID, AdoptedAt: now, Cwd: workDir(t, e, "app")})
	return e, term, Location{Block: block}
}

func add(t *testing.T, e Env, r seed) {
	t.Helper()
	if err := putSeed(e.Store, r); err != nil {
		t.Fatal(err)
	}
	if err := e.AMQ.EnsureMailbox(context.Background(), e.Paths.Root(), string(r.Handle)); err != nil {
		t.Fatal(err)
	}
	if r.Live() {
		e.Rex.(*fakeTerm).windows[r.BlockID] = "window:1"
	}
}

func departed(r seed, at time.Time) seed {
	r.DepartedAt = &at
	r.DepartReason = store.DepartSessionEnd
	return r
}

func unread(t *testing.T, e Env, h string) []string {
	t.Helper()
	ids, err := amq.Unread(e.Paths.Root(), h)
	if err != nil {
		t.Fatal(err)
	}
	return ids
}

// tokenOf is the summon token a launch carries in its environment.
func tokenOf(l launch) string {
	c := unfence(l.Command)
	if len(c) < 2 {
		return ""
	}
	return strings.TrimPrefix(c[1], SummonEnv+"=")
}

// launchProgram is the launch command after its env prefix.
func launchProgram(l launch) []string { return program(l.Command) }

// program is cmd after an env prefix and its assignments.
func program(cmd []string) []string {
	cmd = unfence(cmd)
	if len(cmd) == 0 || cmd[0] != "env" {
		return cmd
	}
	for i, a := range cmd[1:] {
		if !strings.Contains(a, "=") {
			return cmd[1+i:]
		}
	}
	return nil
}

// adoptLaunch plays the harness's first hook for a launched pane.
func adoptLaunch(t *testing.T, e Env, term *fakeTerm, l launch, kind core.Kind, session string) agent {
	t.Helper()
	term.mu.Lock()
	term.label = l.Label
	term.mu.Unlock()
	a, err := e.Adopt(context.Background(), Location{Block: l.Block}, kind, HookInput{SessionID: session, SummonToken: tokenOf(l)})
	if err != nil {
		t.Fatal(err)
	}
	h := a.Agent.Handle
	t.Cleanup(func() { _, _ = e.AMQ.RetireHandle(context.Background(), e.Paths.Root(), string(h)) })
	return a.Agent
}

func summon(t *testing.T, e Env, loc Location, target string, extra ...func(*SummonRequest)) SummonResult {
	t.Helper()
	r := SummonRequest{Target: target, Kind: "question", Subject: "look at #42", Body: "please review #42"}
	for _, f := range extra {
		f(&r)
	}
	res, err := e.Summon(context.Background(), loc, r)
	if err != nil {
		t.Fatal(err)
	}
	return res
}

// A live peer gets the mail, by handle or by role; a role with several live
// agents is refused, so one brief never reaches two writers.
func TestSummonDeliversToLivePeers(t *testing.T) {
	e, term, loc := summonWorld(t)
	add(t, e, seed{Handle: "codex-02", Kind: core.Codex, Server: "unix:///fake.sock", BlockID: "block:b", SessionID: "session:s", Role: "reviewer", AgentPID: 2, AdoptedAt: e.Now()})
	add(t, e, seed{Handle: "agy-03", Kind: core.Agy, Server: "unix:///fake.sock", BlockID: "block:c", SessionID: "session:s", Role: "reviewer", AgentPID: 3, AdoptedAt: e.Now()})
	if res := summon(t, e, loc, "codex-02"); res.Action != "deliver" || len(res.Handles) != 1 || len(unread(t, e, "codex-02")) != 1 {
		t.Fatalf("%+v", res)
	}
	if res := summon(t, e, loc, "reviewer"); res.Action != "refused" || !strings.Contains(res.Reason, "name one by handle") || len(unread(t, e, "agy-03")) != 0 || len(unread(t, e, "codex-02")) != 1 {
		t.Fatalf("%+v", res)
	}
	if len(term.launches) != 0 {
		t.Fatalf("launched: %+v", term.launches)
	}
}

// A departed peer of this session is resumed in a pane beside the caller,
// in the directory it ran in, and its mail waits for it; after adoption it
// keeps its handle. Without a recorded directory or a transcript naming
// one, the resume is refused and the mail still waits.
func TestSummonResumesADepartedPeer(t *testing.T) {
	e, term, loc := summonWorld(t)
	add(t, e, departed(seed{Handle: "codex-02", Kind: core.Codex, Server: "unix:///fake.sock", BlockID: "block:gone", SessionID: "session:s", Role: "reviewer", AgentPID: 2, AgentSessionID: "thread-2", AdoptedAt: e.Now().Add(-time.Hour), Cwd: workDir(t, e, "app")}, e.Now().Add(-time.Minute)))
	res := summon(t, e, loc, "reviewer")
	if res.Action != "resume" || res.Block == "" || !res.Mailed || len(unread(t, e, "codex-02")) != 1 {
		t.Fatalf("%+v", res)
	}
	l := term.launches[0]
	if l.Dir != workDir(t, e, "app") || unfence(l.Command)[0] != "env" || tokenOf(l) == "" || launchProgram(l)[0] != "codex" || !strings.Contains(strings.Join(launchProgram(l), " "), " --no-daemon resume thread-2 ") || !strings.Contains(l.Command[len(l.Command)-1], e.SelfBin+" mail drain") || l.Label != "reviewer(codex-02)" {
		t.Fatalf("launch: %+v", l)
	}
	// Adopted, it is the same agent, lineage included.
	rec := adoptLaunch(t, e, term, l, core.Codex, "thread-2")
	if rec.Handle != "codex-02" || rec.Role != "reviewer" {
		t.Fatalf("resumed as %+v", rec)
	}
	// No cwd anywhere: refused, mail waits.
	e2, term2, loc2 := summonWorld(t)
	add(t, e2, departed(seed{Handle: "codex-02", Kind: core.Codex, Server: "unix:///fake.sock", BlockID: "block:gone", SessionID: "session:s", Role: "reviewer", AgentPID: 2, AgentSessionID: "thread-2", AdoptedAt: e2.Now().Add(-time.Hour)}, e2.Now().Add(-time.Minute)))
	if res := summon(t, e2, loc2, "codex-02"); res.Action != "refused" || !strings.Contains(res.Reason, "working directory") || len(term2.launches) != 0 || len(unread(t, e2, "codex-02")) != 1 {
		t.Fatalf("%+v launches %v", res, term2.launches)
	}
	// A transcript naming the directory makes it resumable.
	p := filepath.Join(e2.TranscriptHome, ".codex/sessions/2026/11/10/rollout-2026-11-10T02-00-00-thread-2.jsonl")
	os.MkdirAll(filepath.Dir(p), 0o700)
	os.WriteFile(p, []byte(`{"type":"session_meta","payload":{"cwd":"`+workDir(t, e2, "from-transcript")+`"}}`+"\n"), 0o600)
	if res := summon(t, e2, loc2, "codex-02"); res.Action != "resume" || term2.launches[0].Dir != workDir(t, e2, "from-transcript") {
		t.Fatalf("%+v launches %v", res, term2.launches)
	}
}

// With no agent of the role, one is started for it with the message as its
// brief, only with the user's words or grant file; its record carries the
// summoner as parent at depth 1 once adopted.
func TestSummonStartsARoleOnceAuthorized(t *testing.T) {
	e, term, loc := summonWorld(t)
	if res := summon(t, e, loc, "reviewer"); res.Action != "refused" || !strings.Contains(res.Reason, "user's own words") || len(term.launches) != 0 {
		t.Fatalf("%+v", res)
	}
	if res := summon(t, e, loc, "codex-09", func(r *SummonRequest) { r.Asked = "开个 codex 审一下" }); res.Action != "refused" || !strings.Contains(res.Reason, "by role, not by handle") {
		t.Fatalf("%+v", res)
	}
	res := summon(t, e, loc, "reviewer", func(r *SummonRequest) { r.Asked = "开个 codex 审一下" })
	if res.Action != "start" || res.Block == "" || res.Mailed || res.Depth != 1 || res.Parent != "claude-01" {
		t.Fatalf("%+v", res)
	}
	l := term.launches[0]
	if l.Dir != workDir(t, e, "app") || l.Label != "reviewer | look at #42" || unfence(l.Command)[0] != "env" || launchProgram(l)[0] != "codex" || !strings.Contains(l.Command[len(l.Command)-1], "please review #42") || !strings.Contains(l.Command[len(l.Command)-1], e.SelfBin+" mail send --to claude-01") {
		t.Fatalf("launch: %+v", l)
	}
	if n, _ := e.Store.PendingSummons("session:s", e.Now()); n != 1 {
		t.Fatalf("pending reservations: %d", n)
	}
	// The harness adopts the launched block: the record carries the lineage.
	rec := adoptLaunch(t, e, term, l, core.Codex, "thread-9")
	if rec.Parent != "claude-01" || rec.Depth != 1 || rec.SummonedFor != "reviewer" || rec.Role != "reviewer" {
		t.Fatalf("adopted: %+v", rec)
	}
	if n, _ := e.Store.PendingSummons("session:s", e.Now()); n != 0 {
		t.Fatal("the summon reservation was not consumed")
	}
	if lines, _ := summonLogLines(e, "claude-01"); len(lines) != 3 || !strings.Contains(lines[2], "start reviewer") {
		t.Fatalf("summon log: %v", lines)
	}
	// A grant file authorizes a start too, and --harness picks the CLI.
	e3, term3, loc3 := summonWorld(t)
	g3 := filepath.Join(t.TempDir(), "g.md")
	os.WriteFile(g3, []byte("SCOPE: local\n"), 0o600)
	if res := summon(t, e3, loc3, "writer", func(r *SummonRequest) { r.Grant = g3; r.Harness = "pi" }); res.Action != "start" || launchProgram(term3.launches[0])[0] != "pi" {
		t.Fatalf("%+v %v", res, term3.launches)
	}
}

// The guards: a reply or FYI never summons; a cycle, the depth limit and
// the session cap refuse a resume or start; a live peer still gets mail.
func TestSummonGuards(t *testing.T) {
	e, term, loc := summonWorld(t)
	authorized := func(r *SummonRequest) { r.Asked = "yes, start one" }
	if res := summon(t, e, loc, "reviewer", authorized, func(r *SummonRequest) { r.Kind = "answer" }); res.Action != "refused" || !strings.Contains(res.Reason, "never summons") {
		t.Fatalf("reply: %+v", res)
	}
	// Cycle: claude-01 was summoned by a reviewer (codex-00, departed); asking for a reviewer again.
	rec, _, _ := e.agentAt(block)
	rec.Parent, rec.Depth = "codex-00", 1
	add(t, e, seedOf(rec))
	add(t, e, departed(seed{Handle: "codex-00", Kind: core.Codex, Server: "unix:///fake.sock", BlockID: "block:z", SessionID: "session:s", Role: "reviewer", AgentPID: 9, AgentSessionID: "t0", AdoptedAt: e.Now().Add(-2 * time.Hour), Cwd: "/w"}, e.Now().Add(-time.Hour)))
	if res := summon(t, e, loc, "reviewer", authorized); res.Action != "refused" || !strings.Contains(res.Reason, "cycle") || !res.Mailed {
		t.Fatalf("cycle: %+v", res)
	}
	if res := summon(t, e, loc, "codex-00", authorized); res.Action != "refused" || !strings.Contains(res.Reason, "cycle") {
		t.Fatalf("self-cycle by handle: %+v", res)
	}
	// Depth: at depth 2 nothing more may be summoned.
	rec.Parent, rec.Depth = "", 2
	add(t, e, seedOf(rec))
	if res := summon(t, e, loc, "writer", authorized); res.Action != "refused" || !strings.Contains(res.Reason, "too deep") {
		t.Fatalf("depth: %+v", res)
	}
	// Cap: six live agents in the session.
	rec.Depth = 0
	add(t, e, seedOf(rec))
	for i := 2; i <= 6; i++ {
		add(t, e, seed{Handle: core.Handle("pi-0" + string(rune('0'+i))), Kind: core.Pi, Server: "unix:///fake.sock", BlockID: "block:p" + string(rune('0'+i)), SessionID: "session:s", Role: "qa", AgentPID: i, AdoptedAt: e.Now()})
	}
	if res := summon(t, e, loc, "writer", authorized); res.Action != "refused" || !strings.Contains(res.Reason, "cap") {
		t.Fatalf("cap: %+v", res)
	}
	if res := summon(t, e, loc, "pi-02"); res.Action != "deliver" || len(res.Handles) != 1 {
		t.Fatalf("a live peer at the cap still gets mail: %+v", res)
	}
	if len(term.launches) != 0 {
		t.Fatalf("launched despite a refusal: %+v", term.launches)
	}
}

// A started or resumed peer gets a tab of its own, recorded as a follower,
// whatever the size of the caller's pane; the caller's tab is left alone.
func TestSummonOpensATabOfItsOwn(t *testing.T) {
	for _, rows := range []int{9, 40} {
		e, term, loc := summonWorld(t)
		term.rows[block] = rows
		res := summon(t, e, loc, "reviewer", func(r *SummonRequest) { r.Asked = "go" })
		if res.Action != "start" || len(term.newTabs) != 1 || term.windows[res.Block] != term.newTabs[0] {
			t.Fatalf("rows %d: %+v tabs %v window %q", rows, res, term.newTabs, term.windows[res.Block])
		}
		w := term.newTabs[0]
		if term.tabs[w] != "reviewer | look at #42" || term.tabs["window:1"] != "Work" {
			t.Errorf("rows %d: new tab %q, caller's tab %q", rows, term.tabs[w], term.tabs["window:1"])
		}
		if tab, ok, err := e.Store.Tab(w); err != nil || !ok || tab.Mode != core.WindowAuto || tab.LastLabel != "reviewer | look at #42" {
			t.Errorf("rows %d: tab ledger %+v %v %v", rows, tab, ok, err)
		}
		// Adoption brings the tab to the agent's pane label.
		rec := adoptLaunch(t, e, term, term.launches[0], core.Codex, "tab-own")
		if got := tabOf(term, w); got != core.PaneLabel(rec.Handle, rec.Role, rec.Task) {
			t.Errorf("rows %d: after adoption the tab shows %q", rows, got)
		}
	}
}

// A summon's subject that repeats the target role is cleaned before the tab
// label is cut, so a stack of prefixes still leaves the task.
func TestASummonsLaunchLabelDropsARepeatedRolePrefix(t *testing.T) {
	e, term, loc := summonWorld(t)
	res := summon(t, e, loc, "reviewer", func(r *SummonRequest) {
		r.Asked = "go"
		r.Subject = strings.Repeat("reviewer: ", 4) + "look at #42"
	})
	if res.Action != "start" {
		t.Fatalf("%+v", res)
	}
	if got, want := term.tabs[term.newTabs[0]], "reviewer | look at #42"; got != want {
		t.Errorf("the launch tab %q, want %q", got, want)
	}
}

// An agent whose first hook runs while summon is still launching it gets the
// tab to follow it. Its hook runs in its own process, as Rex starts it, so it
// waits for the lifecycle lock summon holds through the launch and the tab's
// record, and follows the tab once it is recorded.
func TestSummonTabFollowsAnAgentAdoptedBeforeItsTabWasRecorded(t *testing.T) {
	e, term, loc := summonWorld(t)
	type adopted struct {
		a   Adoption
		err error
	}
	done := make(chan adopted, 1)
	term.started = func(l launch) {
		term.mu.Lock()
		term.label = l.Label
		term.mu.Unlock()
		go func() {
			a, err := e.Adopt(context.Background(), Location{Block: l.Block}, core.Codex, HookInput{SessionID: "early", SummonToken: tokenOf(l)})
			done <- adopted{a, err}
		}()
	}
	res := summon(t, e, loc, "reviewer", func(r *SummonRequest) { r.Asked = "go" })
	got := <-done
	if got.err != nil {
		t.Fatal(got.err)
	}
	rec := got.a.Agent
	t.Cleanup(func() { _, _ = e.AMQ.RetireHandle(context.Background(), e.Paths.Root(), string(rec.Handle)) })
	if res.Action != "start" || rec.Handle == "" {
		t.Fatalf("%+v, adopted %+v", res, rec)
	}
	if got, want := tabOf(term, term.newTabs[0]), core.PaneLabel(rec.Handle, rec.Role, rec.Task); got != want {
		t.Errorf("the tab shows %q, want %q", got, want)
	}
}

// --split, the human's request, opens the peer beside the caller instead; a
// personal agent is never split into a worker's tab.
func TestSummonSplitsOnlyWhenAskedAndNeverAStealthAgent(t *testing.T) {
	e, term, loc := summonWorld(t)
	split := func(r *SummonRequest) { r.Asked, r.Split = "split one beside you", true }
	res := summon(t, e, loc, "reviewer", split)
	if res.Action != "start" || len(term.newTabs) != 0 || term.windows[res.Block] != "window:1" {
		t.Fatalf("%+v tabs %v window %q", res, term.newTabs, term.windows[res.Block])
	}
	add(t, e, departed(seed{Handle: "pi-05", Kind: core.Pi, Server: "unix:///fake.sock", BlockID: "block:gone", SessionID: "session:s", Role: core.PersonalRole, AgentPID: 9, AdoptedAt: e.Now(), Cwd: workDir(t, e, "app")}, e.Now()))
	for _, target := range []string{core.PersonalRole, "pi-05"} {
		res := summon(t, e, loc, target, split)
		if res.Action != "refused" || !strings.Contains(res.Reason, "never shares a worker's tab") {
			t.Errorf("--split %s: %+v", target, res)
		}
	}
	if len(term.launches) != 1 || len(unread(t, e, "pi-05")) != 0 {
		t.Errorf("a refused split launched %d or mailed the personal agent %v", len(term.launches)-1, unread(t, e, "pi-05"))
	}
}

// A launch not yet adopted holds its place: a second start past the cap is
// refused, and the session never exceeds the cap once both would adopt.
func TestSummonPendingLaunchesCountTowardTheCap(t *testing.T) {
	e, term, loc := summonWorld(t)
	for i := 0; i < 4; i++ {
		add(t, e, seed{Handle: core.Handle(fmt.Sprintf("pi-%02d", i+2)), Kind: core.Pi, Server: "unix:///fake.sock", BlockID: fmt.Sprintf("block:peer-%d", i), SessionID: "session:s", AgentPID: i + 10, AdoptedAt: e.Now()})
	}
	auth := func(r *SummonRequest) { r.Asked = "start one" }
	a := summon(t, e, loc, "reviewer", auth)
	b := summon(t, e, loc, "editor", auth)
	if a.Action != "start" || b.Action != "refused" || !strings.Contains(b.Reason, "cap") || len(term.launches) != 1 {
		t.Fatalf("a %+v b %+v launches %d", a, b, len(term.launches))
	}
	adoptLaunch(t, e, term, term.launches[0], core.Codex, "cap-1")
	recs, _ := e.agents()
	live := 0
	for _, r := range recs {
		if r.Live() {
			live++
		}
	}
	if live > core.SummonCap {
		t.Fatalf("live %d", live)
	}
	// A reservation whose launch never adopts expires.
	if res := summon(t, e, loc, "editor", auth); res.Action != "refused" {
		t.Fatalf("at the cap: %+v", res)
	}
}

// Two launches with the same label keep their own lineage: the token in the
// environment binds each adoption to its launch.
func TestSummonSameLabelKeepsEachLaunchLineage(t *testing.T) {
	e, term, loc := summonWorld(t)
	caller, _, _ := e.agentAt(block)
	caller.Depth, caller.Parent = 1, "pi-00"
	add(t, e, seedOf(caller))
	add(t, e, seed{Handle: "pi-00", Kind: core.Pi, Server: "unix:///fake.sock", BlockID: "block:root", SessionID: "session:s", AgentPID: 5, AdoptedAt: e.Now()})
	add(t, e, seed{Handle: "claude-02", Kind: core.Claude, Server: "unix:///fake.sock", BlockID: "block:caller-2", SessionID: "session:s", AgentPID: term.fgPID, AdoptedAt: e.Now(), Cwd: workDir(t, e, "app")})
	auth := func(r *SummonRequest) { r.Asked = "start a reviewer" }
	a := summon(t, e, loc, "reviewer", auth)
	b := summon(t, e, Location{Block: "block:caller-2"}, "reviewer", auth)
	if a.Label != b.Label || a.Action != "start" || b.Action != "start" {
		t.Fatalf("a %+v b %+v", a, b)
	}
	ra := adoptLaunch(t, e, term, term.launches[0], core.Codex, "launch-a")
	rb := adoptLaunch(t, e, term, term.launches[1], core.Codex, "launch-b")
	if ra.Parent != "claude-01" || ra.Depth != 2 || rb.Parent != "claude-02" || rb.Depth != 1 {
		t.Fatalf("a %s/%d b %s/%d", ra.Parent, ra.Depth, rb.Parent, rb.Depth)
	}
}

// The message kind the summoner chose is the kind the mail carries.
func TestSummonKeepsTheMessageKind(t *testing.T) {
	e, _, loc := summonWorld(t)
	add(t, e, seed{Handle: "codex-02", Kind: core.Codex, Server: "unix:///fake.sock", BlockID: "block:b", SessionID: "session:s", Role: "reviewer", AgentPID: 2, AdoptedAt: e.Now()})
	summon(t, e, loc, "codex-02", func(r *SummonRequest) { r.Kind = "review_request" })
	raw := mailBody(t, e, "codex-02", unread(t, e, "codex-02")[0])
	if !strings.Contains(raw, `"kind": "review_request"`) && !strings.Contains(raw, `"kind":"review_request"`) {
		t.Fatalf("envelope:\n%s", raw[:min(len(raw), 400)])
	}
}

// A role in any spelling resolves to the form adoption records, so a
// caller's own role cannot be summoned around the cycle guard; a string
// that is neither a handle nor a role is an error.
func TestSummonCanonicalizesRoles(t *testing.T) {
	e, term, loc := summonWorld(t)
	r, _, _ := e.agentAt(block)
	r.Role = "reviewer"
	add(t, e, seedOf(r))
	if res := summon(t, e, loc, "Reviewer", func(r *SummonRequest) { r.Asked = "start one" }); res.Action != "refused" || !strings.Contains(res.Reason, "cycle") || len(term.launches) != 0 {
		t.Fatalf("%+v launches %d", res, len(term.launches))
	}
	if _, err := e.Summon(context.Background(), loc, SummonRequest{Target: "codex", Subject: "s", Body: "b"}); err == nil {
		t.Fatal("a bare kind is not a role")
	}
}

// An agent whose own summoner is no longer recorded cannot prove its chain:
// it may deliver, not start.
func TestSummonFailsClosedWithoutItsAncestry(t *testing.T) {
	e, term, loc := summonWorld(t)
	r, _, _ := e.agentAt(block)
	r.Parent, r.Depth = "pi-99", 1
	add(t, e, seedOf(r))
	if res := summon(t, e, loc, "writer", func(r *SummonRequest) { r.Asked = "go" }); res.Action != "refused" || !strings.Contains(res.Reason, "chain cannot be checked") || len(term.launches) != 0 {
		t.Fatalf("%+v", res)
	}
}

// --cwd starts the agent in that directory (a Slice worktree), and a path that
// is not a directory starts nothing.
func TestSummonStartsTheAgentInItsWorktree(t *testing.T) {
	wt := t.TempDir()
	e, term, loc := summonWorld(t)
	res := summon(t, e, loc, "implementer", func(r *SummonRequest) { r.Asked = "start one"; r.Cwd = wt })
	if res.Action != "start" || len(term.launches) != 1 || term.launches[0].Dir != wt {
		t.Fatalf("%+v launches %+v", res, term.launches)
	}
	e2, term2, loc2 := summonWorld(t)
	if res := summon(t, e2, loc2, "implementer", func(r *SummonRequest) { r.Asked = "start one"; r.Cwd = filepath.Join(wt, "missing") }); res.Action != "refused" || !strings.Contains(res.Reason, "is not a directory") || len(term2.launches) != 0 {
		t.Fatalf("%+v", res)
	}
	// A departed agent of the role is not resumed in its old directory: a new one starts in wt.
	e3, term3, loc3 := summonWorld(t)
	add(t, e3, departed(seed{Handle: "claude-07", Kind: core.Claude, Server: "unix:///fake.sock", BlockID: "block:gone", SessionID: "session:s", Role: "implementer", AgentPID: 7, AgentSessionID: "sess-7", AdoptedAt: e3.Now().Add(-time.Hour), Cwd: "/old/worktree"}, e3.Now().Add(-time.Minute)))
	if res := summon(t, e3, loc3, "implementer", func(r *SummonRequest) { r.Asked = "start one"; r.Cwd = wt }); res.Action != "start" || len(term3.launches) != 1 || term3.launches[0].Dir != wt {
		t.Fatalf("a departed implementer stood in: %+v launches %+v", res, term3.launches)
	}
	// A live agent of the role is not handed the brief instead: a second one
	// starts in another directory, never in the live one's; a handle is refused.
	e4, term4, loc4 := summonWorld(t)
	if res := summon(t, e4, loc4, "implementer", func(r *SummonRequest) { r.Asked = "start one"; r.Cwd = wt }); res.Action != "start" {
		t.Fatalf("setup: %+v", res)
	}
	first := adoptLaunch(t, e4, term4, term4.launches[0], core.Claude, "sess-live")
	first.Cwd = wt
	add(t, e4, seedOf(first))
	if res := summon(t, e4, loc4, "implementer", func(r *SummonRequest) { r.Asked = "start one"; r.Cwd = wt }); res.Action != "refused" || !strings.Contains(res.Reason, "already works in") || len(term4.launches) != 1 {
		t.Fatalf("a second implementer in the same worktree: %+v", res)
	}
	// Nor on another harness: --harness does not lift the guard.
	if res := summon(t, e4, loc4, "implementer", func(r *SummonRequest) { r.Asked = "start one"; r.Cwd = wt; r.Harness = "codex" }); res.Action != "refused" || !strings.Contains(res.Reason, "already works in") || len(term4.launches) != 1 {
		t.Fatalf("a second implementer on another harness in the same worktree: %+v", res)
	}
	wt2 := t.TempDir()
	if res := summon(t, e4, loc4, "implementer", func(r *SummonRequest) { r.Asked = "start one"; r.Cwd = wt2 }); res.Action != "start" || len(term4.launches) != 2 || term4.launches[1].Dir != wt2 || len(unread(t, e4, string(first.Handle))) != 0 {
		t.Fatalf("a second implementer in its own worktree: %+v launches %+v", res, term4.launches)
	}
	if res := summon(t, e4, loc4, "codex-09", func(r *SummonRequest) { r.Asked = "x"; r.Cwd = wt }); res.Action != "refused" || !strings.Contains(res.Reason, "names an existing agent") {
		t.Fatalf("a handle with --cwd: %+v", res)
	}
}

// A --grant that cannot be read authorizes no start.
func TestSummonRefusesAStartOnAnUnreadableGrant(t *testing.T) {
	dir := t.TempDir()
	e, term, loc := summonWorld(t)
	if res := summon(t, e, loc, "implementer", func(r *SummonRequest) { r.Grant = filepath.Join(dir, "missing.md") }); res.Action != "refused" || len(term.launches) != 0 {
		t.Fatalf("%+v", res)
	}
}

// An Antigravity peer started in a linked worktree of a repository the user
// trusts gets that trust for its session through --settings, and the trust
// store is left as it was.
func TestSummonCarriesDerivedTrustToAnAgyPeer(t *testing.T) {
	root, _ := filepath.EvalSymlinks(t.TempDir())
	main, wt := filepath.Join(root, "app"), filepath.Join(root, "app-task")
	for _, args := range [][]string{
		{"init", "-q", main},
		{"-C", main, "-c", "user.name=t", "-c", "user.email=t@t", "commit", "-q", "--allow-empty", "-m", "init"},
		{"-C", main, "worktree", "add", "-q", "--detach", wt},
	} {
		if out, err := exec.Command("git", args...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}
	e, term, loc := summonWorld(t)
	store := filepath.Join(e.TranscriptHome, ".gemini", "antigravity-cli", "settings.json")
	if err := os.MkdirAll(filepath.Dir(store), 0o700); err != nil {
		t.Fatal(err)
	}
	before := `{"trustedWorkspaces": ["` + main + `"]}`
	if err := os.WriteFile(store, []byte(before), 0o600); err != nil {
		t.Fatal(err)
	}
	res := summon(t, e, loc, "reviewer", func(r *SummonRequest) { r.Asked = "start one"; r.Cwd = wt; r.Harness = "agy" })
	if res.Action != "start" || len(term.launches) != 1 {
		t.Fatalf("%+v", res)
	}
	argv := launchProgram(term.launches[0])
	want := `{"trustedWorkspaces":["` + main + `","` + wt + `"]}`
	if len(argv) < 3 || argv[0] != "agy" || argv[1] != "--settings" || argv[2] != want {
		t.Fatalf("argv %q", argv)
	}
	if got, _ := os.ReadFile(store); string(got) != before {
		t.Fatalf("the trust store was written: %s", got)
	}
}

// A summon whose mail went out or whose pane was launched succeeds even when
// its audit line cannot be written: the log is a trail, never the outcome.
func TestSummonSucceedsWhenItsLogCannotBeWritten(t *testing.T) {
	e, term, loc := summonWorld(t)
	if err := os.RemoveAll(e.Paths.Logs()); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(e.Paths.Logs(), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	var diag bytes.Buffer
	old := Diagnostics
	Diagnostics = &diag
	t.Cleanup(func() { Diagnostics = old })

	add(t, e, seed{Handle: "codex-02", Kind: core.Codex, Server: "unix:///fake.sock", BlockID: "block:b", SessionID: "session:s", Role: "reviewer", AgentPID: 2, AdoptedAt: e.Now()})
	if res := summon(t, e, loc, "codex-02"); res.Action != "deliver" || !res.Mailed || len(unread(t, e, "codex-02")) != 1 {
		t.Fatalf("deliver: %+v, unread %v", res, unread(t, e, "codex-02"))
	}
	res := summon(t, e, loc, "writer", func(r *SummonRequest) { r.Asked = "开个 codex 审一下" })
	if res.Action != "start" || res.Block == "" || len(term.launches) != 1 {
		t.Fatalf("start: %+v, launches %d", res, len(term.launches))
	}
	if !strings.Contains(diag.String(), "summon log:") {
		t.Fatalf("diagnostics: %q", diag.String())
	}
}

// An explicit --harness names the CLI the caller wants (F10): a peer of the
// role on another harness, departed or live (a stuck one included), does not
// stand in for it, is not mailed, and a new agent starts on that harness. A
// peer on the named harness is still resumed or delivered to, and a handle
// is addressed whatever --harness says.
func TestSummonExplicitHarnessSkipsAPeerOfAnotherKind(t *testing.T) {
	asked := func(h string) func(*SummonRequest) {
		return func(r *SummonRequest) { r.Asked = "换个 agy 审"; r.Harness = h }
	}
	codex := func(e Env) seed {
		return seed{Handle: "codex-02", Kind: core.Codex, Server: "unix:///fake.sock", BlockID: "block:b", SessionID: "session:s", Role: "reviewer", AgentPID: 2, AgentSessionID: "thread-2", AdoptedAt: e.Now().Add(-time.Hour), Cwd: workDir(t, e, "app")}
	}
	// A departed codex reviewer: agy starts, codex is neither resumed nor mailed.
	e, term, loc := summonWorld(t)
	add(t, e, departed(codex(e), e.Now().Add(-time.Minute)))
	if res := summon(t, e, loc, "reviewer", asked("agy")); res.Action != "start" || res.Mailed || res.Harness != core.Agy || len(term.launches) != 1 || launchProgram(term.launches[0])[0] != "agy" || len(unread(t, e, "codex-02")) != 0 {
		t.Fatalf("departed codex stood in for --harness agy: %+v launches %+v", res, term.launches)
	}
	rec := adoptLaunch(t, e, term, term.launches[0], core.Agy, "conv-1")
	if rec.Handle == "codex-02" || rec.Kind != core.Agy || rec.Parent != "claude-01" || rec.Depth != 1 {
		t.Fatalf("adopted: %+v", rec)
	}
	// A live codex reviewer (one stuck on a screen looks the same): agy starts.
	e2, term2, loc2 := summonWorld(t)
	add(t, e2, codex(e2))
	if res := summon(t, e2, loc2, "reviewer", asked("agy")); res.Action != "start" || res.Mailed || len(term2.launches) != 1 || launchProgram(term2.launches[0])[0] != "agy" || len(unread(t, e2, "codex-02")) != 0 {
		t.Fatalf("live codex stood in for --harness agy: %+v launches %+v", res, term2.launches)
	}
	// The named harness still reaches its own peer: delivered when live ...
	e3, term3, loc3 := summonWorld(t)
	add(t, e3, codex(e3))
	if res := summon(t, e3, loc3, "reviewer", asked("codex")); res.Action != "deliver" || len(unread(t, e3, "codex-02")) != 1 || len(term3.launches) != 0 {
		t.Fatalf("%+v", res)
	}
	// ... resumed when departed ...
	e4, term4, loc4 := summonWorld(t)
	add(t, e4, departed(codex(e4), e4.Now().Add(-time.Minute)))
	if res := summon(t, e4, loc4, "reviewer", asked("codex")); res.Action != "resume" || len(term4.launches) != 1 || len(unread(t, e4, "codex-02")) != 1 {
		t.Fatalf("%+v", res)
	}
	// ... and a handle is the agent it names.
	e5, term5, loc5 := summonWorld(t)
	add(t, e5, codex(e5))
	if res := summon(t, e5, loc5, "codex-02", asked("agy")); res.Action != "deliver" || len(term5.launches) != 0 {
		t.Fatalf("%+v", res)
	}
}

// A join that makes the caller personal (and so its session a Hub's) while
// a start is planned, between the reservation and the pane, is seen by the
// recheck under the lifecycle lock just before the launch: the summon is
// refused for the Hub, no pane opens, and the reservation is given back. The
// join runs while the harness is looked up (pickHarness), after reserve.
func TestSummonJoinPersonalRaceRefusesBeforeLaunch(t *testing.T) {
	e, term, loc := summonWorld(t)
	xdg := t.TempDir()
	e.Getenv = func(k string) string {
		if k == "XDG_CONFIG_HOME" {
			return xdg
		}
		return ""
	}
	ch, err := hub.Add(e.Getenv, workDir(t, e, "app"), false)
	if err != nil {
		t.Fatal(err)
	}
	if err := recordOperatorHubConfig(e.HubRegistryDir, ch.Config); err != nil {
		t.Fatal(err)
	}
	e.Crews = func(string) crew.Library { return crew.Load("") }
	installed := installedOnly(core.Codex, core.Agy, core.Claude)
	joined := false
	e.LookPath = func(bin string) (string, error) {
		if !joined {
			joined = true
			if _, err := e.Join(context.Background(), loc, "", core.PersonalRole); err != nil {
				t.Errorf("join --role personal: %v", err)
			}
		}
		return installed(bin)
	}
	res := summon(t, e, loc, "reviewer", func(r *SummonRequest) { r.Asked = "review it" })
	if !joined {
		t.Fatal("the harness was never looked up")
	}
	if res.Action != "refused" || res.Block != "" || !strings.Contains(res.Reason, "personal agent") {
		t.Fatalf("a summon raced by a personal join: %+v", res)
	}
	if len(term.launches) != 0 {
		t.Fatalf("launched %d panes: %+v", len(term.launches), term.launches)
	}
	if n, _ := e.Store.PendingSummons("session:s", e.Now()); n != 0 {
		t.Fatalf("pending reservations: %d", n)
	}
}
