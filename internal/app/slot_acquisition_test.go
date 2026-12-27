package app

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/install"
)

// The black-box cases of an Epic's slot acquisition (OWL-38): every slot an
// open asks git-slot for is owned from the assign until its release, so a
// failed open releases exactly that occupancy with a park fenced on its
// lease, or lists it with its reason on `epic list`; none is left unowned
// and unlisted, and nothing deletes work. They drive the open through
// OpenEpicFor, the entry the CLI calls, against a git-slot stub speaking goal
// 07's envelopes (gitslot_stub_test.go), and read the listing through
// ReadCockpitView, which `epic list` prints.

// listedSlots are the Epic worktrees `epic list` shows the personal agent
// of openEpicWorld (block:me), which opens its Epics with no Hub.
func listedSlots(t *testing.T, e Env) []map[string]any {
	t.Helper()
	return listedSlotsFor(t, e, cockpitEnv(map[string]string{"REX_BLOCK": "block:me", "REX_SERVER": fakeServer}))
}

func listedSlotsFor(t *testing.T, e Env, getenv func(string) string) []map[string]any {
	t.Helper()
	raw, err := asCommand(e, getenv).ReadCockpitView(context.Background(), getenv, CockpitViewRequest{})
	if err != nil {
		t.Fatalf("epic list: %v", err)
	}
	var v struct {
		Slots []map[string]any `json:"slots"`
	}
	if err := json.Unmarshal(raw, &v); err != nil {
		t.Fatal(err)
	}
	return v.Slots
}

// parkedWith are the parks the stub was asked.
func parkedWith(stub *gitSlotStub) []string { return stub.verbs("park") }

// An open that fails after git-slot attached its slot, before any session
// started, releases that slot with a park fenced on the lease its assign
// returned, with and without --op-id: the slot is free again and nothing
// is listed.
func TestAFailedOpenReleasesItsSlot(t *testing.T) {
	for _, point := range []string{"untrusted slot", "session not created"} {
		for _, opID := range []string{"", "op-fail"} {
			t.Run(point+"/op="+opID, func(t *testing.T) {
				e, term, loc, goal, stub := worktreeWorld(t)
				if point == "untrusted slot" {
					// Only the main checkout is trusted, and the lead runs on a
					// harness whose trust is per directory.
					trustAgy(t, e, physical(t, filepath.Dir(goal)))
				} else {
					term.newSessionErr = errors.New("rex: session.create refused")
				}
				_, err := openWithin(e, loc, EpicRequest{Name: "x", Dir: filepath.Dir(goal), Goal: goal, Asked: "go", OpID: opID, Harness: "agy"}, slotOpenBudget)
				if err == nil || len(term.sessions_) != 0 {
					t.Fatalf("the open: %v; sessions %d", err, len(term.sessions_))
				}
				st := stub.state()
				if len(st.Slots) != 1 {
					t.Fatalf("git-slot was asked %q", stub.calls())
				}
				parks := parkedWith(stub)
				if len(parks) != 1 || !strings.HasPrefix(parks[0], "park slot-01 --lease ") || st.Slots[0].State != "free" {
					t.Fatalf("the slot was not released by a fenced park: parks %q, slot %+v", parks, st.Slots[0])
				}
				if slots := listedSlots(t, e); len(slots) != 0 {
					t.Fatalf("a released slot is listed: %+v", slots)
				}
			})
		}
	}
}

// A failed open whose fenced park git-slot refuses, changing nothing (a
// dirty slot, unpushed commits), keeps the slot and lists it, kept, with
// git-slot's reason and the operator's next action.
func TestAFailedOpenListsTheSlotGitSlotKept(t *testing.T) {
	for _, code := range []string{"dirty", "unpushed_commits"} {
		t.Run(code, func(t *testing.T) {
			e, term, loc, goal, stub := worktreeWorld(t)
			term.newSessionErr = errors.New("rex: session.create refused")
			stub.set(func(s *stubState) { s.Park = "refuse:" + code })
			_, err := openWithin(e, loc, EpicRequest{Name: "x", Dir: filepath.Dir(goal), Goal: goal, Asked: "go"}, slotOpenBudget)
			if err == nil || len(stub.attached()) != 1 || len(parkedWith(stub)) != 1 {
				t.Fatalf("the open: %v; attached %+v; parks %q", err, stub.attached(), parkedWith(stub))
			}
			slots := listedSlots(t, e)
			if len(slots) != 1 || slots[0]["state"] != "kept" || slots[0]["reason"] != code || slots[0]["slot"] != "slot-01" || slots[0]["path"] != stub.attached()[0].Path || !strings.Contains(slots[0]["next_action"].(string), "--lease '"+stub.attached()[0].Lease+"'") {
				t.Fatalf("the kept slot is listed as %+v", slots)
			}
		})
	}
}

// An open whose session.create may have started the session (Rex acted,
// its reply was lost) does not release its slot: the lead may be running
// in it. The slot stays held and listed.
func TestAnAmbiguousRexCreationKeepsItsSlotListed(t *testing.T) {
	e, term, loc, goal, stub := worktreeWorld(t)
	term.createThenFail = errors.New("rex: timeout after the server finished")
	_, err := openWithin(e, loc, EpicRequest{Name: "x", Dir: filepath.Dir(goal), Goal: goal, Asked: "go"}, slotOpenBudget)
	if err == nil || len(parkedWith(stub)) != 0 || len(stub.attached()) != 1 {
		t.Fatalf("the open: %v; parks %q; attached %+v", err, parkedWith(stub), stub.attached())
	}
	slots := listedSlots(t, e)
	if len(slots) != 1 || slots[0]["state"] != "held" || slots[0]["slot"] != "slot-01" {
		t.Fatalf("the slot of an ambiguous creation is listed as %+v", slots)
	}
}

// An assign that attached the slot and then failed (exit 7, a post-assign
// hook) authorizes releasing it, never starting a lead in it: the open is
// refused with git-slot's reason, and the slot is released, fenced.
func TestAnExit7AssignIsReleasedNotLaunched(t *testing.T) {
	for _, opID := range []string{"", "op-7"} {
		t.Run("op="+opID, func(t *testing.T) {
			e, term, loc, goal, stub := worktreeWorld(t)
			stub.set(func(s *stubState) { s.Assign = "partial:hook_failed" })
			_, err := openWithin(e, loc, EpicRequest{Name: "x", Dir: filepath.Dir(goal), Goal: goal, Asked: "go", OpID: opID}, slotOpenBudget)
			if !hasReason(err, "worktree_hook_failed") || len(term.sessions_) != 0 {
				t.Fatalf("the open: %v; sessions %d", err, len(term.sessions_))
			}
			if parks := parkedWith(stub); len(parks) != 1 || !strings.HasPrefix(parks[0], "park slot-01 --lease ") || len(stub.attached()) != 0 {
				t.Fatalf("parks %q; attached %+v", parks, stub.attached())
			}
			if slots := listedSlots(t, e); len(slots) != 0 {
				t.Fatalf("listed %+v", slots)
			}
		})
	}
}

// A git-slot lacking any one of goal 07's capabilities refuses the open,
// and its dry run, before anything is allocated, naming what it lacks; one
// that answers nothing is an error, never a fallback to the main checkout.
func TestAGitSlotLackingACapabilityRefusesTheOpen(t *testing.T) {
	for _, lack := range append(slices.Clone(allCapabilities), "no answer") {
		t.Run(lack, func(t *testing.T) {
			e, term, loc, goal, stub := worktreeWorld(t)
			stub.set(func(s *stubState) {
				if lack == "no answer" {
					s.Version = "die"
					return
				}
				s.Capabilities = slices.DeleteFunc(s.Capabilities, func(c string) bool { return c == lack })
			})
			for _, dry := range []bool{true, false} {
				res, err := openWithin(e, loc, EpicRequest{Name: "x", Dir: filepath.Dir(goal), Goal: goal, Asked: "go", DryRun: dry}, slotOpenBudget)
				refused := err != nil && (lack == "no answer" || hasReason(err, "worktree_git_slot_outdated") && strings.Contains(err.Error(), lack) && strings.Contains(err.Error(), stub.bin))
				if !refused || res.SessionID != "" || res.Plan != nil || len(term.sessions_) != 0 || len(stub.verbs("assign")) != 0 {
					t.Fatalf("dry run %v: %+v %v; sessions %d; git-slot calls %q", dry, res, err, len(term.sessions_), stub.calls())
				}
			}
		})
	}
}

// A Git lookup that does not finish (its context ends) is an error, for
// the open and its dry run: never "not a git repository", which would
// start the lead in the main checkout.
func TestACancelledGitLookupIsAnError(t *testing.T) {
	e, term, loc, goal, stub := worktreeWorld(t)
	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	wrapper := "#!/bin/sh\nfor a in \"$@\"; do [ \"$a\" = --git-common-dir ] && exec sleep 30; done\nexec " + realGit + " \"$@\"\n"
	if err := os.WriteFile(filepath.Join(bin, "git"), []byte(wrapper), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	op, err := asPane(e, loc.Block).ResolveOperator(locEnv(loc))
	if err != nil {
		t.Fatal(err)
	}
	for _, dry := range []bool{true, false} {
		ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
		res, err := e.OpenEpicFor(ctx, op, EpicRequest{Name: "x", Dir: filepath.Dir(goal), Goal: goal, Asked: "go", DryRun: dry})
		cancel()
		if err == nil || res.NoWorktree == noWorktreeNoGit || res.Plan != nil && res.Plan.NoWorktree == noWorktreeNoGit || len(term.sessions_) != 0 || len(stub.verbs("assign")) != 0 {
			t.Fatalf("dry run %v, a cancelled lookup: %+v %v; sessions %d", dry, res, err, len(term.sessions_))
		}
	}
}

// A dry run refuses what the open would, before anything is allocated: an
// untrusted directory, a repository with no commit, an outdated git-slot,
// and a Rex that cannot list its sessions each refuse both alike, with
// nothing asked of git-slot and no session.
func TestADryRunRefusesWhatTheOpenWould(t *testing.T) {
	for _, c := range []string{"untrusted", "no commit", "outdated git-slot", "rex unlisted"} {
		t.Run(c, func(t *testing.T) {
			e, term, loc, goal, stub := worktreeWorld(t)
			dir := physical(t, filepath.Dir(goal))
			switch c {
			case "untrusted":
				if err := os.Remove(filepath.Join(e.TranscriptHome, ".claude.json")); err != nil {
					t.Fatal(err)
				}
				trustAgy(t, e)
			case "no commit":
				dir = physical(t, t.TempDir())
				if out, err := exec.Command("git", "-C", dir, "init", "-q").CombinedOutput(); err != nil {
					t.Fatalf("%v %s", err, out)
				}
				if err := os.WriteFile(filepath.Join(dir, "goal.md"), []byte("GOAL: x\n"), 0o600); err != nil {
					t.Fatal(err)
				}
				goal = filepath.Join(dir, "goal.md")
				trustAgy(t, e, dir)
				if _, err := install.TrustClaudeProject(context.Background(), filepath.Join(e.TranscriptHome, ".claude.json"), dir); err != nil {
					t.Fatal(err)
				}
			case "outdated git-slot":
				stub.set(func(s *stubState) { s.Capabilities = s.Capabilities[1:] })
			case "rex unlisted":
				term.sessionsErr = errors.New("rex: list sessions failed")
			}
			try := func(dry bool) (EpicResult, error) {
				return openWithin(e, loc, EpicRequest{Name: "x", Dir: dir, Goal: goal, Asked: "go", DryRun: dry}, slotOpenBudget)
			}
			dryRes, dryErr := try(true)
			realRes, realErr := try(false)
			_, dryReason := guardReason(dryErr)
			_, realReason := guardReason(realErr)
			if dryErr == nil || realErr == nil || dryReason != realReason || dryRes.Plan != nil || realRes.SessionID != "" || len(term.sessions_) != 0 || len(stub.verbs("assign")) != 0 {
				t.Fatalf("dry run %+v %v (%s); open %+v %v (%s); git-slot calls %q", dryRes, dryErr, dryReason, realRes, realErr, realReason, stub.calls())
			}
		})
	}
}

// A dry run checks the folder trust the open would, but grants nothing: a
// project only a declared root covers passes, with no trust written.
func TestADryRunUnderATrustRootGrantsNothing(t *testing.T) {
	e, term, loc, goal, stub := worktreeWorld(t)
	dir := physical(t, filepath.Dir(goal))
	claude := filepath.Join(e.TranscriptHome, ".claude.json")
	if err := os.Remove(claude); err != nil {
		t.Fatal(err)
	}
	trustAgy(t, e)
	if _, err := e.trustGate().AddRoots(context.Background(), filepath.Dir(dir)); err != nil {
		t.Fatal(err)
	}
	before := settledState(t, e)
	res, err := openWithin(e, loc, EpicRequest{Name: "x", Dir: dir, Goal: goal, Asked: "go", DryRun: true}, slotOpenBudget)
	if err != nil || res.Plan == nil || res.Plan.NoWorktree != "" {
		t.Fatalf("the dry run: %+v %v", res, err)
	}
	sameState(t, "epic open --dry-run", before, stateFiles(t, e))
	if _, err := os.Stat(claude); !errors.Is(err, os.ErrNotExist) || len(term.sessions_) != 0 || len(stub.verbs("assign")) != 0 {
		t.Fatalf("the dry run wrote %s (%v), or started %d sessions, or asked git-slot %q", claude, err, len(term.sessions_), stub.calls())
	}
}

// A keyed retry whose only proof was a slot claim written before this
// change (epic-ops/slot-<sha256(op)>.json) is not read: it asks git-slot
// for the op's own branch with --new-branch, which already exists, and is
// refused with nothing created, attached, or started.
func TestAnOldSlotClaimRefusesWithNoEffect(t *testing.T) {
	e, term, loc, goal, stub := worktreeWorld(t)
	repo := physical(t, filepath.Dir(goal))
	const opID = "me:board:old#open"
	branch, err := epicBranch("x", opID)
	if err != nil {
		t.Fatal(err)
	}
	// The old run's slot, on the op's branch, and its claim.
	stub.set(func(s *stubState) {
		path := filepath.Join(s.Root, "slot-01")
		_ = os.MkdirAll(path, 0o700)
		s.Slots = []stubSlot{{N: 1, Path: path, State: "attached", Branch: branch, Lease: "0123456789abcdef0123456789abcdef"}}
		s.Branches = []string{branch}
	})
	head, err := exec.Command("git", "-C", repo, "rev-parse", "HEAD").Output()
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256([]byte(opID))
	claim, _ := json.Marshal(map[string]any{"op_id": opID, "branch": branch, "base": strings.TrimSpace(string(head)), "owned": true, "path": stub.state().Slots[0].Path})
	claimPath := filepath.Join(e.Paths.Extensions(), "epic-ops", "slot-"+hex.EncodeToString(sum[:])+".json")
	if err := os.MkdirAll(filepath.Dir(claimPath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(claimPath, claim, 0o600); err != nil {
		t.Fatal(err)
	}
	before := stub.state()
	res, err := openWithin(e, loc, EpicRequest{Name: "x", Dir: repo, Goal: goal, Asked: "go", OpID: opID}, slotOpenBudget)
	if !hasReason(err, "worktree_branch_exists") || res.SessionID != "" || len(term.sessions_) != 0 {
		t.Fatalf("the retry on an old claim: %+v %v; sessions %d", res, err, len(term.sessions_))
	}
	if after := stub.state(); !slices.Equal(after.Slots, before.Slots) || len(stub.verbs("park")) != 0 {
		t.Fatalf("git-slot's slots changed: %+v -> %+v; calls %q", before.Slots, after.Slots, stub.calls())
	}
	for _, c := range stub.verbs("assign") {
		if !strings.Contains(c, " --new-branch") {
			t.Fatalf("git-slot was asked to take an existing branch: %q", c)
		}
	}
}

// With no Hub configured, `epic list` is not refused: the Operator sees
// the Epic worktrees it opened unlinked, and not another Hub's.
func TestEpicListWithoutAHubListsTheCallersOwnSlots(t *testing.T) {
	e, term, _, goal, _ := worktreeWorld(t)
	// The test process runs under no agent: its Operator is the user's.
	put(t, e, seed{Handle: "codex", Kind: core.Codex, Server: fakeServer})
	term.createThenFail = errors.New("rex: timeout after the server finished")
	ctx, cancel := context.WithTimeout(context.Background(), slotOpenBudget)
	defer cancel()
	if _, err := e.OpenEpicFor(ctx, theUser, EpicRequest{Name: "mine", Dir: filepath.Dir(goal), Goal: goal, Asked: "go"}); err == nil {
		t.Fatal("the ambiguous open succeeded")
	}
	// Another Hub's acquisition is not the user's to see here.
	hub := physical(t, t.TempDir())
	if err := os.MkdirAll(filepath.Join(e.Paths.Extensions(), "epic-slots"), 0o700); err != nil {
		t.Fatal(err)
	}
	foreign, _ := json.Marshal(map[string]any{"id": "anon-ffff", "name": "theirs", "state": "held", "hub": hub, "repo": "/r", "branch": "epic/theirs-1", "base": "abc", "slot": "slot-09", "path": "/r.slots/slot-09", "lease": "ff"})
	if err := os.WriteFile(filepath.Join(e.Paths.Extensions(), "epic-slots", "anon-ffff.json"), foreign, 0o600); err != nil {
		t.Fatal(err)
	}
	slots := listedSlotsFor(t, e, cockpitEnv(nil))
	if len(slots) != 1 || slots[0]["branch"] == "epic/theirs-1" || !strings.HasPrefix(slots[0]["branch"].(string), "epic/mine-") || slots[0]["state"] != "held" {
		t.Fatalf("the user's unlinked slots: %+v", slots)
	}
}
