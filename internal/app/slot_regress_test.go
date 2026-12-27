package app

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/loaful/corex/internal/store"
)

// Regressions found in review of the slot acquisition itself (OWL-37 04
// S2): each guards a defect the change introduced and then fixed, so none
// is replayed at cc36459, which had no acquisition record.

// An assign that switched a slot's checkout and then failed to write its
// lease mark (changed, not attached, no lease) leaves its slot listed as
// uncertain, naming it; nothing parks it, and a keyed retry asks git-slot
// for nothing.
func TestAnAssignThatChangedASlotWithoutALeaseIsListed(t *testing.T) {
	for _, opID := range []string{"", "op-unleased"} {
		t.Run("op="+opID, func(t *testing.T) {
			e, term, loc, goal, stub := worktreeWorld(t)
			stub.set(func(s *stubState) { s.Assign = "unleased:internal" })
			req := EpicRequest{Name: "x", Dir: physical(t, filepath.Dir(goal)), Goal: goal, Asked: "go", OpID: opID}
			_, err := openWithin(e, loc, req, slotOpenBudget)
			if !hasReason(err, "worktree_uncertain") || len(term.sessions_) != 0 || len(stub.verbs("park")) != 0 {
				t.Fatalf("the open: %v; sessions %d; git-slot calls %q", err, len(term.sessions_), stub.calls())
			}
			listed := listedSlots(t, e)
			if len(listed) != 1 || listed[0]["state"] != "uncertain" || listed[0]["slot"] != "slot-01" || listed[0]["reason"] != "internal" {
				t.Fatalf("listed %+v", listed)
			}
			if opID == "" {
				return
			}
			if _, err := openWithin(e, loc, req, slotOpenBudget); !hasReason(err, "worktree_uncertain") || len(stub.verbs("assign")) != 1 {
				t.Fatalf("the retry: %v; git-slot calls %q", err, stub.calls())
			}
		})
	}
}

// A keyed acquisition belongs to its request: an op id reused for another
// request (another repository, another name) is refused before its slot is
// read or used, with no effect: not even a fetch from the repository's
// origin.
func TestAKeyedAcquisitionRefusesAnotherRequest(t *testing.T) {
	e, term, loc, goal, stub := worktreeWorld(t)
	repo := physical(t, filepath.Dir(goal))
	behindOrigin(t, repo)
	refs := gitOut(t, repo, "for-each-ref")
	stub.set(func(s *stubState) {
		path := filepath.Join(s.Root, "slot-01")
		_ = os.MkdirAll(path, 0o700)
		s.Slots = []stubSlot{{N: 1, Path: path, State: "attached", Branch: "epic/first-7ad47c54939ef723", Lease: "0123456789abcdef0123456789abcdef"}}
	})
	id, _ := store.AcquisitionID("op-reused")
	now := time.Now().UTC()
	if err := e.Store.PutSlotAcquisition(store.SlotAcquisition{ID: id, OpID: "op-reused", RequestHash: "sha256:another-request", Name: "first", State: store.AcqHeld,
		Repo: stub.state().Root, Branch: "epic/first-7ad47c54939ef723", Base: "0123abc", Slot: "slot-01", Path: filepath.Join(stub.state().Root, "slot-01"), Lease: "0123456789abcdef0123456789abcdef", CreatedAt: now, UpdatedAt: now}); err != nil {
		t.Fatal(err)
	}
	for _, dry := range []bool{true, false} {
		_, err := openWithin(e, loc, EpicRequest{Name: "second", Dir: physical(t, filepath.Dir(goal)), Goal: goal, Asked: "go", OpID: "op-reused", DryRun: dry}, slotOpenBudget)
		if !hasReason(err, "op_id_reused") || len(term.sessions_) != 0 || len(stub.verbs("assign"))+len(stub.verbs("park"))+len(stub.verbs("ls")) != 0 {
			t.Fatalf("dry %v: %v; sessions %d; git-slot calls %q", dry, err, len(term.sessions_), stub.calls())
		}
		if now := gitOut(t, repo, "for-each-ref"); now != refs {
			t.Fatalf("dry %v: the refused open moved refs:\n%s\nwere\n%s", dry, now, refs)
		}
	}
}

// A keyed retry whose first run's slot is uncertain refuses even where it
// cannot ask git-slot (none installed now): it never opens the Epic in the
// main checkout instead.
func TestAnUncertainOpRefusesWithoutGitSlot(t *testing.T) {
	e, term, loc, goal, stub := worktreeWorld(t)
	stub.set(func(s *stubState) { s.Assign = "die" })
	req := EpicRequest{Name: "x", Dir: physical(t, filepath.Dir(goal)), Goal: goal, Asked: "go", OpID: "op-uncertain"}
	if _, err := openWithin(e, loc, req, slotOpenBudget); !hasReason(err, "worktree_uncertain") {
		t.Fatalf("the open: %v", err)
	}
	e.Slots = GitSlot{}
	for _, dry := range []bool{true, false} {
		req.DryRun = dry
		res, err := openWithin(e, loc, req, slotOpenBudget)
		if !hasReason(err, "worktree_uncertain") || res.SessionID != "" || len(term.sessions_) != 0 {
			t.Fatalf("dry %v: %+v %v", dry, res, err)
		}
	}
}

// An op record of another request (here a pre-v0.27 hash) is refused
// before the open's trust preflight could grant anything a root covers,
// in a dry run as in the open.
func TestAnOldOpHashGrantsNoTrust(t *testing.T) {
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
	if err := e.Store.PutEpicOp(store.EpicOpRecord{Kind: store.EpicOpOpen, OpID: "op-old", RequestHash: "sha256:pre-v0.27", Name: "x", State: store.EpicOpened, SessionID: "session:old", CreatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	before := settledState(t, e)
	for _, dry := range []bool{true, false} {
		_, err := openWithin(e, loc, EpicRequest{Name: "x", Dir: dir, Goal: goal, Asked: "go", OpID: "op-old", DryRun: dry}, slotOpenBudget)
		if !hasReason(err, "op_id_reused") || len(term.sessions_) != 0 || len(stub.calls()) != 0 {
			t.Fatalf("dry %v: %v; git-slot calls %q", dry, err, stub.calls())
		}
	}
	sameState(t, "an old op hash's open", before, stateFiles(t, e))
	if _, err := os.Stat(claude); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the refused open wrote %s: %v", claude, err)
	}
}

// A retry of an op that opened its Epic replays it, in a dry run as in the
// open, whatever git-slot can do now: allocation checks are for a new slot.
func TestAReplayIgnoresTheAllocationChecks(t *testing.T) {
	e, _, loc, goal, stub := worktreeWorld(t)
	req := EpicRequest{Name: "x", Dir: physical(t, filepath.Dir(goal)), Goal: goal, Asked: "go", OpID: "op-replay"}
	if res, err := openWithin(e, loc, req, slotOpenBudget); res.SessionID == "" {
		t.Fatalf("the open: %+v %v", res, err)
	}
	stub.set(func(s *stubState) { s.Capabilities = s.Capabilities[1:] })
	for _, dry := range []bool{true, false} {
		req.DryRun = dry
		res, err := openWithin(e, loc, req, slotOpenBudget)
		if hasReason(err, "worktree_git_slot_outdated") || !res.Replayed {
			t.Fatalf("dry %v: %+v %v", dry, res, err)
		}
	}
	if got := stub.verbs("assign"); len(got) != 1 {
		t.Fatalf("git-slot was asked %q", got)
	}
}

// An open whose --cwd has no counterpart in its new slot (an untracked
// directory) starts nothing and releases that slot.
func TestAnOpenWhoseDirIsNotInItsSlotReleasesIt(t *testing.T) {
	for _, opID := range []string{"", "op-dir"} {
		t.Run("op="+opID, func(t *testing.T) {
			e, term, loc, goal, stub := worktreeWorld(t)
			repo := physical(t, filepath.Dir(goal))
			sub := filepath.Join(repo, "untracked")
			if err := os.Mkdir(sub, 0o700); err != nil {
				t.Fatal(err)
			}
			trustAgy(t, e, repo, sub)
			_, err := openWithin(e, loc, EpicRequest{Name: "x", Dir: sub, Goal: goal, Asked: "go", OpID: opID}, slotOpenBudget)
			if !hasReason(err, "worktree_dir_missing") || !strings.Contains(err.Error(), "released") || len(term.sessions_) != 0 {
				t.Fatalf("the open: %v; sessions %d", err, len(term.sessions_))
			}
			if len(stub.attached()) != 0 || len(listedSlots(t, e)) != 0 {
				t.Fatalf("attached %+v; listed %+v", stub.attached(), listedSlots(t, e))
			}
		})
	}
}

// A next action quotes what it names, so a path with a space stays one
// argument.
func TestASlotsNextActionQuotesItsPaths(t *testing.T) {
	next := slotNext(store.SlotAcquisition{State: store.AcqKept, Repo: "/tmp/a repo", Slot: "slot-01", Path: "/tmp/a repo.slots/slot-01", Lease: "abc", Reason: "dirty"}, "/r")
	cmd := next[strings.Index(next, "`git-slot")+1 : strings.LastIndex(next, "`")]
	out, err := exec.Command("sh", "-c", "for a in "+strings.TrimPrefix(cmd, "git-slot ")+`; do printf '%s\n' "$a"; done`).Output()
	if err != nil || strings.Split(strings.TrimSpace(string(out)), "\n")[1] != "/tmp/a repo" {
		t.Fatalf("%q: %q %v", cmd, out, err)
	}
}

// A dry run of a keyed retry whose first run created its session but died
// before recording it decides as the open does (adoptCreated, read-only):
// it previews the replay, whatever git-slot can do now, and the open then
// replays that session.
func TestADryRunPreviewsTheRecoveryOfACreatingOp(t *testing.T) {
	e, term, loc, goal, stub := worktreeWorld(t)
	req := EpicRequest{Name: "x", Dir: physical(t, filepath.Dir(goal)), Goal: goal, Asked: "go", OpID: "op-recover"}
	repair := breakOpRecord(t, e, term, req.OpID)
	first, err := openWithin(e, loc, req, slotOpenBudget)
	if err == nil || first.SessionID != "session:epic-1" {
		t.Fatalf("the first run: %+v %v", first, err)
	}
	repair()
	if op, ok, err := e.Store.EpicOp(store.EpicOpOpen, req.OpID); err != nil || !ok || op.SessionID != "" || op.State != store.EpicCreating {
		t.Fatalf("the op record: %+v %v %v", op, ok, err)
	}
	stub.set(func(s *stubState) { s.Capabilities = s.Capabilities[1:] })
	req.DryRun = true
	if res, err := openWithin(e, loc, req, slotOpenBudget); err != nil || !res.Replayed || !res.DryRun {
		t.Fatalf("the dry run: %+v %v", res, err)
	}
	req.DryRun = false
	if res, err := openWithin(e, loc, req, slotOpenBudget); !res.Replayed || res.SessionID != "session:epic-1" || hasReason(err, "worktree_git_slot_outdated") {
		t.Fatalf("the open: %+v %v", res, err)
	}
	if got := stub.verbs("assign"); len(got) != 1 {
		t.Fatalf("git-slot was asked %q", got)
	}
}

// With no Hub, an agent (personal or standalone) lists the Epic worktrees
// opened from its own session, and only the user every one.
func TestANoHubSlotIsListedToItsOpenerAndTheUser(t *testing.T) {
	e, _ := managedWorld(t)
	now := time.Now().UTC()
	for _, from := range []string{"session:me", "session:alone", ""} {
		id, _ := store.AcquisitionID("op-" + strings.TrimPrefix(from, "session:"))
		if err := e.Store.PutSlotAcquisition(store.SlotAcquisition{ID: id, OpID: "op-" + from, Name: "x", State: store.AcqDispatched, OpenerSessionID: from,
			Repo: "/r", Branch: "epic/x-" + strings.TrimPrefix(from, "session:"), Base: "abc", CreatedAt: now, UpdatedAt: now}); err != nil {
			t.Fatal(err)
		}
	}
	for _, c := range []struct {
		who  string
		want int
	}{{"session:me", 1}, {"session:alone", 1}, {"", 3}} {
		got, err := e.scopeSlots(cockpitScope{agentSession: c.who})
		if err != nil || len(got) != c.want {
			t.Fatalf("%q lists %+v %v", c.who, got, err)
		}
		if c.who != "" && !strings.HasSuffix(got[0].Branch, strings.TrimPrefix(c.who, "session:")) {
			t.Fatalf("%q lists another's %+v", c.who, got)
		}
	}
}
