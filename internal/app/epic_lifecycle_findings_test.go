package app

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/fault"
	"github.com/loaful/corex/internal/rex"
	"github.com/loaful/corex/internal/store"
)

// TestFinding1OpenOpIDNeverCreatesDuplicateSessionAfterClose guards
// AtMostOneSessionPerOpenOp across the crash/close/retry interleavings found by
// EpicLifecycle.tla (both single-open and multi-open + stranger).
func TestFinding1OpenOpIDNeverCreatesDuplicateSessionAfterClose(t *testing.T) {
	t.Run("PolicyOnlyCloseThenRetry", func(t *testing.T) {
		e, term, loc, goal := openEpicWorld(t)
		req := EpicRequest{Name: "login revamp", Dir: filepath.Dir(goal), Goal: goal, OpID: "op-f1-policy"}
		repair := breakOpRecord(t, e, term, req.OpID)
		first, err := openWithin(e, loc, req, time.Second)
		if err == nil || first.SessionID != "session:epic-1" {
			t.Fatalf("expected PutEpicOp failure after creating session:epic-1, got %+v err=%v", first, err)
		}
		repair()

		ctx := context.Background()
		closeRes, err := e.CloseEpicFor(ctx, Operator{}, CloseRequest{Session: "session:epic-1", Asked: "cancel it"})
		if err != nil || closeRes.LifecycleState != store.EpicClosed {
			t.Fatalf("operator close of unrecorded Epic: %+v err=%v", closeRes, err)
		}

		retry, err := openWithin(e, loc, req, time.Second)
		if err == nil {
			t.Fatalf("retry after close unexpectedly succeeded: %+v", retry)
		}
		if !isCode(err, fault.Conflict) {
			t.Errorf("retry after close err=%v, want fault.Conflict", err)
		}
		if len(term.sessions_) != 1 {
			t.Fatalf("AtMostOneSessionPerOpenOp violated: single OpID created %d sessions (%+v)", len(term.sessions_), term.sessions_)
		}
	})

	t.Run("PolicyOnlyCloseCrashesAfterKillBeforeTombstoneThenRetry", func(t *testing.T) {
		e, term, loc, goal := openEpicWorld(t)
		req := EpicRequest{Name: "login revamp", Dir: filepath.Dir(goal), Goal: goal, OpID: "op-f1-crash-mid-close"}
		repair := breakOpRecord(t, e, term, req.OpID)
		first, err := openWithin(e, loc, req, time.Second)
		if err == nil || first.SessionID != "session:epic-1" {
			t.Fatalf("first open: %+v err=%v", first, err)
		}
		repair()

		// Simulate a crash immediately after KillSession and before lifecycle.json
		// is written by making the session directory read-only on KillSession.
		sessDir := e.Paths.SessionDir("session:epic-1")
		ctx := context.Background()
		origTerm := e.Rex
		origRexOn := e.RexOn
		hooked := &hookTerm{
			Terminal: origTerm,
			afterKill: func(session string) {
				if session == "session:epic-1" {
					_ = os.Chmod(sessDir, 0o500)
				}
			},
		}
		e.Rex = hooked
		e.RexOn = func(string) Terminal { return hooked }
		t.Cleanup(func() { _ = os.Chmod(sessDir, 0o700) })

		if _, err := e.CloseEpicFor(ctx, Operator{}, CloseRequest{Session: "session:epic-1", Asked: "cancel it"}); err == nil {
			t.Fatal("expected close to fail writing closed tombstone on read-only session dir")
		}
		if err := os.Chmod(sessDir, 0o700); err != nil {
			t.Fatal(err)
		}
		e.Rex = origTerm
		e.RexOn = origRexOn

		retry, err := openWithin(e, loc, req, time.Second)
		if err == nil {
			t.Fatalf("retry after mid-close kill unexpectedly succeeded: %+v", retry)
		}
		if len(term.sessions_) != 1 {
			t.Fatalf("AtMostOneSessionPerOpenOp violated after mid-close crash: %d sessions created", len(term.sessions_))
		}
	})

	t.Run("UnpoliciedHandBackCloseThenRetry", func(t *testing.T) {
		e, term, loc, goal := openEpicWorld(t)
		req := EpicRequest{Name: "login revamp", Dir: filepath.Dir(goal), Goal: goal, OpID: "op-f1-unpolicied-hb"}
		openEpicFailingAfterCreate(t, e, term, loc, req)

		// No policy.json exists, but a hand-back seeded lifecycle.json (OpenOpID == "", OpenedAt == zero).
		if err := e.Store.PutEpicLifecycle(store.EpicLifecycle{
			SessionID: "session:epic-1",
			Server:    fakeServer,
			State:     store.EpicHandBack,
			HandBacks: []store.HandBackRef{{Seq: 1, Digest: "sha256:hb1", At: time.Now().UTC()}},
			UpdatedAt: time.Now().UTC(),
		}); err != nil {
			t.Fatal(err)
		}

		ctx := context.Background()
		closeRes, err := e.CloseEpicFor(ctx, Operator{}, CloseRequest{Session: "session:epic-1", Asked: "cancel it"})
		if err != nil || closeRes.LifecycleState != store.EpicClosed {
			t.Fatalf("operator close via hand-back lifecycle: %+v err=%v", closeRes, err)
		}

		retry, err := openWithin(e, loc, req, time.Second)
		if err == nil {
			t.Fatalf("retry after closing unpolicied hand-back Epic unexpectedly succeeded: %+v", retry)
		}
		if len(term.sessions_) != 1 {
			t.Fatalf("AtMostOneSessionPerOpenOp violated (unpolicied+handback): %d sessions created", len(term.sessions_))
		}
	})

	t.Run("MultiOpenClosingSecondBindsOnlySecondAndKeepsFirst", func(t *testing.T) {
		e, term, loc, goal := openEpicWorld(t)
		dir := filepath.Dir(goal)
		req1 := EpicRequest{Name: "same label", Dir: dir, Asked: "goal one", OpID: "op-f1-multi-1"}
		req2 := EpicRequest{Name: "same label", Dir: dir, Asked: "goal two", OpID: "op-f1-multi-2"}

		// o1 creates session:epic-1 without policy.json.
		openEpicFailingAfterCreate(t, e, term, loc, req1)
		// o2 creates session:epic-2 with policy.json, then fails PutEpicOp.
		repair2 := breakOpRecord(t, e, term, req2.OpID)
		res2, err := openWithin(e, loc, req2, time.Second)
		if err == nil || res2.SessionID != "session:epic-2" {
			t.Fatalf("o2 first open: %+v err=%v", res2, err)
		}
		repair2()

		// Operator closes session:epic-2; policy.OpenOpID binds o2 (not o1).
		ctx := context.Background()
		closeRes, err := e.CloseEpicFor(ctx, Operator{}, CloseRequest{Session: "session:epic-2", Asked: "cancel second"})
		if err != nil || closeRes.LifecycleState != store.EpicClosed {
			t.Fatalf("close session:epic-2: %+v err=%v", closeRes, err)
		}

		// Retrying o2 MUST fail closed and create no third session.
		if retry2, err := openWithin(e, loc, req2, time.Second); err == nil || !isCode(err, fault.Conflict) {
			t.Fatalf("o2 retry after close: %+v err=%v, want fault.Conflict", retry2, err)
		}
		if len(term.sessions_) != 2 {
			t.Fatalf("o2 retry created a duplicate session: %d sessions", len(term.sessions_))
		}

		// Retrying o1 MUST still adopt its own live session:epic-1, once its
		// lead holds the handle o1 reserved for it.
		o1, _, _ := e.Store.EpicOp(store.EpicOpOpen, req1.OpID)
		put(t, e, seed{Handle: o1.LeadHandle, Kind: core.Claude, Role: implementerRole, BlockID: "block:epic-1-1", SessionID: "session:epic-1", AdoptedAt: time.Now(), Launch: o1.LeadLaunch})
		retry1, err := openWithin(e, loc, req1, 2*time.Second)
		if err != nil || !retry1.Replayed || retry1.SessionID != "session:epic-1" {
			t.Fatalf("o1 retry: %+v err=%v, want replayed session:epic-1", retry1, err)
		}
		if len(term.sessions_) != 2 {
			t.Fatalf("o1 retry created an extra session: %d sessions", len(term.sessions_))
		}
	})

	t.Run("MultiOpenAmbiguousCloseWithoutPolicyRefusesWithoutKilling", func(t *testing.T) {
		e, term, loc, goal := openEpicWorld(t)
		dir := filepath.Dir(goal)
		req1 := EpicRequest{Name: "same label", Dir: dir, Asked: "goal one", OpID: "op-f1-amb-1"}
		req2 := EpicRequest{Name: "same label", Dir: dir, Asked: "goal two", OpID: "op-f1-amb-2"}

		openEpicFailingAfterCreate(t, e, term, loc, req1)
		term.mu.Lock()
		term.killed = append(term.killed, "session:epic-1")
		term.mu.Unlock()
		openEpicFailingAfterCreate(t, e, term, loc, req2)

		// session:epic-2 has no policy.json (only a hand-back lifecycle.json), and
		// neither op-f1-amb-1 nor op-f1-amb-2 lists session:epic-2 in PriorSessions.
		if err := e.Store.PutEpicLifecycle(store.EpicLifecycle{
			SessionID: "session:epic-2",
			Server:    fakeServer,
			State:     store.EpicHandBack,
			HandBacks: []store.HandBackRef{{Seq: 1, Digest: "sha256:hb2", At: time.Now().UTC()}},
			UpdatedAt: time.Now().UTC(),
		}); err != nil {
			t.Fatal(err)
		}

		ctx := context.Background()
		if _, err := e.CloseEpicFor(ctx, Operator{}, CloseRequest{Session: "session:epic-2", Asked: "close it"}); !isCode(err, fault.Conflict) {
			t.Fatalf("ambiguous close err=%v, want fault.Conflict", err)
		}
		term.mu.Lock()
		killed := slices.Contains(term.killed, "session:epic-2")
		term.mu.Unlock()
		if killed {
			t.Fatal("ambiguous close killed session:epic-2 despite refusing")
		}
	})

	t.Run("PolicyOpenOpIDPreventsDuplicateAfterRawSessionKill", func(t *testing.T) {
		e, term, loc, goal := openEpicWorld(t)
		req := EpicRequest{Name: "login revamp", Dir: filepath.Dir(goal), Goal: goal, OpID: "op-f1-raw-kill"}
		repair := breakOpRecord(t, e, term, req.OpID)
		first, err := openWithin(e, loc, req, time.Second)
		if err == nil || first.SessionID != "session:epic-1" {
			t.Fatalf("first open: %+v err=%v", first, err)
		}
		repair()

		// Raw session deletion outside CloseEpicFor leaves policy.json (stamped
		// with OpenOpID) on disk with no live Rex session and no lifecycle.json.
		term.mu.Lock()
		term.killed = append(term.killed, "session:epic-1")
		term.mu.Unlock()

		retry, err := openWithin(e, loc, req, time.Second)
		if err == nil || !retry.Replayed || retry.SessionID != "session:epic-1" {
			t.Fatalf("retry after raw kill: %+v err=%v, want replayed error naming session:epic-1", retry, err)
		}
		if len(term.sessions_) != 1 {
			t.Fatalf("adoptCreated created a second session after raw kill: %d sessions", len(term.sessions_))
		}
	})
}

// TestFinding2ClosePreservesClosedLinksWhenLifecycleAbsent guards
// ClosedLinksPreserved when lifecycle.json is initially absent and close crashes
// after DeleteLink or races with an unkeyed close.
func TestFinding2ClosePreservesClosedLinksWhenLifecycleAbsent(t *testing.T) {
	t.Run("KeyedCloseCrashAfterUnlinkThenUnkeyedCloseAndReplay", func(t *testing.T) {
		e, _, loc := closeWorld(t)
		// PolicyEpic authorizes an unkeyed non-personal operator close even with no lifecycle.json.
		if err := e.Store.PutSessionPolicy(store.SessionPolicy{
			Kind:      store.PolicyEpic,
			SessionID: "session:epic",
			Server:    fakeServer,
			Delegated: true,
			CreatedAt: time.Now().UTC(),
		}); err != nil {
			t.Fatal(err)
		}
		if _, ok, err := e.Store.EpicLifecycle("session:epic"); err != nil || ok {
			t.Fatalf("precondition: lifecycle.json must be absent, ok=%v err=%v", ok, err)
		}

		// Fail lifecycle.json write ONLY at advanceEpic(EpicClosed) after DeleteLink
		// by waiting until links are deleted before chmodding the session directory.
		sessDir := e.Paths.SessionDir("session:epic")
		baseNow := e.Now
		armed := true
		e.Now = func() time.Time {
			if armed {
				if links, err := e.Store.Links(); err == nil && len(links) == 0 {
					armed = false
					_ = os.Chmod(sessDir, 0o500)
				}
			}
			return baseNow()
		}
		t.Cleanup(func() { _ = os.Chmod(sessDir, 0o700) })

		req := CloseRequest{Session: "session:epic", Asked: "close it", OpID: "c-f2-1"}
		if _, err := closeEpic(e, loc, req); err == nil {
			t.Fatal("expected keyed close to fail writing closed tombstone after DeleteLink")
		}
		e.Now = baseNow
		if err := os.Chmod(sessDir, 0o700); err != nil {
			t.Fatal(err)
		}

		// Unkeyed operator close finishes closing session:epic while active links are already empty.
		ctx := context.Background()
		res, err := e.CloseEpicFor(ctx, Operator{}, CloseRequest{Session: "session:epic", Asked: "finish close"})
		if err != nil || res.LifecycleState != store.EpicClosed {
			t.Fatalf("unkeyed close: %+v err=%v", res, err)
		}

		lc, ok, err := e.Store.EpicLifecycle("session:epic")
		if err != nil || !ok || lc.State != store.EpicClosed {
			t.Fatalf("tombstone: %+v ok=%v err=%v", lc, ok, err)
		}
		if len(lc.ClosedLinks) != 1 || lc.ClosedLinks[0].Epic.SessionID != "session:epic" {
			t.Fatalf("ClosedLinksPreserved violated after unkeyed close: ClosedLinks=%+v", lc.ClosedLinks)
		}

		// Replay of c-f2-1 also succeeds cleanly and keeps ClosedLinks intact.
		replayRes, err := closeEpic(e, loc, req)
		if err != nil || !replayRes.Replayed || replayRes.LifecycleState != store.EpicClosed {
			t.Fatalf("replay of c-f2-1: %+v err=%v", replayRes, err)
		}
		lc, _, _ = e.Store.EpicLifecycle("session:epic")
		if len(lc.ClosedLinks) != 1 {
			t.Fatalf("ClosedLinks after replay=%+v, want 1", lc.ClosedLinks)
		}
	})

	t.Run("ReplayCloseMergesOpClosedLinksIntoAlreadyClosedTombstone", func(t *testing.T) {
		e, _, loc := closeWorld(t)
		me := recordOf(t, e, "claude-01")
		ep, err := e.gatewayEndpoint(me)
		if err != nil {
			t.Fatal(err)
		}
		req := CloseRequest{Session: "session:epic", Asked: "close it", OpID: "c-f2-merge"}
		hash, err := e.closeHash(closer{op: Operator{Agent: &me}, me: ep}, req)
		if err != nil {
			t.Fatal(err)
		}
		grantLink := core.Link{
			Personal: core.SessionKey{Server: fakeServer, SessionID: "session:me"},
			Epic:     core.SessionKey{Server: fakeServer, SessionID: "session:epic"},
		}
		now := time.Now().UTC()
		if err := e.Store.PutEpicOp(store.EpicOpRecord{
			Kind:              store.EpicOpClose,
			OpID:              req.OpID,
			RequestHash:       hash,
			SessionID:         "session:epic",
			Server:            fakeServer,
			ClosedLinks:       []core.Link{grantLink},
			PersonalHandle:    me.Handle,
			PersonalSessionID: me.SessionID,
			State:             store.EpicClosing,
			CreatedAt:         now,
			UpdatedAt:         now,
		}); err != nil {
			t.Fatal(err)
		}
		// Another close already wrote a closed tombstone missing op.ClosedLinks.
		if err := e.Store.PutEpicLifecycle(store.EpicLifecycle{
			SessionID: "session:epic",
			Server:    fakeServer,
			State:     store.EpicClosed,
			ClosedAt:  &now,
			UpdatedAt: now,
		}); err != nil {
			t.Fatal(err)
		}
		for _, l := range mustLinks(t, e) {
			if _, err := e.Store.DeleteLink(l); err != nil {
				t.Fatal(err)
			}
		}

		res, err := closeEpic(e, loc, req)
		if err != nil || !res.Replayed || res.LifecycleState != store.EpicClosed {
			t.Fatalf("replayClose: %+v err=%v", res, err)
		}
		lc, ok, err := e.Store.EpicLifecycle("session:epic")
		if err != nil || !ok {
			t.Fatalf("read lifecycle: ok=%v err=%v", ok, err)
		}
		if len(lc.ClosedLinks) != 1 || !lc.ClosedLinks[0].SameGrant(grantLink) {
			t.Fatalf("replayClose did not merge op.ClosedLinks onto lifecycle.json: %+v", lc.ClosedLinks)
		}
	})

	t.Run("UnkeyedClosePreservesClosedLinksAcrossMidCloseCrash", func(t *testing.T) {
		e, _, loc := closeWorld(t)
		if err := e.Store.PutSessionPolicy(store.SessionPolicy{
			Kind:      store.PolicyEpic,
			SessionID: "session:epic",
			Server:    fakeServer,
			Delegated: true,
			CreatedAt: time.Now().UTC(),
		}); err != nil {
			t.Fatal(err)
		}

		sessDir := e.Paths.SessionDir("session:epic")
		baseNow := e.Now
		armed := true
		e.Now = func() time.Time {
			if armed {
				if links, err := e.Store.Links(); err == nil && len(links) == 0 {
					armed = false
					_ = os.Chmod(sessDir, 0o500)
				}
			}
			return baseNow()
		}
		t.Cleanup(func() { _ = os.Chmod(sessDir, 0o700) })

		if _, err := closeEpic(e, loc, CloseRequest{Session: "session:epic", Asked: "close it"}); err == nil {
			t.Fatal("expected unkeyed close to fail at advanceEpic(EpicClosed)")
		}
		e.Now = baseNow
		if err := os.Chmod(sessDir, 0o700); err != nil {
			t.Fatal(err)
		}

		// lifecycle.json MUST already persist ClosedLinks before DeleteLink emptied links.
		lcMid, ok, err := e.Store.EpicLifecycle("session:epic")
		if err != nil || !ok || len(lcMid.ClosedLinks) != 1 {
			t.Fatalf("lifecycle.json missing pre-unlink ClosedLinks after unkeyed crash: ok=%v err=%v lc=%+v", ok, err, lcMid)
		}

		// Retrying unkeyed close finishes with State=closed and ClosedLinks preserved.
		res, err := e.CloseEpicFor(context.Background(), Operator{}, CloseRequest{Session: "session:epic", Asked: "finish close"})
		if err != nil || res.LifecycleState != store.EpicClosed {
			t.Fatalf("retry unkeyed close: %+v err=%v", res, err)
		}
		lc, _, _ := e.Store.EpicLifecycle("session:epic")
		if len(lc.ClosedLinks) != 1 || lc.ClosedLinks[0].Epic.SessionID != "session:epic" {
			t.Fatalf("ClosedLinks lost on unkeyed retry: %+v", lc.ClosedLinks)
		}
	})
}

// TestPutLinkAndCloseEpicForRaceNeverLeavesLiveLinkOnClosedEpic guards both
// Env.link and linkEpic against attaching a live link to a closed or
// concurrently closing Epic.
func TestPutLinkAndCloseEpicForRaceNeverLeavesLiveLinkOnClosedEpic(t *testing.T) {
	t.Run("RefusesDirectLinkAndLinkEpicOnClosedEpic", func(t *testing.T) {
		e, term, loc := closeWorld(t)
		ctx := context.Background()
		if _, err := closeEpic(e, loc, CloseRequest{Session: "session:epic", Asked: "close it"}); err != nil {
			t.Fatal(err)
		}
		// Keep InspectSession returning the session to prove the EpicClosed lifecycle
		// guard itself blocks linking, not only Rex.ErrNotFound.
		term.mu.Lock()
		term.killed = nil
		term.mu.Unlock()
		if _, _, err := e.PreviewLink(ctx, loc, "session:epic", true); !isCode(err, fault.Conflict) {
			t.Errorf("PreviewLink on closed Epic err=%v, want fault.Conflict", err)
		}
		if _, _, err := e.Link(ctx, loc, "session:epic", true); !isCode(err, fault.Conflict) {
			t.Errorf("Env.Link on closed Epic err=%v, want fault.Conflict", err)
		}
		hub := physical(t, t.TempDir())
		o := opener{op: Operator{}, server: fakeServer, hub: core.NewHubKey(fakeServer, hub)}
		if linked, err := e.linkEpic(ctx, o, "session:epic"); !isCode(err, fault.Conflict) || linked {
			t.Errorf("non-personal linkEpic on closed Epic: linked=%v err=%v, want fault.Conflict", linked, err)
		}
		if links := mustLinks(t, e); len(links) != 0 {
			t.Fatalf("closed Epic ended up with live links: %+v", links)
		}
	})

	t.Run("ConcurrentEnvLinkAndCloseEpicForDeterministicWindow", func(t *testing.T) {
		e, term, _ := closeWorld(t)
		// Add a second personal agent (session:me2) that does not hold a link yet,
		// and have it race Env.Link("session:epic", true) against CloseEpicFor.
		put(t, e, seed{
			Handle:    "claude-02",
			Kind:      core.Claude,
			Role:      core.PersonalRole,
			BlockID:   "block:me2",
			SessionID: "session:me2",
			WindowID:  "window:me2",
			AdoptedAt: time.Now(),
		})
		term.mu.Lock()
		term.windows["block:me2"] = "window:me2"
		term.sessions["window:me2"] = "session:me2"
		term.mu.Unlock()

		// Gate InspectSession so an unlocked Env.Link pauses AFTER passing
		// InspectSession and BEFORE PutLink while CloseEpicFor finishes closing.
		inspectEntered := make(chan struct{})
		releaseInspect := make(chan struct{})
		var once sync.Once
		gated := &hookTerm{
			Terminal: term,
			afterInspect: func(session string) {
				if session == "session:epic" {
					once.Do(func() {
						close(inspectEntered)
						select {
						case <-releaseInspect:
						case <-time.After(2 * time.Second):
						}
					})
				}
			},
		}
		// The link reaches the Epic through its server's client (rexOf).
		e.Rex, e.RexOn = gated, func(string) Terminal { return gated }

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		var linkErr error
		var wg sync.WaitGroup
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _, linkErr = e.Link(ctx, Location{Block: "block:me2"}, "session:epic", true)
		}()

		<-inspectEntered
		// Start CloseEpicFor concurrently. If Env.Link holds LockEpicLifecycle,
		// CloseEpicFor blocks until Env.Link finishes PutLink and then unlinks it;
		// if Env.Link does NOT hold LockEpicLifecycle, CloseEpicFor completes first
		// and Env.Link writes a stale live link onto the closed Epic.
		closeDone := make(chan error, 1)
		go func() {
			_, err := e.CloseEpicFor(ctx, Operator{}, CloseRequest{Session: "session:epic", Asked: "close it"})
			closeDone <- err
		}()
		// Give an unlocked CloseEpicFor a window to race ahead if not serialized.
		select {
		case err := <-closeDone:
			close(releaseInspect)
			if err != nil {
				t.Fatalf("close failed: %v", err)
			}
		case <-time.After(150 * time.Millisecond):
			// CloseEpicFor is properly blocked on LockEpicLifecycle waiting for Env.Link.
			close(releaseInspect)
			if err := <-closeDone; err != nil {
				t.Fatalf("close failed: %v", err)
			}
		}
		wg.Wait()

		lc, ok, err := e.Store.EpicLifecycle("session:epic")
		if err != nil || !ok || lc.State != store.EpicClosed {
			t.Fatalf("lifecycle after race: %+v ok=%v err=%v", lc, ok, err)
		}
		if links := mustLinks(t, e); len(links) != 0 {
			t.Fatalf("PutLink/CloseEpicFor race left live link(s) on closed Epic (linkErr=%v): %+v", linkErr, links)
		}
	})

	t.Run("ConcurrentNonPersonalLinkEpicAndCloseEpicForRace", func(t *testing.T) {
		for iter := range 10 {
			e, _, _ := closeWorld(t)
			hub := physical(t, t.TempDir())
			o := opener{op: Operator{}, server: fakeServer, hub: core.NewHubKey(fakeServer, hub)}
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			var wg sync.WaitGroup
			wg.Add(2)
			var closeErr error
			go func() {
				defer wg.Done()
				_, closeErr = e.CloseEpicFor(ctx, Operator{}, CloseRequest{Session: "session:epic", Asked: "close it"})
			}()
			go func() {
				defer wg.Done()
				_, _ = e.linkEpic(ctx, o, "session:epic")
			}()
			wg.Wait()
			cancel()
			if closeErr != nil {
				t.Fatalf("iter %d: CloseEpicFor failed: %v", iter, closeErr)
			}
			lc, ok, err := e.Store.EpicLifecycle("session:epic")
			if err != nil || !ok || lc.State != store.EpicClosed {
				t.Fatalf("iter %d: lifecycle=%+v ok=%v err=%v", iter, lc, ok, err)
			}
			if links := mustLinks(t, e); len(links) != 0 {
				t.Fatalf("iter %d: live link survived on closed Epic: %+v", iter, links)
			}
		}
	})
}

type hookTerm struct {
	Terminal
	afterKill    func(session string)
	afterInspect func(session string)
}

func (h *hookTerm) KillSession(ctx context.Context, session string) error {
	err := h.Terminal.KillSession(ctx, session)
	if h.afterKill != nil {
		h.afterKill(session)
	}
	return err
}

func (h *hookTerm) InspectSession(ctx context.Context, session string) (rex.Session, error) {
	s, err := h.Terminal.InspectSession(ctx, session)
	if err == nil && h.afterInspect != nil {
		h.afterInspect(session)
	}
	return s, err
}
