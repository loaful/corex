package app

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/store"
)

// These cases call the writers of an occupant's state directly, with the
// record they read before its handle was forgotten: the fence each writer
// goes through (writeOccupied / stillLeased) is the seam under test.

// An announcement confirmed after its occupant left and was forgotten (the
// doorbell's confirmation outlived the close) writes no ledger for the
// handle's next holder.
func TestAStaleAnnouncementLeavesNoLedgerForTheNextHolder(t *testing.T) {
	e := realAmqEnv(t, &fakeTerm{state: "idle", windows: map[string]string{}})
	ctx := context.Background()
	add(t, e, seed{Handle: "codex-05", Kind: core.Codex, Server: fakeServer, BlockID: "block:codex-05", SessionID: "session:s", WindowID: "window:1", AdoptedAt: time.Now()})
	stale := recordOf(t, e, "codex-05")
	past := time.Now()
	add(t, e, seed{Handle: "codex-05", Kind: core.Codex, Server: fakeServer, BlockID: "block:codex-05", SessionID: "session:s", WindowID: "window:1", AdoptedAt: past, DepartedAt: &past, DepartReason: store.DepartEpicClosed})
	if err := e.Store.ForgetIdentity("codex-05"); err != nil {
		t.Fatal(err)
	}
	e.markAnnounced(ctx, e.Paths.Root(), stale, []string{"m1"})
	if left := occupantFiles(t, e, "codex-05"); len(left) != 0 {
		t.Fatalf("a stale announcement outlived the forget: %v", left)
	}
}

// Every writer of an occupant's state that read the occupant before its
// handle was forgotten writes nothing afterwards, whether the handle stays
// free or is taken again, even by the same process in the same block
// (whose new lease starts its epochs over).
func TestNoOccupantWriterOutlivesAForget(t *testing.T) {
	for _, retaken := range []bool{false, true} {
		e := realAmqEnv(t, &fakeTerm{state: "idle", windows: map[string]string{}})
		ctx := context.Background()
		const h = core.Handle("claude-05")
		first := time.Now().Add(-time.Hour)
		live := seed{Handle: h, Kind: core.Claude, Role: core.PersonalRole, Server: fakeServer, BlockID: "block:p", AgentPID: os.Getpid(), AdoptedAt: first}
		add(t, e, live)
		stale := recordOf(t, e, h)
		gone := live
		gone.DepartedAt, gone.DepartReason = &first, store.DepartSessionEnd
		add(t, e, gone)
		if err := e.Store.ForgetIdentity(h); err != nil {
			t.Fatal(err)
		}
		if retaken {
			again := live
			again.AdoptedAt = time.Now()
			add(t, e, again)
			if now := recordOf(t, e, h); now.lease.Epoch != stale.lease.Epoch {
				t.Fatalf("setup: epochs %d and %d, want the same", stale.lease.Epoch, now.lease.Epoch)
			}
		}
		e.touchActivity(ctx, stale)
		if err := e.markTurnError(ctx, stale); err != nil {
			t.Fatal(err)
		}
		e.recordTurn(ctx, stale, core.TurnWorking, HookInput{}, true)
		e.syncTitle(ctx, core.Claude, EventSessionStart, stale, "s-old")
		e.askTask(ctx, core.Claude, EventPrompt, stale, "s-old")
		e.checkableSent(ctx, stale)
		e.markAnnounced(ctx, e.Paths.Root(), stale, []string{"m1"})
		if err := e.noteWindow(ctx, stale, "an old note"); err != nil {
			t.Fatal(err)
		}
		if _, err := e.announceMail(ctx, stale, HookInput{}, core.PromptSubmitted, nil, true, nil, core.ContextCap); err != nil {
			t.Fatal(err)
		}
		e.recordInject(ctx, h, &stale, core.Attempt{At: e.Now(), Outcome: core.Outcome{Progress: core.Accepted}}, time.Now().Add(time.Minute))
		// The new holder's own identity and lease are all there is.
		left := slices.DeleteFunc(occupantFiles(t, e, h), func(p string) bool {
			return retaken && (p == filepath.Join("identities", "claude-05.json") || p == filepath.Join("leases", "claude-05.json"))
		})
		if len(left) != 0 {
			t.Fatalf("retaken=%v: a stale writer wrote after the forget: %v", retaken, left)
		}
	}
}
