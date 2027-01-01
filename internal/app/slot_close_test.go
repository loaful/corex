package app

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/fault"
	"github.com/loaful/corex/internal/rex"
	"github.com/loaful/corex/internal/store"
)

// Closing an Epic gives its worktree slot back to git-slot under the lease
// its open recorded, once the Epic's tombstone is durable; the close never
// fails or rolls back because of it, and reports it as `slot`.

// openedWithSlot is an Epic opened in worktreeWorld, holding slot-01.
func openedWithSlot(t *testing.T) (Env, *gitSlotStub, string, stubSlot) {
	t.Helper()
	e, _, loc, goal, stub := worktreeWorld(t)
	res, err := openWithin(e, loc, EpicRequest{Name: "x", Dir: physical(t, filepath.Dir(goal)), Goal: goal, Asked: "go", OpID: "op-open"}, slotOpenBudget)
	if res.SessionID == "" || res.Worktree == nil {
		t.Fatalf("the open: %+v %v", res, err)
	}
	attached := stub.attached()
	if len(attached) != 1 {
		t.Fatalf("attached %+v", attached)
	}
	return e, stub, res.SessionID, attached[0]
}

// closeOf closes session as the user, and returns the close's result as a
// caller reads its JSON, with its `slot`.
func closeOf(t *testing.T, e Env, session, opID string) (map[string]any, map[string]any, error) {
	t.Helper()
	return closeWith(t, e, CloseRequest{Session: session, Asked: "close it", OpID: opID})
}

// closeWith is closeOf for any request.
func closeWith(t *testing.T, e Env, r CloseRequest) (map[string]any, map[string]any, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	res, err := e.CloseEpicFor(ctx, Operator{}, r)
	b, _ := json.Marshal(res)
	var m map[string]any
	if json.Unmarshal(b, &m) != nil {
		t.Fatalf("the close's result %s", b)
	}
	slot, _ := m["slot"].(map[string]any)
	return m, slot, err
}

func parksOf(stub *gitSlotStub) []string { return stub.verbs("park") }

// A close, with or without --op-id, releases the Epic's slot with its
// lease, says so, and lists nothing; a repeated close answers the same and
// asks git-slot nothing more.
func TestACloseReleasesItsEpicsSlot(t *testing.T) {
	for _, opID := range []string{"", "op-close"} {
		t.Run("op="+opID, func(t *testing.T) {
			e, stub, session, held := openedWithSlot(t)
			res, slot, err := closeOf(t, e, session, opID)
			if err != nil || res["lifecycle_state"] != "closed" || slot == nil || slot["state"] != "released" || slot["slot"] != "slot-01" {
				t.Fatalf("the close: %v %v; slot %v", res, err, slot)
			}
			if got := parksOf(stub); len(got) != 1 || got[0] != "park slot-01 --lease "+held.Lease {
				t.Fatalf("git-slot was asked %q", got)
			}
			if len(stub.attached()) != 0 || len(listedSlots(t, e)) != 0 {
				t.Fatalf("attached %+v; listed %+v", stub.attached(), listedSlots(t, e))
			}
			if _, again, err := closeOf(t, e, session, opID); err != nil || again == nil || again["state"] != "released" || len(parksOf(stub)) != 1 {
				t.Fatalf("the repeated close: %v %v; parks %q", again, err, parksOf(stub))
			}
		})
	}
}

// The lease survives a branch the lead switched to in its slot: the close
// releases the slot whatever branch it shows.
func TestACloseAfterTheLeadSwitchedBranchesReleasesItsSlot(t *testing.T) {
	e, stub, session, _ := openedWithSlot(t)
	stub.set(func(s *stubState) { s.Slots[0].Branch = "feature/lead-switched" })
	if _, slot, err := closeOf(t, e, session, ""); err != nil || slot == nil || slot["state"] != "released" || len(stub.attached()) != 0 {
		t.Fatalf("the close: %v %v; attached %+v", slot, err, stub.attached())
	}
}

// A slot the user parked and git-slot gave to someone else since is that
// one's: the close's release is refused by its lease (ended), and the
// successor keeps the slot.
func TestACloseNeverParksASuccessorOnItsSlot(t *testing.T) {
	e, stub, session, held := openedWithSlot(t)
	stub.set(func(s *stubState) {
		s.Slots[0].Branch, s.Slots[0].Lease = "someone/else", "feedfacefeedfacefeedfacefeedface"
	})
	_, slot, err := closeOf(t, e, session, "")
	if err != nil || slot == nil || slot["state"] != "ended" {
		t.Fatalf("the close: %v %v", slot, err)
	}
	if got := parksOf(stub); len(got) != 1 || got[0] != "park slot-01 --lease "+held.Lease {
		t.Fatalf("git-slot was asked %q", got)
	}
	if a := stub.attached(); len(a) != 1 || a[0].Branch != "someone/else" || a[0].Lease != "feedfacefeedfacefeedfacefeedface" {
		t.Fatalf("the successor's slot: %+v", a)
	}
	if listed := listedSlots(t, e); len(listed) != 0 {
		t.Fatalf("listed %+v", listed)
	}
}

// A slot git-slot keeps (dirty, unpushed commits), or whose release has no
// answer, leaves the close done and the slot attached as it was, listed
// with what settles it; a close repeated once it is settled releases it.
func TestACloseListsTheSlotItCouldNotRelease(t *testing.T) {
	for _, c := range []struct{ park, state, reason string }{
		{"refuse:dirty", "kept", "dirty"},
		{"refuse:unpushed_commits", "kept", "unpushed_commits"},
		{"die", "uncertain", ""},
	} {
		t.Run(c.park, func(t *testing.T) {
			e, stub, session, held := openedWithSlot(t)
			stub.set(func(s *stubState) { s.Park = c.park })
			res, slot, err := closeOf(t, e, session, "op-close")
			if err != nil || res["lifecycle_state"] != "closed" || slot == nil || slot["state"] != c.state || c.reason != "" && slot["reason"] != c.reason {
				t.Fatalf("the close: %v %v; slot %v", res, err, slot)
			}
			if a := stub.attached(); len(a) != 1 || a[0].Lease != held.Lease {
				t.Fatalf("the slot: %+v", a)
			}
			listed := listedSlots(t, e)
			if len(listed) != 1 || listed[0]["state"] != c.state || listed[0]["session_id"] != session || !strings.Contains(listed[0]["next_action"].(string), held.Lease) {
				t.Fatalf("listed %+v", listed)
			}
			stub.set(func(s *stubState) { s.Park = "" })
			if _, slot, err := closeOf(t, e, session, "op-close"); err != nil || slot == nil || slot["state"] != "released" || len(stub.attached()) != 0 || len(listedSlots(t, e)) != 0 {
				t.Fatalf("the close once settled: %v %v", slot, err)
			}
		})
	}
}

// A release whose post-park hook failed (exit 7) released the slot.
func TestAnExit7ParkAtCloseIsReleased(t *testing.T) {
	e, stub, session, _ := openedWithSlot(t)
	stub.set(func(s *stubState) { s.Park = "partial:hook_failed" })
	if _, slot, err := closeOf(t, e, session, ""); err != nil || slot == nil || slot["state"] != "released" || len(listedSlots(t, e)) != 0 {
		t.Fatalf("the close: %v %v", slot, err)
	}
}

// An open that died after Rex created its session, before recording it on
// the slot's record, left the lead's launch there: the close finds the slot
// by the session that launch was adopted in.
func TestACloseFindsTheSlotByItsLeadsLaunch(t *testing.T) {
	e, stub, session, _ := openedWithSlot(t)
	records, _ := filepath.Glob(filepath.Join(e.Paths.Extensions(), "epic-slots", "*.json"))
	if len(records) != 1 {
		t.Fatalf("the slot's records: %q", records)
	}
	b, err := os.ReadFile(records[0])
	var rec map[string]any
	if err != nil || json.Unmarshal(b, &rec) != nil || rec["lead_launch"] == nil {
		t.Fatalf("the slot's record: %s %v", b, err)
	}
	delete(rec, "session_id")
	b, _ = json.Marshal(rec)
	if err := os.WriteFile(records[0], b, 0o600); err != nil {
		t.Fatal(err)
	}
	// The lead was adopted in the Epic's session with that launch.
	put(t, e, seed{Handle: core.Handle(rec["lead_handle"].(string)), Kind: core.Claude, Role: implementerRole, BlockID: "block:epic-1-1", SessionID: session, AdoptedAt: time.Now(), Launch: rec["lead_launch"].(string)})
	if _, slot, err := closeOf(t, e, session, ""); err != nil || slot == nil || slot["state"] != "released" || len(stub.attached()) != 0 {
		t.Fatalf("the close: %v %v; attached %+v", slot, err, stub.attached())
	}
}

// A close's late park answer never undoes a release another close of the
// Epic recorded since: the first close's park is answered (dirty) only after
// the second one released the slot, and the slot stays released, unlisted.
func TestALateParkAnswerNeverUndoesARelease(t *testing.T) {
	e, stub, session, _ := openedWithSlot(t)
	stub.set(func(s *stubState) { s.Park = "hold:dirty" })
	type answer struct {
		res CloseResult
		err error
	}
	first := make(chan answer, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		res, err := e.CloseEpicFor(ctx, Operator{}, CloseRequest{Session: session, Asked: "close it"})
		first <- answer{res, err}
	}()
	for deadline := time.Now().Add(20 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		if _, err := os.Stat(filepath.Join(stub.dir, "held")); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the first close never parked")
		}
	}
	stub.set(func(s *stubState) { s.Park = "" })
	if _, slot, err := closeOf(t, e, session, ""); err != nil || slot == nil || slot["state"] != "released" || len(stub.attached()) != 0 {
		t.Fatalf("the second close: %v %v", slot, err)
	}
	if err := os.WriteFile(filepath.Join(stub.dir, "go"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	a := <-first
	b, _ := json.Marshal(a.res)
	var res struct {
		Slot *struct {
			State string `json:"state"`
		} `json:"slot"`
	}
	if a.err != nil || json.Unmarshal(b, &res) != nil || res.Slot == nil || res.Slot.State != "released" {
		t.Fatalf("the first close: %s %v", b, a.err)
	}
	if listed := listedSlots(t, e); len(listed) != 0 {
		t.Fatalf("listed %+v", listed)
	}
}

// A session's policy stamped with the open's op id proves nothing of a
// slot with no session: a replay stamps it too, on a binding a close made
// by the Epic's label. With no adopted lead, the close leaves the slot
// attached and listed, never parked.
func TestACloseNeverTakesASlotByItsPolicyAlone(t *testing.T) {
	e, stub, session, held := openedWithSlot(t)
	records, _ := filepath.Glob(filepath.Join(e.Paths.Extensions(), "epic-slots", "*.json"))
	if len(records) != 1 {
		t.Fatalf("the slot's records: %q", records)
	}
	b, err := os.ReadFile(records[0])
	var rec map[string]any
	if err != nil || json.Unmarshal(b, &rec) != nil || rec["op_id"] != "op-open" {
		t.Fatalf("the slot's record: %s %v", b, err)
	}
	delete(rec, "session_id")
	b, _ = json.Marshal(rec)
	if err := os.WriteFile(records[0], b, 0o600); err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(filepath.Join(e.Paths.SessionDir(session), "policy.json")); err != nil || !strings.Contains(string(b), `"open_op_id":"op-open"`) {
		t.Fatalf("the policy: %s %v", b, err)
	}
	if _, _, err := closeOf(t, e, session, ""); err != nil {
		t.Fatalf("the close: %v", err)
	}
	if len(parksOf(stub)) != 0 || len(stub.attached()) != 1 || stub.attached()[0].Lease != held.Lease {
		t.Fatalf("git-slot was asked %q; attached %+v", parksOf(stub), stub.attached())
	}
	if listed := listedSlots(t, e); len(listed) != 1 {
		t.Fatalf("listed %+v", listed)
	}
}

// The open names the session on its slot's record as soon as Rex answers,
// before the session's policy or any other record: an open killed after
// that leaves the slot its Epic's for the close.
func TestAnOpenNamesItsSessionOnItsSlotFirst(t *testing.T) {
	e, term, loc, goal, _ := worktreeWorld(t)
	var unlock func()
	held := make(chan error, 1)
	term.sessionStarted = func(string, []string) {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		var err error
		unlock, err = e.Store.LockLifecycle(ctx)
		held <- err
	}
	done := make(chan error, 1)
	go func() {
		_, err := openWithin(e, loc, EpicRequest{Name: "x", Dir: physical(t, filepath.Dir(goal)), Goal: goal, Asked: "go", OpID: "op-first"}, 30*time.Second)
		done <- err
	}()
	if err := <-held; err != nil {
		t.Fatal(err)
	}
	named := false
	for deadline := time.Now().Add(3 * time.Second); !named && time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		records, _ := filepath.Glob(filepath.Join(e.Paths.Extensions(), "epic-slots", "*.json"))
		for _, r := range records {
			if b, err := os.ReadFile(r); err == nil && strings.Contains(string(b), `"session_id":"session:epic-1"`) {
				named = true
			}
		}
	}
	_, policyErr := os.Stat(filepath.Join(e.Paths.SessionDir("session:epic-1"), "policy.json"))
	unlock()
	if err := <-done; err != nil {
		t.Fatalf("the open: %v", err)
	}
	if !named || !os.IsNotExist(policyErr) {
		t.Fatalf("the slot named the session before its policy: %v (policy %v)", named, policyErr)
	}
}

// A slot's next action to close its Epic names the confirmation `epic
// close` asks for.
func TestASlotsCloseActionAsksForTheUsersWords(t *testing.T) {
	e, stub, session, _ := openedWithSlot(t)
	listed := listedSlots(t, e)
	if len(listed) != 1 || !strings.Contains(listed[0]["next_action"].(string), "epic close "+session+" --asked ") {
		t.Fatalf("listed %+v", listed)
	}
	stub.set(func(s *stubState) { s.Park = "refuse:dirty" })
	if _, slot, err := closeOf(t, e, session, ""); err != nil || slot == nil || !strings.Contains(slot["next_action"].(string), "epic close "+session+" --asked ") {
		t.Fatalf("the close: %v %v", slot, err)
	}
}

// An open op record bound to the closed session proves nothing of a slot
// with no session: a close binds a creating op by its label alone. With no
// stamped policy and no adopted lead, the close leaves the slot attached
// and listed, never parked.
func TestACloseNeverTakesASlotByItsBoundOpAlone(t *testing.T) {
	e, stub, session, held := openedWithSlot(t)
	records, _ := filepath.Glob(filepath.Join(e.Paths.Extensions(), "epic-slots", "*.json"))
	if len(records) != 1 {
		t.Fatalf("the slot's records: %q", records)
	}
	b, err := os.ReadFile(records[0])
	var rec map[string]any
	if err != nil || json.Unmarshal(b, &rec) != nil {
		t.Fatalf("the slot's record: %s %v", b, err)
	}
	delete(rec, "session_id")
	b, _ = json.Marshal(rec)
	if err := os.WriteFile(records[0], b, 0o600); err != nil {
		t.Fatal(err)
	}
	policy := filepath.Join(e.Paths.SessionDir(session), "policy.json")
	if b, err = os.ReadFile(policy); err != nil {
		t.Fatalf("the policy of %s: %v", session, err)
	}
	var p map[string]any
	if json.Unmarshal(b, &p) != nil || p["open_op_id"] != "op-open" {
		t.Fatalf("the policy: %s", b)
	}
	delete(p, "open_op_id")
	b, _ = json.Marshal(p)
	if err := os.WriteFile(policy, b, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := closeOf(t, e, session, ""); err != nil {
		t.Fatalf("the close: %v", err)
	}
	if len(parksOf(stub)) != 0 || len(stub.attached()) != 1 || stub.attached()[0].Lease != held.Lease {
		t.Fatalf("git-slot was asked %q; attached %+v", parksOf(stub), stub.attached())
	}
	if listed := listedSlots(t, e); len(listed) != 1 {
		t.Fatalf("listed %+v", listed)
	}
}

// A close asks git-slot how the release of the Epic's worktree would go
// before it ends anything: one git-slot would refuse, or does not answer
// for, refuses the close, previewed or not, with the Epic running, nothing
// recorded, and the same op id good for the close that follows. --force
// closes over it, and the slot stays, listed, with its work.
func TestACloseChecksItsWorktreeBeforeItEndsTheEpic(t *testing.T) {
	for _, c := range []struct {
		plan, reason string
		outcome      string
		retryable    bool
	}{
		{"refuse:dirty", "worktree_dirty", "kept", false},
		{"refuse:unpushed_commits", "worktree_unpushed_commits", "kept", false},
		{"refuse:git_failed", "worktree_git_failed", "uncertain", false},
		{"die", "worktree_unchecked", "uncertain", true},
	} {
		t.Run(c.plan, func(t *testing.T) {
			e, stub, session, held := openedWithSlot(t)
			term := e.Rex.(*fakeTerm)
			stub.set(func(s *stubState) { s.Plan = c.plan })
			r := CloseRequest{Session: session, Asked: "close it", OpID: "op-close"}
			for _, dry := range []bool{true, false} {
				r.DryRun = dry
				_, _, err := closeWith(t, e, r)
				f, ok := fault.As(err)
				if !ok || f.Code != fault.Conflict || !hasReason(err, c.reason) || f.Retryable() != c.retryable || !errors.Is(err, ErrRefused) ||
					f.Details["path"] != held.Path || !strings.Contains(f.Hint, "--force") || !strings.Contains(f.Hint, "epic diff") || strings.Contains(f.Hint, "only when the user says") {
					t.Fatalf("the close (dry run %v): %+v", dry, f)
				}
			}
			lc, _, err := e.Store.EpicLifecycle(session)
			if err != nil || lc.State == store.EpicClosed || len(term.killed) != 0 || len(parksOf(stub)) != 0 {
				t.Fatalf("a refused close: lifecycle %+v %v, killed %v, parks %q", lc, err, term.killed, parksOf(stub))
			}
			if _, found, err := e.Store.EpicOp(store.EpicOpClose, "op-close"); found || err != nil {
				t.Fatalf("a refused close was recorded: %v %v", found, err)
			}
			if _, fenced, err := e.Store.ClosingOf(session); fenced || err != nil {
				t.Fatalf("a refused close fenced the grant: %v %v", fenced, err)
			}

			r.Force, r.DryRun = true, true
			res, _, err := closeWith(t, e, r)
			would, _ := res["would"].(map[string]any)
			release, _ := would["slot_release"].(map[string]any)
			if err != nil || release["outcome"] != c.outcome || would["slot"] == nil || len(term.killed) != 0 {
				t.Fatalf("the forced close, previewed: %v %v", res, err)
			}
			stub.set(func(s *stubState) { s.Park = c.plan })
			r.DryRun = false
			res, slot, err := closeWith(t, e, r)
			if err != nil || res["lifecycle_state"] != "closed" || slot == nil || slot["state"] != c.outcome || len(term.killed) != 1 {
				t.Fatalf("the forced close: %v %v", res, err)
			}
			if a := stub.attached(); len(a) != 1 || a[0].Lease != held.Lease || len(listedSlots(t, e)) != 1 {
				t.Fatalf("the slot: %+v, listed %+v", a, listedSlots(t, e))
			}
		})
	}
}

// The check of a worktree with many submodules takes git-slot long. The close
// waits for it as long as git-slot gives a command, and decides by its answer:
// what is delivered closes without --force, and what is not still refuses.
func TestACloseWaitsForASlowCheckOfItsWorktree(t *testing.T) {
	if testing.Short() {
		t.Skip("takes 30 s")
	}
	for _, c := range []struct{ plan, reason string }{
		{"slow:30s", ""},
		{"slow:30s:refuse:unpushed_commits", "worktree_unpushed_commits"},
	} {
		t.Run(c.plan, func(t *testing.T) {
			e, stub, session, _ := openedWithSlot(t)
			stub.set(func(s *stubState) { s.Plan = c.plan })
			// The command has no deadline of its own.
			res, err := e.CloseEpicFor(context.Background(), Operator{}, CloseRequest{Session: session, Asked: "close it", OpID: "op-close"})
			if killed := len(e.Rex.(*fakeTerm).killed); c.reason == "" {
				if err != nil || res.LifecycleState != store.EpicClosed || killed != 1 || len(stub.attached()) != 0 {
					t.Fatalf("the close: %+v %v; killed %d, attached %+v", res, err, killed, stub.attached())
				}
			} else if !hasReason(err, c.reason) || killed != 0 || len(stub.attached()) != 1 {
				t.Fatalf("the close: %+v %v; killed %d, attached %+v", res, err, killed, stub.attached())
			}
		})
	}
}

// git-slot is told how long its check may take: its own default, or what the
// caller has left. One that runs out ends itself and is no answer, which the
// refusal says with the limit, and says nothing of commits.
func TestACloseSaysThatTheCheckOfItsWorktreeRanOutOfTime(t *testing.T) {
	e, stub, session, _ := openedWithSlot(t)
	r := CloseRequest{Session: session, Asked: "close it", OpID: "op-close", DryRun: true}
	if _, err := e.CloseEpicFor(context.Background(), Operator{}, r); err != nil {
		t.Fatal(err)
	}
	if calls := stub.calls(); !strings.HasSuffix(calls[len(calls)-1], " --dry-run --timeout 2m0s") {
		t.Fatalf("git-slot was asked %q", calls)
	}
	stub.set(func(s *stubState) { s.Plan = "slow:1h" })
	r.DryRun = false
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	_, err := e.CloseEpicFor(ctx, Operator{}, r)
	f, ok := fault.As(err)
	if !ok || !hasReason(err, "worktree_unchecked") || !f.Retryable() || !strings.Contains(f.Message, "time limit of ") || strings.Contains(f.Hint, "commit and push") {
		t.Fatalf("the close: %+v (%v)", f, err)
	}
	if killed := e.Rex.(*fakeTerm).killed; len(killed) != 0 {
		t.Fatalf("a refused close killed %v", killed)
	}
}

// A slot git-slot calls broken is refused with what is wrong and the command
// that settles it, not with a word about commits: git-slot's own message only
// says to fix each problem.
func TestACloseSaysWhatIsWrongWithABrokenSlot(t *testing.T) {
	e, stub, session, _ := openedWithSlot(t)
	stub.set(func(s *stubState) { s.Slots[0].State = "broken" })
	_, _, err := closeWith(t, e, CloseRequest{Session: session, Asked: "close it", OpID: "op-close"})
	f, ok := fault.As(err)
	if !ok || !hasReason(err, "worktree_slot_broken") {
		t.Fatalf("the close: %v", err)
	}
	for _, want := range []string{"tracks origin/main, the default branch", "git branch --unset-upstream "} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("the refusal does not say %q: %v", want, err)
		}
	}
	if strings.Contains(f.Hint, "commit and push") || !strings.Contains(f.Hint, "--force") {
		t.Errorf("the hint: %s", f.Hint)
	}
}

// The refusal counts what is in the worktree, as epic diff lists it, and so
// does the preview of a forced close; a clean one previews its release.
func TestACloseCountsWhatItsWorktreeHolds(t *testing.T) {
	e, stub, session, _ := keptSlotWorld(t)
	stub.set(func(s *stubState) { s.Plan = "refuse:dirty" })
	r := CloseRequest{Session: session, Asked: "close it", DryRun: true}
	_, _, err := closeWith(t, e, r)
	f, _ := fault.As(err)
	if f == nil || f.Details["dirty"] != 2 || f.Details["unpushed"] != 1 || f.NextAction != "corex epic diff "+session {
		t.Fatalf("the refusal: %+v", f)
	}
	r.Force = true
	res, _, err := closeWith(t, e, r)
	would, _ := res["would"].(map[string]any)
	slot, _ := would["slot"].(map[string]any)
	wt, _ := slot["worktree"].(map[string]any)
	release, _ := would["slot_release"].(map[string]any)
	if err != nil || wt["dirty"] != float64(2) || wt["unpushed"] != float64(1) || release["reason"] != "dirty" {
		t.Fatalf("the preview: %v %v", res, err)
	}
	stub.set(func(s *stubState) { s.Plan = "" })
	r.Force = false
	res, _, err = closeWith(t, e, r)
	would, _ = res["would"].(map[string]any)
	release, _ = would["slot_release"].(map[string]any)
	if err != nil || release["outcome"] != "released" {
		t.Fatalf("the preview of a clean one: %v %v", res, err)
	}
}

// A close that began and did not finish is no pass over its worktree: when
// its kill failed, the Epic still runs, and a retry, with or without its op
// id, is refused as a first close is, previewed or not. Once the session is
// really gone the retry finishes, whatever the worktree holds by then: no
// agent is left to settle it.
func TestARetriedCloseFinishesOverItsWorktreeOnlyOnceTheSessionIsGone(t *testing.T) {
	for _, opID := range []string{"", "op-close"} {
		t.Run("op="+opID, func(t *testing.T) {
			e, stub, session, _ := openedWithSlot(t)
			term := e.Rex.(*fakeTerm)
			term.killErr = errors.New("rex went away mid-kill")
			if _, _, err := closeOf(t, e, session, opID); err == nil {
				t.Fatal("the close finished despite its kill failing")
			}
			if _, fenced, err := e.Store.ClosingOf(session); !fenced || err != nil {
				t.Fatalf("the close left no fence: %v", err)
			}
			term.killErr = nil
			stub.set(func(s *stubState) { s.Plan, s.Park = "refuse:dirty", "refuse:dirty" })
			r := CloseRequest{Session: session, Asked: "close it", OpID: opID}
			for _, dry := range []bool{true, false} {
				r.DryRun = dry
				if _, _, err := closeWith(t, e, r); !hasReason(err, "worktree_dirty") || len(term.killed) != 0 {
					t.Fatalf("the retry with the Epic running (dry run %v): %v, killed %v", dry, err, term.killed)
				}
			}
			if err := term.KillSession(context.Background(), session); err != nil {
				t.Fatal(err)
			}
			for _, dry := range []bool{true, false} {
				r.DryRun = dry
				res, slot, err := closeWith(t, e, r)
				if err != nil || !dry && (res["lifecycle_state"] != "closed" || slot == nil || slot["state"] != "kept") {
					t.Fatalf("the retry with the session gone (dry run %v): %v %v", dry, res, err)
				}
			}
		})
	}
}

// A keyed close whose retry its worktree refuses is not stuck: --force, under
// an op id of its own, closes the Epic, and the first op id then answers
// with that close.
func TestARefusedRetryIsForcedUnderItsOwnOpID(t *testing.T) {
	e, stub, session, _ := openedWithSlot(t)
	term := e.Rex.(*fakeTerm)
	term.killErr = errors.New("rex went away mid-kill")
	if _, _, err := closeOf(t, e, session, "op-1"); err == nil {
		t.Fatal("the close finished despite its kill failing")
	}
	term.killErr = nil
	stub.set(func(s *stubState) { s.Plan, s.Park = "refuse:dirty", "refuse:dirty" })
	if _, _, err := closeOf(t, e, session, "op-1"); !hasReason(err, "worktree_dirty") {
		t.Fatalf("the retry: %v", err)
	}
	if res, _, err := closeWith(t, e, CloseRequest{Session: session, Asked: "close it", OpID: "op-2", Force: true}); err != nil || res["lifecycle_state"] != "closed" {
		t.Fatalf("the forced close: %v %v", res, err)
	}
	if res, _, err := closeOf(t, e, session, "op-1"); err != nil || res["lifecycle_state"] != "closed" || res["replayed"] != true {
		t.Fatalf("the first op id, replayed: %v %v", res, err)
	}
}

// A close already done answers its retry from its tombstone, whatever became
// of the slot records since, and asks git-slot nothing. A close not done
// that cannot read them is refused as one git-slot does not answer.
func TestAnUnreadableSlotRecordStopsOnlyACloseNotDone(t *testing.T) {
	e, stub, session, _ := openedWithSlot(t)
	bad := e.Store.SlotAcquisitionPath("anon-bad")
	if err := os.WriteFile(bad, []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := closeOf(t, e, session, "op-close"); !hasReason(err, "worktree_unchecked") || !strings.Contains(err.Error(), "anon-bad") {
		t.Fatalf("a close over an unreadable record: %v", err)
	}
	if err := os.Remove(bad); err != nil {
		t.Fatal(err)
	}
	if _, _, err := closeOf(t, e, session, "op-close"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(bad, []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	asked := len(stub.calls())
	for _, opID := range []string{"op-close", "", "op-other"} {
		if res, _, err := closeOf(t, e, session, opID); err != nil || res["lifecycle_state"] != "closed" {
			t.Fatalf("a close already done, asked again with op id %q: %v %v", opID, res, err)
		}
	}
	if n := len(stub.calls()); n != asked {
		t.Fatalf("git-slot was asked %q", stub.calls()[asked:])
	}
}

// git-slot is asked nothing of an Epic the caller may not close.
func TestAnUnauthorizedCloseAsksGitSlotNothing(t *testing.T) {
	e, stub, session, _ := openedWithSlot(t)
	asked := len(stub.calls())
	for _, dry := range []bool{true, false} {
		_, _, err := closeWith(t, e, CloseRequest{Session: session, Hub: physical(t, t.TempDir()), Asked: "close it", DryRun: dry})
		if f, ok := fault.As(err); !ok || f.Code != fault.PermissionDenied {
			t.Fatalf("a close through another Hub (dry run %v): %v", dry, err)
		}
	}
	if n := len(stub.calls()); n != asked {
		t.Fatalf("git-slot was asked %q", stub.calls()[asked:])
	}
}

// begunClose is an Epic whose unforced close under op-1 failed to kill the
// session, and whose worktree has been dirty since.
func begunClose(t *testing.T) (Env, *gitSlotStub, *fakeTerm, string) {
	t.Helper()
	e, stub, session, _ := openedWithSlot(t)
	term := e.Rex.(*fakeTerm)
	term.killErr = errors.New("rex went away mid-kill")
	if _, _, err := closeOf(t, e, session, "op-1"); err == nil {
		t.Fatal("the close finished despite its kill failing")
	}
	term.killErr = nil
	stub.set(func(s *stubState) { s.Plan, s.Park = "refuse:dirty", "refuse:dirty" })
	return e, stub, term, session
}

// An op another close overtook is previewed as its retry is answered: from
// the closed Epic's tombstone, with nothing asked of Rex.
func TestAnOvertakenOpIsPreviewedFromTheTombstone(t *testing.T) {
	e, _, _, session := begunClose(t)
	if res, _, err := closeWith(t, e, CloseRequest{Session: session, Asked: "close it", OpID: "op-2", Force: true}); err != nil || res["lifecycle_state"] != "closed" {
		t.Fatalf("the forced close: %v %v", res, err)
	}
	down := &goneTerm{Terminal: e.Rex, inspect: func(context.Context) error { return errors.New("rex is down") }}
	e.Rex, e.RexOn = down, func(string) Terminal { return down }
	for _, dry := range []bool{true, false} {
		res, _, err := closeWith(t, e, CloseRequest{Session: session, Asked: "close it", OpID: "op-1", DryRun: dry})
		if err != nil || res["lifecycle_state"] != "closed" || res["changed"] != false || res["replayed"] != true {
			t.Fatalf("the overtaken op (dry run %v): %v %v", dry, res, err)
		}
	}
}

// quietRex is e with a Rex that fails the test when it is asked for a
// session.
func quietRex(t *testing.T, e Env) Env {
	quiet := &goneTerm{Terminal: e.Rex, inspect: func(context.Context) error {
		t.Error("Rex was asked for the session")
		return errors.New("rex is down")
	}}
	e.Rex, e.RexOn = quiet, func(string) Terminal { return quiet }
	return e
}

// Rex is asked whether the session is gone only when the answer could let a
// close through: not for one that has not begun, which the worktree refuses
// either way, nor for a preview under --force or of an Epic already closed,
// by whichever op, which nothing refuses and which still says what became of
// the slot.
func TestRexIsAskedOnlyOfACloseThatHasBegun(t *testing.T) {
	first, stub, session, _ := openedWithSlot(t)
	stub.set(func(s *stubState) { s.Plan, s.Park = "refuse:dirty", "refuse:dirty" })
	for _, opID := range []string{"", "op-1"} {
		for _, dry := range []bool{true, false} {
			r := CloseRequest{Session: session, Asked: "close it", OpID: opID, DryRun: dry}
			if _, _, err := closeWith(t, quietRex(t, first), r); !hasReason(err, "worktree_dirty") {
				t.Errorf("a first close under op id %q (dry run %v): %v", opID, dry, err)
			}
		}
	}

	e, _, _, session := begunClose(t)
	forced := CloseRequest{Session: session, Asked: "close it", OpID: "op-2", Force: true}
	preview := func(r CloseRequest) {
		t.Helper()
		r.DryRun = true
		res, _, err := closeWith(t, quietRex(t, e), r)
		would, _ := res["would"].(map[string]any)
		rel, _ := would["slot_release"].(map[string]any)
		if err != nil || rel["outcome"] != "kept" || rel["reason"] != "dirty" {
			t.Errorf("the preview under op id %q (forced %v): %v %v", r.OpID, r.Force, res, err)
		}
	}
	preview(forced)
	if _, _, err := closeWith(t, e, forced); err != nil {
		t.Fatal(err)
	}
	preview(forced)
	for _, opID := range []string{"", "op-1", "op-other"} {
		preview(CloseRequest{Session: session, Asked: "close it", OpID: opID})
	}
}

// goneTerm is a Terminal whose InspectSession answers inspect's error.
type goneTerm struct {
	Terminal
	inspect func(context.Context) error
}

func (g *goneTerm) InspectSession(ctx context.Context, _ string) (rex.Session, error) {
	return rex.Session{}, g.inspect(ctx)
}

// While a retry waits for Rex to say whether the session is gone, the
// lifecycle locks are free for every other command and hook.
func TestARetryWaitsForRexWithNoLockHeld(t *testing.T) {
	e, _, term, session := begunClose(t)
	asked, answer := make(chan struct{}), make(chan struct{})
	slow := &goneTerm{Terminal: term, inspect: func(ctx context.Context) error {
		close(asked)
		select {
		case <-answer:
		case <-ctx.Done():
		}
		return errors.New("rex cannot say")
	}}
	e.Rex, e.RexOn = slow, func(string) Terminal { return slow }
	done := make(chan error, 1)
	go func() {
		_, err := e.CloseEpicFor(context.Background(), Operator{}, CloseRequest{Session: session, Asked: "close it", OpID: "op-1"})
		done <- err
	}()
	select {
	case <-asked:
	case err := <-done:
		t.Fatalf("the retry asked Rex nothing: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	unlockEpic, err := e.Store.LockEpicLifecycle(ctx)
	if err == nil {
		var unlock func()
		if unlock, err = e.Store.LockLifecycle(ctx); err == nil {
			unlock()
		}
		unlockEpic()
	}
	close(answer)
	if err != nil {
		t.Errorf("a lifecycle lock was held while Rex was asked: %v", err)
	}
	if err := <-done; !hasReason(err, "worktree_dirty") || len(term.killed) != 0 {
		t.Errorf("the retry Rex could not answer for: %v, killed %v", err, term.killed)
	}
}

// A replay its worktree refuses changes nothing, the Hub that would have
// admitted it included.
func TestARefusedReplayRecordsNoHub(t *testing.T) {
	e, _, term, session := begunClose(t)
	op, ok, err := e.Store.EpicOp(store.EpicOpClose, "op-1")
	if err != nil || !ok {
		t.Fatal(ok, err)
	}
	op.HubDirs = nil
	if err := e.Store.PutEpicOp(op); err != nil {
		t.Fatal(err)
	}
	before, ok, err := e.Store.EpicOp(store.EpicOpClose, "op-1")
	if err != nil || !ok || len(before.HubDirs) != 0 {
		t.Fatal(before, ok, err)
	}
	hub := physical(t, t.TempDir())
	if err := e.Store.PutLink(core.Link{Hub: core.NewHubKey(fakeServer, hub), Epic: core.SessionKey{Server: op.Server, SessionID: session}}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := closeWith(t, e, CloseRequest{Session: session, Hub: hub, Asked: "close it", OpID: "op-1"}); !hasReason(err, "worktree_dirty") || len(term.killed) != 0 {
		t.Fatalf("the replay: %v", err)
	}
	if after, ok, err := e.Store.EpicOp(store.EpicOpClose, "op-1"); err != nil || !ok || !reflect.DeepEqual(after, before) {
		t.Fatalf("the refused replay changed its record: %+v (found %v, %v), was %+v", after, ok, err, before)
	}
}
