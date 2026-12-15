package app

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/loaful/corex/internal/amq"
	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/fault"
	"github.com/loaful/corex/internal/rex"
	"github.com/loaful/corex/internal/store"
)

// AwaitCouncil records per-seat delivery errors instead of aborting on the
// first failed delivery, still mails the remaining adopted seats, and preserves
// every adopted seat handle in res.Handles.
func TestAwaitCouncilPreservesPartialSeatsAndHandlesOnDeliveryFailure(t *testing.T) {
	e, term, loc := summonWorld(t)
	e.LookPath = installedOnly(core.Codex, core.Agy, core.Claude)
	res := summon(t, e, loc, "reviewer", councilOf(func(r *SummonRequest) { r.Asked = "council review" }))
	if len(term.launches) != 3 {
		t.Fatalf("launches %d", len(term.launches))
	}
	var handles []core.Handle
	for i, k := range []core.Kind{core.Codex, core.Agy, core.Claude} {
		rec := adoptLaunch(t, e, term, term.launches[i], k, fmt.Sprintf("seat-%d", i))
		handles = append(handles, rec.Handle)
	}
	// Inject a delivery error on the FIRST seat (codex); agy and claude must still be mailed.
	fakeAMQ, ok := e.AMQ.(*amq.Fake)
	if !ok {
		t.Fatalf("expected *amq.Fake, got %T", e.AMQ)
	}
	e.AMQ = fakeAMQ.WithFail(func(op string, args []string) error {
		if op == "send" && slices.Contains(args, string(handles[0])) {
			return errors.New("injected delivery error")
		}
		return nil
	})
	defer func() { e.AMQ = fakeAMQ.WithFail(nil) }()
	err := e.AwaitCouncil(context.Background(), loc, SummonRequest{Kind: "review_request", Subject: "look at #42"}, &res, time.Second)
	if err == nil || !strings.Contains(err.Error(), "injected delivery error") {
		t.Fatalf("AwaitCouncil err = %v, want injected delivery error", err)
	}
	if len(res.Handles) != 3 {
		t.Fatalf("handles = %v, want all 3 adopted handles preserved", res.Handles)
	}
	if res.Seats[0].Mailed || !strings.Contains(res.Seats[0].Error, "injected delivery error") {
		t.Errorf("seat 0 = %+v, want unmailed with error", res.Seats[0])
	}
	for i := 1; i < 3; i++ {
		if !res.Seats[i].Mailed || res.Seats[i].Error != "" {
			t.Errorf("seat %d = %+v, want mailed without error", i, res.Seats[i])
		}
		if n := len(unread(t, e, string(handles[i]))); n != 1 {
			t.Errorf("seat %d (%s) unread = %d, want 1", i, handles[i], n)
		}
	}
}

// CleanupSummon closes an unadopted summoned block via Rex.CloseBlock and
// deletes its store.Summon immediately, unblocking seatTaken and core.SummonCap
// without waiting for store.PendingSummonFor.
func TestCleanupSummonUnblocksSeatTakenAndSummonCap(t *testing.T) {
	ctx := context.Background()
	t.Run("unblocks seatTaken", func(t *testing.T) {
		e, term, loc := designLeadWorld(t)
		dir := workDir(t, e, "app")
		res := summon(t, e, loc, architectRole, leadSeat(dir, "codex"))
		if res.Action != "start" || res.Block == "" {
			t.Fatalf("first seat: %+v", res)
		}
		// While pending, a retry is refused by seatTaken.
		again := summon(t, e, loc, architectRole, leadSeat(dir, "codex"))
		if again.Action != "refused" || !strings.Contains(again.Reason, "not adopted yet") {
			t.Fatalf("expected seatTaken refusal, got %+v", again)
		}
		// Dry-run does not close or delete.
		dry, err := e.CleanupSummon(ctx, loc, res.Block, true)
		if err != nil || !dry.DryRun || dry.Action != "cleaned" || dry.Pane != PaneClosed {
			t.Fatalf("dry cleanup: %+v %v", dry, err)
		}
		if n, _ := e.Store.PendingSummons("session:s", e.Now()); n != 1 {
			t.Fatalf("dry cleanup deleted summon: pending=%d", n)
		}
		// Real cleanup closes the block and deletes the pending summon.
		cleaned, err := e.CleanupSummon(ctx, loc, res.Block, false)
		if err != nil || cleaned.Action != "cleaned" || cleaned.Pane != PaneClosed || cleaned.Token == "" {
			t.Fatalf("cleanup: %+v %v", cleaned, err)
		}
		if !slices.Contains(term.closed, res.Block) {
			t.Errorf("Rex.CloseBlock not called for %s; closed=%v", res.Block, term.closed)
		}
		if n, _ := e.Store.PendingSummons("session:s", e.Now()); n != 0 {
			t.Fatalf("pending after cleanup = %d, want 0", n)
		}
		// Immediate retry passes seatTaken without waiting PendingSummonFor.
		retry := summon(t, e, loc, architectRole, leadSeat(dir, "codex"))
		if retry.Action != "start" || retry.Block == "" {
			t.Fatalf("immediate retry after cleanup: %+v", retry)
		}
		// Idempotent repeat cleanup on already-closed block.
		term.mu.Lock()
		delete(term.windows, res.Block)
		term.mu.Unlock()
		repeat, err := e.CleanupSummon(ctx, loc, res.Block, false)
		if err != nil || repeat.Action != "already_cleaned" || repeat.Pane != PaneGone {
			t.Fatalf("repeat cleanup: %+v %v", repeat, err)
		}
	})

	t.Run("unblocks SummonCap and refuses adopted block", func(t *testing.T) {
		e, term, loc := summonWorld(t)
		if term.sessions == nil {
			term.sessions = map[string]string{}
		}
		// Fill up to SummonCap-1 live agents (caller is 1, add 4 more -> 5 live).
		for i := 0; i < core.SummonCap-2; i++ {
			blk := fmt.Sprintf("block:live-%d", i)
			term.windows[blk] = fmt.Sprintf("window:live-%d", i)
			term.sessions[fmt.Sprintf("window:live-%d", i)] = "session:s"
			add(t, e, seed{Handle: core.Handle(fmt.Sprintf("codex-2%d", i)), Kind: core.Codex, Server: fakeServer, BlockID: blk, SessionID: "session:s", Role: "implementer", AgentPID: 100 + i, AgentSessionID: fmt.Sprintf("s-%d", i), AdoptedAt: e.Now()})
		}
		// Summon 6th agent (unadopted) -> fills cap to 6.
		res := summon(t, e, loc, "reviewer", func(r *SummonRequest) { r.Asked = "review please" })
		if res.Action != "start" || res.Block == "" {
			t.Fatalf("6th summon: %+v", res)
		}
		// 7th summon is refused by cap.
		capped := summon(t, e, loc, "editor", func(r *SummonRequest) { r.Asked = "edit please" })
		if capped.Action != "refused" || !strings.Contains(capped.Reason, "cap") {
			t.Fatalf("expected cap refusal, got %+v", capped)
		}
		// Cleanup the unadopted 6th block -> cap immediately drops back to 5.
		if _, err := e.CleanupSummon(ctx, loc, res.Block, false); err != nil {
			t.Fatalf("cleanup: %v", err)
		}
		// Immediate retry succeeds!
		retry := summon(t, e, loc, "editor", func(r *SummonRequest) { r.Asked = "edit please" })
		if retry.Action != "start" || retry.Block == "" {
			t.Fatalf("retry after cleanup: %+v", retry)
		}
		// Refuses a block that already has a live adopted agent.
		_, err := e.CleanupSummon(ctx, loc, "block:live-0", false)
		f, ok := fault.As(err)
		if !ok || f.Code != fault.Conflict || f.NextAction != "corex agent retire codex-20" {
			t.Fatalf("cleanup of live adopted block: err=%v fault=%+v", err, f)
		}
	})

	t.Run("preserves ordinary pane on dry-run and execution", func(t *testing.T) {
		e, term, loc := summonWorld(t)
		if term.sessions == nil {
			term.sessions = map[string]string{}
		}
		const ordinary = "block:ordinary-shell"
		term.windows[ordinary] = "window:ordinary"
		term.sessions["window:ordinary"] = "session:s"

		for _, dry := range []bool{true, false} {
			_, err := e.CleanupSummon(ctx, loc, ordinary, dry)
			f, ok := fault.As(err)
			if !ok || f.Code != fault.Conflict || f.Details["reason"] != "not_a_pending_summon" {
				t.Fatalf("cleanup ordinary pane (dry=%v): err=%v fault=%+v", dry, err, f)
			}
			if slices.Contains(term.closed, ordinary) {
				t.Fatalf("ordinary pane %s was closed (dry=%v); closed=%v", ordinary, dry, term.closed)
			}
		}
	})

	t.Run("refuses mismatched summon records and matches server+session+block", func(t *testing.T) {
		e, term, loc := summonWorld(t)
		if term.sessions == nil {
			term.sessions = map[string]string{}
		}
		now := e.Now()
		cases := []struct {
			name  string
			token string
			block string
			sm    store.Summon
		}{
			{
				name:  "different rex server",
				token: "tok-other-server",
				block: "block:other-server",
				sm:    store.Summon{Parent: "claude-01", Depth: 1, For: "reviewer", Server: "unix:///other-rex.sock", Block: "block:other-server", Session: "session:s", At: now},
			},
			{
				name:  "empty rex server",
				token: "tok-empty-server",
				block: "block:empty-server",
				sm:    store.Summon{Parent: "claude-01", Depth: 1, For: "reviewer", Server: "", Block: "block:empty-server", Session: "session:s", At: now},
			},
			{
				name:  "different session",
				token: "tok-other-session",
				block: "block:other-session",
				sm:    store.Summon{Parent: "claude-01", Depth: 1, For: "reviewer", Server: fakeServer, Block: "block:other-session", Session: "session:other", At: now},
			},
		}
		for _, tc := range cases {
			term.windows[tc.block] = "window:" + tc.block
			term.sessions["window:"+tc.block] = "session:s"
			if err := e.Store.PutSummon(tc.token, tc.sm); err != nil {
				t.Fatalf("%s: PutSummon: %v", tc.name, err)
			}
			for _, dry := range []bool{true, false} {
				_, err := e.CleanupSummon(ctx, loc, tc.block, dry)
				f, ok := fault.As(err)
				if !ok || f.Code != fault.Conflict || f.Details["reason"] != "not_a_pending_summon" {
					t.Fatalf("%s (dry=%v): err=%v fault=%+v", tc.name, dry, err, f)
				}
				if slices.Contains(term.closed, tc.block) {
					t.Fatalf("%s (dry=%v): pane %s was closed; closed=%v", tc.name, dry, tc.block, term.closed)
				}
				if _, exists, err := e.Store.Summon(tc.token); err != nil || !exists {
					t.Fatalf("%s (dry=%v): mismatched summon %s was deleted (exists=%v err=%v)", tc.name, dry, tc.token, exists, err)
				}
			}
		}

		// When the pane is already gone and only a mismatched record exists,
		// CleanupSummon returns already_cleaned without deleting the mismatched record.
		term.mu.Lock()
		term.gone = true
		term.mu.Unlock()
		gone, err := e.CleanupSummon(ctx, loc, "block:other-server", false)
		term.mu.Lock()
		term.gone = false
		term.mu.Unlock()
		if err != nil || gone.Action != "already_cleaned" || gone.Pane != PaneGone {
			t.Fatalf("gone pane with mismatched server record: %+v %v", gone, err)
		}
		if _, exists, err := e.Store.Summon("tok-other-server"); err != nil || !exists {
			t.Fatalf("mismatched server record was deleted on gone pane (exists=%v err=%v)", exists, err)
		}

		// When a mismatched record and a matching record share the same block ID,
		// CleanupSummon cleans only the matching (server, session, block) record.
		const sharedBlock = "block:shared-id"
		term.windows[sharedBlock] = "window:shared"
		term.sessions["window:shared"] = "session:s"
		if err := e.Store.PutSummon("00-tok-foreign", store.Summon{
			Parent: "claude-01", Depth: 1, For: "reviewer", Server: "unix:///other-rex.sock", Block: sharedBlock, Session: "session:s", At: now,
		}); err != nil {
			t.Fatal(err)
		}
		if err := e.Store.PutSummon("zz-tok-local", store.Summon{
			Parent: "claude-01", Depth: 1, For: "reviewer", Server: fakeServer, Block: sharedBlock, Session: "session:s", At: now,
		}); err != nil {
			t.Fatal(err)
		}
		cleaned, err := e.CleanupSummon(ctx, loc, sharedBlock, false)
		if err != nil || cleaned.Action != "cleaned" || cleaned.Pane != PaneClosed || cleaned.Token != "zz-tok-local" {
			t.Fatalf("cleanup shared block: %+v %v", cleaned, err)
		}
		if !slices.Contains(term.closed, sharedBlock) {
			t.Fatalf("shared block %s was not closed; closed=%v", sharedBlock, term.closed)
		}
		if _, exists, err := e.Store.Summon("zz-tok-local"); err != nil || exists {
			t.Fatalf("local summon was not deleted (exists=%v err=%v)", exists, err)
		}
		if _, exists, err := e.Store.Summon("00-tok-foreign"); err != nil || !exists {
			t.Fatalf("foreign summon was unexpectedly deleted (exists=%v err=%v)", exists, err)
		}
	})
}

// replayConsult populates Hint and NextAction on uncertain_binding, and
// DismissUnboundConsult marks an unbound ConsultPending receipt closed by
// receipt ID or op ID so the uncertain_binding deadlock is cleared.
func TestConsultUncertainBindingHintsAndDismissUnbound(t *testing.T) {
	ctx := context.Background()
	e, term, _, personal := consultWorld(t)
	term.mu.Lock()
	term.launchThenFail = errors.New("rex reply lost")
	term.mu.Unlock()

	_, err := e.OpenConsult(ctx, personal, ConsultRequest{Name: "lost", Harness: "claude", Asked: "check login", OpID: "op:lost"})
	if err == nil {
		t.Fatal("expected NewWindow error")
	}
	// Retry with same op-id hits uncertain_binding with Hint and NextAction.
	_, err = e.OpenConsult(ctx, personal, ConsultRequest{Name: "lost", Harness: "claude", Asked: "check login", OpID: "op:lost"})
	f, ok := fault.As(err)
	if !ok || f.Code != fault.Conflict || f.Details["reason"] != "uncertain_binding" {
		t.Fatalf("replay err = %v", err)
	}
	if f.Hint == "" || f.NextAction != "corex consult close --op-id op:lost" {
		t.Fatalf("uncertain_binding missing hint/next_action: hint=%q next=%q", f.Hint, f.NextAction)
	}
	rcptID, _ := f.Details["receipt_id"].(string)
	if rcptID == "" {
		t.Fatalf("uncertain_binding missing receipt_id in details: %+v", f.Details)
	}

	// ListConsults exposes the receipt_id for the unbound consult.
	entries, err := e.ListConsults(ctx, personal, "", false)
	if err != nil || len(entries) != 1 || entries[0].Receipt != rcptID || entries[0].Status != ConsultUnbound {
		t.Fatalf("ListConsults = %+v %v", entries, err)
	}

	// Dismiss by --op-id marks it closed and clears the uncertain_binding deadlock.
	closed, err := e.DismissUnboundConsult(ctx, personal, "", "op:lost", false)
	if err != nil || closed.Action != "closed" || closed.Receipt != rcptID || closed.OpID != "op:lost" {
		t.Fatalf("DismissUnboundConsult = %+v %v", closed, err)
	}
	// Idempotent repeat returns already_closed.
	again, err := e.DismissUnboundConsult(ctx, personal, rcptID, "", false)
	if err != nil || again.Action != "already_closed" {
		t.Fatalf("repeat DismissUnboundConsult = %+v %v", again, err)
	}
	// Open ListConsults no longer shows the dismissed receipt.
	entries, err = e.ListConsults(ctx, personal, "", false)
	if err != nil || len(entries) != 0 {
		t.Fatalf("open ListConsults after dismiss = %+v %v", entries, err)
	}
	// Retrying OpenConsult with the same op-id no longer deadlocks with uncertain_binding.
	replayed, err := e.OpenConsult(ctx, personal, ConsultRequest{Name: "lost", Harness: "claude", Asked: "check login", OpID: "op:lost"})
	if err != nil || !replayed.Replayed || replayed.Status != store.ConsultClosed {
		t.Fatalf("replay after dismiss = %+v %v", replayed, err)
	}

	// Also verify dismissing by receipt ID directly (no op-id) and refusing bound receipts.
	_, err = e.OpenConsult(ctx, personal, ConsultRequest{Name: "lost2", Harness: "claude", Asked: "check auth"})
	if err == nil {
		t.Fatal("expected NewWindow error for lost2")
	}
	entries, err = e.ListConsults(ctx, personal, "", false)
	if err != nil || len(entries) != 1 || entries[0].Receipt == "" {
		t.Fatalf("ListConsults for lost2 = %+v %v", entries, err)
	}
	if closed2, err := e.DismissUnboundConsult(ctx, personal, entries[0].Receipt, "", false); err != nil || closed2.Action != "closed" {
		t.Fatalf("dismiss by receipt id = %+v %v", closed2, err)
	}

	// Bound receipt is refused by DismissUnboundConsult.
	term.mu.Lock()
	term.launchThenFail = nil
	term.mu.Unlock()
	bound := openConsult(t, e, personal, "bound")
	_, err = e.DismissUnboundConsult(ctx, personal, bound.Receipt(), "", false)
	bf, ok := fault.As(err)
	if !ok || bf.Code != fault.Conflict || bf.NextAction != "corex consult close "+bound.Block {
		t.Fatalf("dismiss bound receipt = %v (%+v)", err, bf)
	}
}

// freeShell and ReviveEpic succeed when a pane shows an idle shell prompt with
// residual scrollback above it, while still rejecting drafts, continuation
// prompts, and program output.
func TestReviveFreeShellWithResidualScrollback(t *testing.T) {
	w := newReviveWorld(t)
	w.term.mu.Lock()
	w.term.screens["block:o"] = "❯ ls\r\nREADME.md\r\n❯ \r\n"
	w.term.screens["block:n"] = "user@host:~/app$ git status\r\nnothing to commit\r\nuser@host:~/app$ \r\n"
	w.term.screens["block:w"] = "host% echo hi\r\nhi\r\nhost% \r\n"
	w.term.mu.Unlock()

	res, err := w.revive(ReviveRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if !res.Ready() {
		t.Fatalf("revive with residual scrollback not ready: %+v", res)
	}
	for _, h := range []core.Handle{"pi-01", "pi-02", "pi-03"} {
		if a := byHandle(res)[h]; a.Action != ReviveResumedInPlace || a.Status != ReviveReady {
			t.Errorf("%s: %+v, want resumed_in_place ready", h, a)
		}
	}

	// Verify unsafe screens are still rejected by freeShell.
	ctx := context.Background()
	rec := recordOf(t, w.e, "pi-01")
	w.term.mu.Lock()
	w.term.fgs["block:o"] = rex.Process{PID: shellPID, Name: "-fish"}
	w.term.mu.Unlock()
	unsafe := map[string]string{
		"draft after scrollback":   "❯ ls\r\nREADME.md\r\n❯ git push --force\r\n",
		"bash continuation prompt": "user@host:~$ echo \"pending\r\n> \r\n",
		"zsh continuation prompt":  "host% echo \"pending\r\ndquote> \r\n",
		"fish multi-line edit":     "❯ echo 'a\r\n  b #\r\n",
		"program output":           "$ \r\nhello\r\n",
	}
	for name, screen := range unsafe {
		w.term.mu.Lock()
		w.term.screens["block:o"] = screen
		w.term.mu.Unlock()
		reason, _, err := w.e.freeShell(ctx, core.SessionKey{Server: fakeServer, SessionID: reviveSess}, rec)
		if err != nil || reason == "" {
			t.Errorf("%s: freeShell allowed unsafe screen (reason=%q, err=%v)", name, reason, err)
		}
	}
}
