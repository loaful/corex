package app

import (
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/fault"
	"github.com/loaful/corex/internal/store"
)

// wantMismatch fails unless err is hand_back_mismatch (exit 5 conflict)
// naming the hand-back asked for and the published one the close found.
func wantMismatch(t *testing.T, label string, err error, asked, seq int) {
	t.Helper()
	f, ok := fault.As(err)
	if !ok || f.Code != fault.Conflict || reasonOf(err) != "hand_back_mismatch" {
		t.Errorf("%s: %v, want hand_back_mismatch", label, err)
		return
	}
	if f.Details["hand_back"] != asked || f.Details["hand_back_seq"] != seq {
		t.Errorf("%s: details %+v, want hand-back %d asked for, %d there", label, f.Details, asked, seq)
	}
}

// notClosed fails when anything of a close was recorded for session:epic:
// its lifecycle closed, its fence, or (opID non-empty) its op record.
func notClosed(t *testing.T, e Env, label, opID string) {
	t.Helper()
	if lc, _, _ := e.Store.EpicLifecycle("session:epic"); lc.State == store.EpicClosed {
		t.Errorf("%s: the Epic closed", label)
	}
	if _, fenced, _ := e.Store.ClosingOf("session:epic"); fenced {
		t.Errorf("%s: the Epic was fenced", label)
	}
	if opID == "" {
		return
	}
	if _, found, _ := e.Store.EpicOp(store.EpicOpClose, opID); found {
		t.Errorf("%s: %s was recorded", label, opID)
	}
}

const aDigest = "sha256:" + "ab0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcd"

// An unpinned close hashes byte for byte as it did before pins were kept,
// so a retry of a close recorded by an older corex is the same request; a
// pinned one is another request.
func TestCloseIdentityUnpinnedHashUnchanged(t *testing.T) {
	type before struct {
		HubDir   string          `json:"hub_dir,omitempty"`
		Personal core.SessionKey `json:"personal,omitzero"`
		Session  string          `json:"session"`
		Force    bool            `json:"force,omitempty"`
	}
	for _, id := range []before{
		{Session: "session:epic"},
		{HubDir: "/hub", Session: "session:epic", Force: true},
		{Personal: core.SessionKey{Server: fakeServer, SessionID: "session:me"}, Session: "session:epic"},
	} {
		now := closeIdentity{HubDir: id.HubDir, Personal: id.Personal, Session: id.Session, Force: id.Force}
		if requestHash(now) != requestHash(id) {
			t.Errorf("%+v hashes %s, before %s", id, requestHash(now), requestHash(id))
		}
		if pinned := (closeIdentity{HubDir: id.HubDir, Personal: id.Personal, Session: id.Session, Force: id.Force, ExpectedSeq: 1, ExpectedDigest: aDigest}); requestHash(pinned) == requestHash(id) {
			t.Errorf("%+v pinned hashes as unpinned", id)
		}
	}
}

// At r1 the lead hands back again after the Hub verified the first: a
// close pinned to the first is refused, --force or not, preview or not,
// and records nothing; the same close pinned to the second closes on it.
func TestPinnedCloseRefusesAReplacementAtR1(t *testing.T) {
	e, _, lead, closer := handBackWorld(t)
	first, _, err := recordPinned(e, lead, HandBackRequest{Body: "## Review queue\n- S1\n"})
	if err != nil || first.Seq != 1 {
		t.Fatalf("the first hand-back: %+v %v", first, err)
	}
	second, _, err := recordPinned(e, lead, HandBackRequest{Body: "## Review queue\n- S1\n- S2\n"})
	if err != nil || second.Seq != 2 {
		t.Fatalf("the replacement: %+v %v", second, err)
	}
	stale := first.Seq
	for label, r := range map[string]CloseRequest{
		"forced":            {Session: "session:epic", Asked: "关掉", Force: true, OpID: "close-1", HandBack: stale},
		"not forced":        {Session: "session:epic", Asked: "关掉", OpID: "close-1", HandBack: stale},
		"previewed, forced": {Session: "session:epic", Asked: "关掉", Force: true, OpID: "close-1", HandBack: stale, DryRun: true},
		"unkeyed":           {Session: "session:epic", Asked: "关掉", Force: true, HandBack: stale},
	} {
		_, err := closeEpic(e, closer, r)
		wantMismatch(t, label, err, stale, second.Seq)
		notClosed(t, e, label, "close-1")
	}
	res, err := closeEpic(e, closer, CloseRequest{Session: "session:epic", Asked: "关掉", Force: true, OpID: "close-2", HandBack: second.Seq})
	if err != nil || res.LifecycleState != store.EpicClosed {
		t.Fatalf("the close pinned to the replacement: %+v %v", res, err)
	}
	if op, _, _ := e.Store.EpicOp(store.EpicOpClose, "close-2"); op.ExpectedSeq != second.Seq || op.ExpectedDigest != second.Digest {
		t.Errorf("its record %+v", op)
	}
}

// hand_back_unpublished holds at r1 too: a hand-back the lifecycle lists
// but that was never published closes nothing until the lead records it.
func TestCloseRefusesAnUnpublishedHandBackAtR1(t *testing.T) {
	e, _, lead, closer := handBackWorld(t)
	if _, _, err := recordPinned(e, lead, HandBackRequest{Body: "done"}); err != nil {
		t.Fatal(err)
	}
	if c, _, _ := e.Store.GrantChain("session:epic"); c.Head().Revision != 1 {
		t.Fatalf("the head is r%d", c.Head().Revision)
	}
	lc, _, _ := e.Store.EpicLifecycle("session:epic")
	lc.NoteHandBack(store.HandBack{By: "pi-01", At: e.Now().UTC(), Seq: 2, Digest: aDigest})
	if err := e.Store.PutEpicLifecycle(lc); err != nil {
		t.Fatal(err)
	}
	if err := dryClose(e, closer); reasonOf(err) != "hand_back_unpublished" {
		t.Errorf("close on an unpublished hand-back at r1: %v", err)
	}
	if _, err := closeEpic(e, closer, CloseRequest{Session: "session:epic", Asked: "关掉", Force: true}); reasonOf(err) != "hand_back_unpublished" {
		t.Errorf("the close itself: %v", err)
	}
	notClosed(t, e, "unpublished", "")
}

// A pin given while no hand-back is published is a mismatch, with a grant
// chain or without one.
func TestPinnedCloseWithNoPublishedHandBack(t *testing.T) {
	const pin = 1
	e, _, _, closer := handBackWorld(t)
	_, err := closeEpic(e, closer, CloseRequest{Session: "session:epic", Asked: "关掉", Force: true, OpID: "close-1", HandBack: pin})
	wantMismatch(t, "with a grant", err, pin, 0)
	notClosed(t, e, "with a grant", "close-1")

	e, _, closer = closeWorld(t)
	if _, ok, _ := e.Store.GrantChain("session:epic"); ok {
		t.Fatal("closeWorld keeps a grant")
	}
	_, err = closeEpic(e, closer, CloseRequest{Session: "session:epic", Asked: "关掉", Force: true, HandBack: pin})
	wantMismatch(t, "without a grant", err, pin, 0)
	notClosed(t, e, "without a grant", "")
}

// A keyed close whose run died after its op record and before its fence
// left the lock free, and the lead handed back again: the user's retry,
// previewed or not, naming a Hub the record does not list yet, checks the
// record's pin first and refuses, writing nothing of the op (not the Hub
// either); a new close pinned to the new hand-back closes.
func TestPinnedReplayRefusesANewerHandBack(t *testing.T) {
	e, _, lead, _ := handBackWorld(t)
	first, _, err := recordPinned(e, lead, HandBackRequest{Body: "done"})
	if err != nil {
		t.Fatal(err)
	}
	pin := first.Seq
	lc, _, _ := e.Store.EpicLifecycle("session:epic")
	req := CloseRequest{Session: "session:epic", Asked: "关掉", Hub: lc.Hub.Dir(), Force: true, OpID: "close-1", HandBack: pin}
	recorded := req
	recorded.pin = HandBackPin{Seq: first.Seq, Digest: first.Digest}
	hash, err := e.closeHash(closer{op: theUser}, recorded)
	if err != nil {
		t.Fatal(err)
	}
	now := e.Now().UTC()
	// What the first run left: its op record, and nothing after it.
	rec := store.EpicOpRecord{Kind: store.EpicOpClose, OpID: req.OpID, RequestHash: hash, SessionID: "session:epic", Server: fakeServer,
		ExpectedSeq: first.Seq, ExpectedDigest: first.Digest, State: store.EpicClosing, CreatedAt: now, UpdatedAt: now}
	if err := e.Store.PutEpicOp(rec); err != nil {
		t.Fatal(err)
	}
	newer, _, err := recordPinned(e, lead, HandBackRequest{Body: "done, and S2"})
	if err != nil || newer.Seq != 2 {
		t.Fatalf("the newer hand-back: %+v %v", newer, err)
	}
	dry := req
	dry.DryRun = true
	for label, r := range map[string]CloseRequest{"the retry, previewed": dry, "the retry": req} {
		_, err := e.CloseEpicFor(t.Context(), theUser, r)
		wantMismatch(t, label, err, pin, newer.Seq)
		notClosed(t, e, label, "")
	}
	if got, _, _ := e.Store.EpicOp(store.EpicOpClose, "close-1"); got.State != store.EpicClosing || !got.UpdatedAt.Equal(rec.UpdatedAt) || len(got.HubDirs) != 0 {
		t.Errorf("the refused retry rewrote its record: %+v", got)
	}
	fresh := req
	fresh.OpID, fresh.HandBack = "close-2", newer.Seq
	if res, err := e.CloseEpicFor(t.Context(), theUser, fresh); err != nil || res.LifecycleState != store.EpicClosed {
		t.Errorf("a close pinned to the newer hand-back: %+v %v", res, err)
	}
}

// A pinned keyed close whose kill failed fenced the grant: its retry under
// the same pin finishes, while a new op id with a stale pin is refused, the
// fence notwithstanding.
func TestPinnedFencedReplayFinishes(t *testing.T) {
	e, term, _, lead, closer := handBackWorldTerm(t)
	h, _, err := recordPinned(e, lead, HandBackRequest{Body: "done"})
	if err != nil {
		t.Fatal(err)
	}
	pin := h.Seq
	req := CloseRequest{Session: "session:epic", Asked: "关掉", Force: true, OpID: "close-1", HandBack: pin}
	term.killErr = errors.New("rex went away mid-kill")
	if _, err := closeEpic(e, closer, req); err == nil {
		t.Fatal("the close finished despite its kill failing")
	}
	if _, fenced, _ := e.Store.ClosingOf("session:epic"); !fenced {
		t.Fatal("the close left no fence")
	}
	const stale = 2
	_, err = closeEpic(e, closer, CloseRequest{Session: "session:epic", Asked: "关掉", Force: true, OpID: "close-2", HandBack: stale})
	wantMismatch(t, "a new op id with a stale pin, fenced", err, stale, h.Seq)
	if _, found, _ := e.Store.EpicOp(store.EpicOpClose, "close-2"); found {
		t.Error("the refused close was recorded")
	}
	term.killErr = nil
	dry := req
	dry.DryRun = true
	if res, err := closeEpic(e, closer, dry); err != nil || !res.Replayed {
		t.Errorf("the retry, previewed: %+v %v", res, err)
	}
	if res, err := closeEpic(e, closer, req); err != nil || res.LifecycleState != store.EpicClosed || !res.Replayed {
		t.Errorf("the retry: %+v %v", res, err)
	}
	if res, err := closeEpic(e, closer, req); err != nil || res.LifecycleState != store.EpicClosed || !res.Replayed {
		t.Errorf("the retry once closed: %+v %v", res, err)
	}
}

// A pinned request that finds the Epic closed is answered (changed false)
// only when the closed Epic's latest hand-back is the pinned one; otherwise
// it is refused, previewed, keyed, or not, and its op id is not recorded.
func TestPinnedCloseOfAClosedEpic(t *testing.T) {
	e, _, lead, closer := handBackWorld(t)
	first, _, err := recordPinned(e, lead, HandBackRequest{Body: "done"})
	if err != nil {
		t.Fatal(err)
	}
	latest, _, err := recordPinned(e, lead, HandBackRequest{Body: "done, and S2"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := closeEpic(e, closer, CloseRequest{Session: "session:epic", Asked: "关掉", Force: true}); err != nil {
		t.Fatalf("the unpinned close: %v", err)
	}
	stale := first.Seq
	for label, r := range map[string]CloseRequest{
		"keyed":     {Session: "session:epic", Asked: "关掉", OpID: "close-2", HandBack: stale},
		"unkeyed":   {Session: "session:epic", Asked: "关掉", HandBack: stale},
		"previewed": {Session: "session:epic", OpID: "close-2", HandBack: stale, DryRun: true},
	} {
		res, err := closeEpic(e, closer, r)
		wantMismatch(t, label, err, stale, latest.Seq)
		if res.LifecycleState != "" {
			t.Errorf("%s: answered %+v", label, res)
		}
	}
	if _, found, _ := e.Store.EpicOp(store.EpicOpClose, "close-2"); found {
		t.Error("the refused request's op id was recorded")
	}
	res, err := closeEpic(e, closer, CloseRequest{Session: "session:epic", Asked: "关掉", OpID: "close-3", HandBack: latest.Seq})
	if err != nil || res.Changed || res.LifecycleState != store.EpicClosed {
		t.Fatalf("pinned to the latest: %+v %v", res, err)
	}
	if op, _, _ := e.Store.EpicOp(store.EpicOpClose, "close-3"); op.State != store.EpicClosed || op.ExpectedSeq != latest.Seq || op.ExpectedDigest != latest.Digest {
		t.Errorf("its record %+v", op)
	}
}

// The pin is part of a keyed close's identity: its op id with another
// hand-back, or none, is another request (op_id_reused).
func TestCloseOpIDWithAnotherPinIsReused(t *testing.T) {
	e, _, lead, closer := handBackWorld(t)
	h, _, err := recordPinned(e, lead, HandBackRequest{Body: "done"})
	if err != nil {
		t.Fatal(err)
	}
	req := CloseRequest{Session: "session:epic", Asked: "关掉", Force: true, OpID: "close-1", HandBack: h.Seq}
	if _, err := closeEpic(e, closer, req); err != nil {
		t.Fatalf("the pinned close: %v", err)
	}
	for _, seq := range []int{h.Seq + 1, 0} {
		r := req
		r.HandBack = seq
		if _, err := closeEpic(e, closer, r); !isCode(err, fault.Conflict) || reasonOf(err) != "op_id_reused" {
			t.Errorf("--hand-back %d: %v", seq, err)
		}
	}
}

// The Hub closes on what epic show printed: the hand_back.seq of the view.
func TestCloseOnTheHandBackEpicShowPrints(t *testing.T) {
	e, _, lead, closer := handBackWorld(t)
	if _, _, err := recordPinned(e, lead, HandBackRequest{Body: "## Review queue\n- S1 merged\n"}); err != nil {
		t.Fatal(err)
	}
	lc, _, _ := e.Store.EpicLifecycle("session:epic")
	raw, err := e.ReadCockpitView(t.Context(), userEnv, CockpitViewRequest{Session: "session:epic", Hub: lc.Hub.Dir()})
	if err != nil {
		t.Fatal(err)
	}
	var shown struct {
		HandBack struct {
			Seq    int    `json:"seq"`
			Digest string `json:"digest"`
		} `json:"hand_back"`
	}
	if err := json.Unmarshal(raw, &shown); err != nil || shown.HandBack.Seq != 1 || !strings.HasPrefix(shown.HandBack.Digest, "sha256:") {
		t.Fatalf("epic show's hand_back %+v %v\n%s", shown.HandBack, err, raw)
	}
	res, err := closeEpic(e, closer, CloseRequest{Session: "session:epic", Asked: "关掉", Force: true, OpID: "close-1", HandBack: shown.HandBack.Seq})
	if err != nil || res.LifecycleState != store.EpicClosed {
		t.Errorf("the close on epic show's hand-back: %+v %v", res, err)
	}
}

// splitClosed is handBackWorld's Epic closed on hand-back 1, then left with
// its lifecycle's hand-back list split from the published hand-back by
// listed: the refs it lists from then on.
func splitClosed(t *testing.T, listed func(*store.EpicLifecycle)) (Env, Location, store.HandBack) {
	t.Helper()
	e, _, lead, closer := handBackWorld(t)
	h, _, err := recordPinned(e, lead, HandBackRequest{Body: "done"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := closeEpic(e, closer, CloseRequest{Session: "session:epic", Asked: "关掉", Force: true}); err != nil {
		t.Fatal(err)
	}
	lc, _, _ := e.Store.EpicLifecycle("session:epic")
	listed(&lc)
	if err := e.Store.PutEpicLifecycle(lc); err != nil {
		t.Fatal(err)
	}
	return e, closer, h
}

// A pinned request that finds the Epic closed is checked against the
// published hand-back, as its replay is: with the lifecycle listing a
// hand-back 2 that was never published, or listing none, a request pinned
// to the published 1 is answered, and so is its replay; one pinned to the
// listed-only 2 is refused and records nothing.
func TestPinnedCloseOfAClosedEpicReadsThePublishedHandBack(t *testing.T) {
	for label, listed := range map[string]func(*store.EpicLifecycle){
		"latest listed 2": func(lc *store.EpicLifecycle) {
			lc.NoteHandBack(store.HandBack{By: "pi-01", At: time.Now().UTC(), Seq: 2, Digest: aDigest})
		},
		"none listed": func(lc *store.EpicLifecycle) { lc.HandBacks = nil },
	} {
		e, closer, h := splitClosed(t, listed)
		published := h.Seq
		req := CloseRequest{Session: "session:epic", Asked: "关掉", OpID: "close-2", HandBack: published}
		for _, try := range []string{"first", "replay"} {
			if res, err := closeEpic(e, closer, req); err != nil || res.Changed || res.LifecycleState != store.EpicClosed {
				t.Errorf("%s, %s request pinned to the published hand-back: %+v %v", label, try, res, err)
			}
		}
		if label == "latest listed 2" {
			const listedOnly = 2
			_, err := closeEpic(e, closer, CloseRequest{Session: "session:epic", Asked: "关掉", OpID: "close-3", HandBack: listedOnly})
			wantMismatch(t, label+", pinned to the listed-only hand-back", err, listedOnly, h.Seq)
			if _, found, _ := e.Store.EpicOp(store.EpicOpClose, "close-3"); found {
				t.Errorf("%s: the refused request was recorded", label)
			}
		}
	}
}

// With no grant chain, a pinned close is still refused while the
// lifecycle lists a hand-back newer than the published one
// (hand_back_unpublished); an unpinned close goes on as before.
func TestPinnedCloseRefusesAnUnpublishedHandBackWithNoGrant(t *testing.T) {
	e, _, closer := closeWorld(t)
	if _, ok, _ := e.Store.GrantChain("session:epic"); ok {
		t.Fatal("closeWorld keeps a grant")
	}
	h := store.HandBack{By: "pi-01", At: e.Now().UTC(), Body: "done", Seq: 1, Digest: store.HandBackDigest("done")}
	if err := e.Store.PutHandBack("session:epic", h); err != nil {
		t.Fatal(err)
	}
	lc := store.EpicLifecycle{SessionID: "session:epic", Server: fakeServer, State: store.EpicOpened}
	lc.NoteHandBack(h)
	lc.NoteHandBack(store.HandBack{By: "pi-01", At: e.Now().UTC(), Seq: 2, Digest: aDigest})
	if err := e.Store.PutEpicLifecycle(lc); err != nil {
		t.Fatal(err)
	}
	pinned := CloseRequest{Session: "session:epic", Asked: "关掉", Force: true, OpID: "close-1", HandBack: h.Seq}
	dry := pinned
	dry.DryRun = true
	for label, r := range map[string]CloseRequest{"previewed": dry, "closed": pinned} {
		if _, err := closeEpic(e, closer, r); reasonOf(err) != "hand_back_unpublished" {
			t.Errorf("a pinned close, %s: %v", label, err)
		}
		notClosed(t, e, label, "close-1")
	}
	if err := dryClose(e, closer); err != nil {
		t.Errorf("an unpinned close with no grant: %v", err)
	}
}

// A pinned close persists closed_hand_back_seq and closed_hand_back_digest on
// EpicLifecycle and EpicState and projects them on ReadCockpitView
// (--include-closed), whether keyed or unkeyed; an unpinned keyed close (or
// forced close without --hand-back) leaves both zero and omitted even when
// close_op_id and hand_backs are present, and a later pinned closedAlready
// call does not retroactively stamp a pin onto an unpinned close tombstone.
func TestClosePinPersistedAndProjectedOnClosedReads(t *testing.T) {
	readClosedLifecycle := func(t *testing.T, e Env, hub, session string) map[string]any {
		t.Helper()
		raw, err := e.ReadCockpitView(t.Context(), userEnv, CockpitViewRequest{Hub: hub, IncludeClosed: true})
		if err != nil {
			t.Fatalf("ReadCockpitView(IncludeClosed): %v", err)
		}
		var doc struct {
			Epics []struct {
				SessionID string         `json:"session_id"`
				Lifecycle map[string]any `json:"lifecycle"`
			} `json:"epics"`
		}
		if err := json.Unmarshal(raw, &doc); err != nil {
			t.Fatalf("decode cockpit view: %v\n%s", err, raw)
		}
		for _, ep := range doc.Epics {
			if ep.SessionID == session {
				return ep.Lifecycle
			}
		}
		t.Fatalf("closed session %s missing from ReadCockpitView(IncludeClosed):\n%s", session, raw)
		return nil
	}

	t.Run("pinned keyed close persists and projects pin", func(t *testing.T) {
		e, _, lead, closer := handBackWorld(t)
		hb, _, err := recordPinned(e, lead, HandBackRequest{Body: "## Review queue\n- S1 merged\n"})
		if err != nil || hb.Seq != 1 {
			t.Fatalf("hand-back: %+v %v", hb, err)
		}
		lcBefore, _, _ := e.Store.EpicLifecycle("session:epic")
		hub := lcBefore.Hub.Dir()

		res, err := closeEpic(e, closer, CloseRequest{Session: "session:epic", Asked: "close it", Force: true, OpID: "op-pinned", HandBack: hb.Seq})
		if err != nil || res.LifecycleState != store.EpicClosed {
			t.Fatalf("pinned close: %+v %v", res, err)
		}
		lc, ok, err := e.Store.EpicLifecycle("session:epic")
		if err != nil || !ok || lc.ClosedHandBackSeq != hb.Seq || lc.ClosedHandBackDigest != hb.Digest || lc.CloseOpID != "op-pinned" {
			t.Fatalf("lifecycle after pinned close: %+v %v %v", lc, ok, err)
		}
		st, ok, err := e.Store.EpicStateOf("session:epic")
		if err != nil || !ok || st.Lifecycle == nil || st.Lifecycle.ClosedHandBackSeq != hb.Seq || st.Lifecycle.ClosedHandBackDigest != hb.Digest {
			t.Fatalf("state after pinned close: %+v %v %v", st.Lifecycle, ok, err)
		}
		shown := readClosedLifecycle(t, e, hub, "session:epic")
		if shown["state"] != store.EpicClosed || shown["close_op_id"] != "op-pinned" ||
			shown["closed_hand_back_seq"] != float64(hb.Seq) || shown["closed_hand_back_digest"] != hb.Digest {
			t.Fatalf("projected pinned closed lifecycle: %+v", shown)
		}
	})

	t.Run("pinned unkeyed close persists and projects pin", func(t *testing.T) {
		e, _, lead, closer := handBackWorld(t)
		hb, _, err := recordPinned(e, lead, HandBackRequest{Body: "## Review queue\n- S1 merged\n"})
		if err != nil {
			t.Fatal(err)
		}
		lcBefore, _, _ := e.Store.EpicLifecycle("session:epic")
		hub := lcBefore.Hub.Dir()

		res, err := closeEpic(e, closer, CloseRequest{Session: "session:epic", Asked: "close it", Force: true, HandBack: hb.Seq})
		if err != nil || res.LifecycleState != store.EpicClosed {
			t.Fatalf("unkeyed pinned close: %+v %v", res, err)
		}
		shown := readClosedLifecycle(t, e, hub, "session:epic")
		if shown["closed_hand_back_seq"] != float64(hb.Seq) || shown["closed_hand_back_digest"] != hb.Digest {
			t.Fatalf("projected unkeyed pinned closed lifecycle: %+v", shown)
		}
		if _, hasOp := shown["close_op_id"]; hasOp {
			t.Errorf("unkeyed pinned close unexpectedly set close_op_id: %+v", shown)
		}
	})

	t.Run("unpinned keyed close omits pin and closedAlready does not fabricate one", func(t *testing.T) {
		e, _, lead, closer := handBackWorld(t)
		hb, _, err := recordPinned(e, lead, HandBackRequest{Body: "## Review queue\n- S1 merged\n"})
		if err != nil {
			t.Fatal(err)
		}
		lcBefore, _, _ := e.Store.EpicLifecycle("session:epic")
		hub := lcBefore.Hub.Dir()

		res, err := closeEpic(e, closer, CloseRequest{Session: "session:epic", Asked: "close it", Force: true, OpID: "op-unpinned"})
		if err != nil || res.LifecycleState != store.EpicClosed {
			t.Fatalf("unpinned keyed close: %+v %v", res, err)
		}
		lc, ok, err := e.Store.EpicLifecycle("session:epic")
		if err != nil || !ok || lc.CloseOpID != "op-unpinned" || len(lc.HandBacks) != 1 || lc.ClosedHandBackSeq != 0 || lc.ClosedHandBackDigest != "" {
			t.Fatalf("lifecycle after unpinned keyed close: %+v %v %v", lc, ok, err)
		}
		shown := readClosedLifecycle(t, e, hub, "session:epic")
		if shown["close_op_id"] != "op-unpinned" {
			t.Fatalf("expected close_op_id on unpinned keyed close: %+v", shown)
		}
		if _, has := shown["closed_hand_back_seq"]; has {
			t.Errorf("unpinned keyed close leaked closed_hand_back_seq: %+v", shown)
		}
		if _, has := shown["closed_hand_back_digest"]; has {
			t.Errorf("unpinned keyed close leaked closed_hand_back_digest: %+v", shown)
		}

		// A later pinned idempotent request hits closedAlready (Changed=false)
		// and must not retroactively stamp a close pin onto the unpinned tombstone.
		again, err := closeEpic(e, closer, CloseRequest{Session: "session:epic", Asked: "close it", OpID: "op-late-pin", HandBack: hb.Seq})
		if err != nil || again.Changed || again.LifecycleState != store.EpicClosed {
			t.Fatalf("late pinned closedAlready: %+v %v", again, err)
		}
		shownAfter := readClosedLifecycle(t, e, hub, "session:epic")
		if _, has := shownAfter["closed_hand_back_seq"]; has {
			t.Errorf("closedAlready fabricated closed_hand_back_seq: %+v", shownAfter)
		}
		if _, has := shownAfter["closed_hand_back_digest"]; has {
			t.Errorf("closedAlready fabricated closed_hand_back_digest: %+v", shownAfter)
		}
	})

	t.Run("forced unpinned close omits pin", func(t *testing.T) {
		e, _, lead, closer := handBackWorld(t)
		if _, _, err := recordPinned(e, lead, HandBackRequest{Body: "## Review queue\n- S1 merged\n"}); err != nil {
			t.Fatal(err)
		}
		lcBefore, _, _ := e.Store.EpicLifecycle("session:epic")
		hub := lcBefore.Hub.Dir()

		res, err := closeEpic(e, closer, CloseRequest{Session: "session:epic", Asked: "force close", Force: true})
		if err != nil || res.LifecycleState != store.EpicClosed {
			t.Fatalf("forced unpinned close: %+v %v", res, err)
		}
		shown := readClosedLifecycle(t, e, hub, "session:epic")
		if _, has := shown["closed_hand_back_seq"]; has {
			t.Errorf("forced unpinned close leaked closed_hand_back_seq: %+v", shown)
		}
		if _, has := shown["closed_hand_back_digest"]; has {
			t.Errorf("forced unpinned close leaked closed_hand_back_digest: %+v", shown)
		}
	})
}

// Crash-recovery replay of a pinned close preserves closed_hand_back_seq and
// closed_hand_back_digest across every crash boundary: before kill, mid-unlink,
// and after lifecycle tombstone persistence but before EpicState projection.
func TestPinnedCloseCrashRecoveryPreservesClosePin(t *testing.T) {
	readClosed := func(t *testing.T, e Env, hub string) map[string]any {
		t.Helper()
		raw, err := e.ReadCockpitView(t.Context(), userEnv, CockpitViewRequest{Hub: hub, IncludeClosed: true})
		if err != nil {
			t.Fatalf("ReadCockpitView: %v", err)
		}
		var doc struct {
			Epics []struct {
				SessionID string         `json:"session_id"`
				Lifecycle map[string]any `json:"lifecycle"`
			} `json:"epics"`
		}
		if err := json.Unmarshal(raw, &doc); err != nil {
			t.Fatalf("decode cockpit view: %v\n%s", err, raw)
		}
		for _, ep := range doc.Epics {
			if ep.SessionID == "session:epic" {
				return ep.Lifecycle
			}
		}
		t.Fatalf("session:epic missing from closed list:\n%s", raw)
		return nil
	}

	t.Run("replay after mid-kill failure", func(t *testing.T) {
		e, term, _, lead, closer := handBackWorldTerm(t)
		hb, _, err := recordPinned(e, lead, HandBackRequest{Body: "done"})
		if err != nil {
			t.Fatal(err)
		}
		lcBefore, _, _ := e.Store.EpicLifecycle("session:epic")
		hub := lcBefore.Hub.Dir()

		req := CloseRequest{Session: "session:epic", Asked: "close it", Force: true, OpID: "close-replay-kill", HandBack: hb.Seq}
		term.killErr = errors.New("rex unreachable during kill")
		if _, err := closeEpic(e, closer, req); err == nil {
			t.Fatal("expected first close to fail during KillSession")
		}
		// Still not closed yet, so lifecycle carries no close pin.
		if lc, _, _ := e.Store.EpicLifecycle("session:epic"); lc.State == store.EpicClosed || lc.ClosedHandBackSeq != 0 || lc.ClosedHandBackDigest != "" {
			t.Fatalf("partial close mutated closed pin prematurely: %+v", lc)
		}

		term.killErr = nil
		res, err := closeEpic(e, closer, req)
		if err != nil || !res.Replayed || res.LifecycleState != store.EpicClosed {
			t.Fatalf("replay close after kill error: %+v %v", res, err)
		}
		shown := readClosed(t, e, hub)
		if shown["closed_hand_back_seq"] != float64(hb.Seq) || shown["closed_hand_back_digest"] != hb.Digest {
			t.Fatalf("replayed pinned close lost pin: %+v", shown)
		}
	})

	t.Run("replay after crash between lifecycle tombstone and EpicState projection", func(t *testing.T) {
		e, _, lead, closer := handBackWorld(t)
		hb, _, err := recordPinned(e, lead, HandBackRequest{Body: "done"})
		if err != nil {
			t.Fatal(err)
		}
		lcBefore, _, _ := e.Store.EpicLifecycle("session:epic")
		hub := lcBefore.Hub.Dir()

		// Ensure state.json exists pre-close so we prove stale state.json cannot hide the close pin.
		if err := e.projectLifecycle(t.Context(), "session:epic", e.Now().UTC()); err != nil {
			t.Fatal(err)
		}
		statePath := e.Paths.StatePath("session:epic")
		if err := os.Chmod(statePath, 0); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(statePath, 0o600) })

		req := CloseRequest{Session: "session:epic", Asked: "close it", Force: true, OpID: "close-replay-state", HandBack: hb.Seq}
		if _, err := closeEpic(e, closer, req); err == nil {
			t.Fatal("expected close to fail while state.json is unwritable")
		}
		if err := os.Chmod(statePath, 0o600); err != nil {
			t.Fatal(err)
		}
		// lifecycle.json already holds the closed tombstone with pin, while state.json is still pre-close.
		if lc, ok, err := e.Store.EpicLifecycle("session:epic"); err != nil || !ok || lc.State != store.EpicClosed || lc.ClosedHandBackSeq != hb.Seq || lc.ClosedHandBackDigest != hb.Digest {
			t.Fatalf("tombstone after projection failure: %+v %v %v", lc, ok, err)
		}
		if st, ok, err := e.Store.EpicStateOf("session:epic"); err != nil || !ok || st.Lifecycle == nil || st.Lifecycle.State == store.EpicClosed {
			t.Fatalf("expected pre-close state.json before retry: %+v %v %v", st.Lifecycle, ok, err)
		}
		// Even before retry heals state.json, epic list --include-closed must project the authoritative closed tombstone pin.
		preRetry := readClosed(t, e, hub)
		if preRetry["state"] != store.EpicClosed || preRetry["closed_hand_back_seq"] != float64(hb.Seq) || preRetry["closed_hand_back_digest"] != hb.Digest {
			t.Fatalf("pre-retry closed read missed authoritative tombstone pin: %+v", preRetry)
		}

		res, err := closeEpic(e, closer, req)
		if err != nil || !res.Replayed || res.LifecycleState != store.EpicClosed {
			t.Fatalf("replay close after state failure: %+v %v", res, err)
		}
		stAfter, ok, err := e.Store.EpicStateOf("session:epic")
		if err != nil || !ok || stAfter.Lifecycle == nil || stAfter.Lifecycle.State != store.EpicClosed ||
			stAfter.Lifecycle.ClosedHandBackSeq != hb.Seq || stAfter.Lifecycle.ClosedHandBackDigest != hb.Digest {
			t.Fatalf("state.json after replay: %+v %v %v", stAfter.Lifecycle, ok, err)
		}
		postRetry := readClosed(t, e, hub)
		if postRetry["closed_hand_back_seq"] != float64(hb.Seq) || postRetry["closed_hand_back_digest"] != hb.Digest {
			t.Fatalf("post-retry closed read lost pin: %+v", postRetry)
		}
	})
}

// Multi-Hub close immutability: when Hub A closes an Epic while Hub B still
// holds a surviving link, Hub B's closed read sees Hub A's close pin (or
// absence of one), and Hub B later unlinking via close neither erases a pinned
// close nor fabricates a pin onto an unpinned close.
func TestMultiHubClosePinImmutability(t *testing.T) {
	setup := func(t *testing.T) (Env, Location, Location, string, string, store.HandBack) {
		t.Helper()
		e, _, lead, closerA := handBackWorld(t)
		hb, _, err := recordPinned(e, lead, HandBackRequest{Body: "done"})
		if err != nil {
			t.Fatal(err)
		}
		lc, _, _ := e.Store.EpicLifecycle("session:epic")
		hubA := lc.Hub.Dir()
		hubB := physical(t, t.TempDir())
		hubBKey := core.NewHubKey(fakeServer, hubB)
		putHub(t, e, "session:hub-b", hubBKey)
		add(t, e, seed{Handle: "claude-09", Kind: core.Claude, Role: core.PersonalRole, Server: fakeServer, BlockID: "block:pb", SessionID: "session:hub-b", WindowID: "window:hb", Cwd: hubB, AgentPID: fakePID + 9002})
		if err := e.Store.PutLink(core.Link{
			Hub:               hubBKey,
			Personal:          core.SessionKey{Server: fakeServer, SessionID: "session:hub-b"},
			PreferredPersonal: "claude-09",
			Epic:              core.SessionKey{Server: fakeServer, SessionID: "session:epic"},
			CreatedBy:         "claude-09",
			CreatedAt:         e.Now().UTC(),
		}); err != nil {
			t.Fatal(err)
		}
		return e, closerA, Location{Block: "block:pb"}, hubA, hubB, hb
	}

	readClosedFor := func(t *testing.T, e Env, hub string) map[string]any {
		t.Helper()
		raw, err := e.ReadCockpitView(t.Context(), userEnv, CockpitViewRequest{Hub: hub, IncludeClosed: true})
		if err != nil {
			t.Fatalf("ReadCockpitView(%s): %v", hub, err)
		}
		var doc struct {
			Epics []struct {
				SessionID string         `json:"session_id"`
				Lifecycle map[string]any `json:"lifecycle"`
			} `json:"epics"`
		}
		if err := json.Unmarshal(raw, &doc); err != nil {
			t.Fatalf("decode: %v\n%s", err, raw)
		}
		for _, ep := range doc.Epics {
			if ep.SessionID == "session:epic" {
				return ep.Lifecycle
			}
		}
		t.Fatalf("session:epic missing for hub %s:\n%s", hub, raw)
		return nil
	}

	t.Run("pinned close survives second hub unpinned unlink", func(t *testing.T) {
		e, closerA, closerB, _, hubB, hb := setup(t)
		if _, err := closeEpic(e, closerA, CloseRequest{Session: "session:epic", Asked: "close it", Force: true, OpID: "op-a", HandBack: hb.Seq}); err != nil {
			t.Fatalf("hub A pinned close: %v", err)
		}
		// Hub B sees the pinned close via its surviving link under --include-closed
		// and on `epic show` (SessionView.Lifecycle).
		viaLink := readClosedFor(t, e, hubB)
		if viaLink["closed_hand_back_seq"] != float64(hb.Seq) || viaLink["closed_hand_back_digest"] != hb.Digest {
			t.Fatalf("hub B surviving-link read: %+v", viaLink)
		}
		showRaw, err := e.ReadCockpitView(t.Context(), userEnv, CockpitViewRequest{Hub: hubB, Session: "session:epic"})
		if err != nil {
			t.Fatalf("hub B epic show on closed surviving link: %v", err)
		}
		var showDoc struct {
			Lifecycle map[string]any `json:"lifecycle"`
		}
		if err := json.Unmarshal(showRaw, &showDoc); err != nil || showDoc.Lifecycle["closed_hand_back_seq"] != float64(hb.Seq) || showDoc.Lifecycle["closed_hand_back_digest"] != hb.Digest {
			t.Fatalf("hub B epic show lifecycle = %+v (%v)", showDoc.Lifecycle, err)
		}
		// Hub B unlinks with an unpinned close; Hub A's pin must remain intact.
		if _, err := closeEpic(e, closerB, CloseRequest{Session: "session:epic", Asked: "close it", Force: true}); err != nil {
			t.Fatalf("hub B unpinned close: %v", err)
		}
		afterUnlink := readClosedFor(t, e, hubB)
		if afterUnlink["closed_hand_back_seq"] != float64(hb.Seq) || afterUnlink["closed_hand_back_digest"] != hb.Digest {
			t.Fatalf("hub B unpinned close erased hub A pin: %+v", afterUnlink)
		}
	})

	t.Run("unpinned close stays unpinned after second hub pinned unlink", func(t *testing.T) {
		e, closerA, closerB, _, hubB, hb := setup(t)
		if _, err := closeEpic(e, closerA, CloseRequest{Session: "session:epic", Asked: "close it", Force: true, OpID: "op-a"}); err != nil {
			t.Fatalf("hub A unpinned close: %v", err)
		}
		if _, err := closeEpic(e, closerB, CloseRequest{Session: "session:epic", Asked: "close it", Force: true, HandBack: hb.Seq}); err != nil {
			t.Fatalf("hub B pinned close: %v", err)
		}
		afterUnlink := readClosedFor(t, e, hubB)
		if _, has := afterUnlink["closed_hand_back_seq"]; has {
			t.Errorf("hub B late pinned close fabricated closed_hand_back_seq: %+v", afterUnlink)
		}
		if _, has := afterUnlink["closed_hand_back_digest"]; has {
			t.Errorf("hub B late pinned close fabricated closed_hand_back_digest: %+v", afterUnlink)
		}
	})

	t.Run("surviving link after projection failure still surfaces closed pin on list and show", func(t *testing.T) {
		e, closerA, _, _, hubB, hb := setup(t)
		// Seed committed pre-close state.json and a stored view.json so we prove
		// both cockpitSession (without view.json) and withStored (with view.json)
		// as well as default and --include-closed epic list resolve the closed tombstone.
		if err := e.projectLifecycle(t.Context(), "session:epic", e.Now().UTC()); err != nil {
			t.Fatal(err)
		}
		stPre, ok, err := e.Store.EpicStateOf("session:epic")
		if err != nil || !ok || stPre.Lifecycle == nil || stPre.Lifecycle.State != store.EpicHandBack {
			t.Fatalf("pre-close state: %+v %v %v", stPre.Lifecycle, ok, err)
		}
		statePath := e.Paths.StatePath("session:epic")
		if err := os.Chmod(statePath, 0); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(statePath, 0o600) })

		req := CloseRequest{Session: "session:epic", Asked: "close it", Force: true, OpID: "op-a-proj-fail", HandBack: hb.Seq}
		if _, err := closeEpic(e, closerA, req); err == nil {
			t.Fatal("expected close to fail while state.json is unwritable")
		}
		if err := os.Chmod(statePath, 0o600); err != nil {
			t.Fatal(err)
		}

		// Hub B default live list must exclude the closed Epic even while state.json lags.
		liveRaw, err := e.ReadCockpitView(t.Context(), userEnv, CockpitViewRequest{Hub: hubB})
		if err != nil {
			t.Fatalf("hub B default list: %v", err)
		}
		var liveDoc struct {
			Epics []CockpitEpic `json:"epics"`
		}
		if err := json.Unmarshal(liveRaw, &liveDoc); err != nil {
			t.Fatalf("decode hub B default list: %v", err)
		}
		if len(liveDoc.Epics) != 0 {
			t.Fatalf("hub B default list leaked closed Epic while state.json lagged: %+v", liveDoc.Epics)
		}

		// Hub B --include-closed must return state=closed with the pin and no hand_back obligation.
		incRaw, err := e.ReadCockpitView(t.Context(), userEnv, CockpitViewRequest{Hub: hubB, IncludeClosed: true})
		if err != nil {
			t.Fatalf("hub B include-closed list: %v", err)
		}
		var incDoc struct {
			Epics []struct {
				SessionID  string         `json:"session_id"`
				Obligation string         `json:"obligation"`
				Lifecycle  map[string]any `json:"lifecycle"`
			} `json:"epics"`
		}
		if err := json.Unmarshal(incRaw, &incDoc); err != nil || len(incDoc.Epics) != 1 {
			t.Fatalf("hub B include-closed list: %s (%v)", incRaw, err)
		}
		if ep := incDoc.Epics[0]; ep.Obligation != "" || ep.Lifecycle["state"] != store.EpicClosed ||
			ep.Lifecycle["closed_hand_back_seq"] != float64(hb.Seq) || ep.Lifecycle["closed_hand_back_digest"] != hb.Digest {
			t.Fatalf("hub B include-closed entry = %+v", ep)
		}

		checkShow := func(label string) {
			t.Helper()
			showRaw, err := e.ReadCockpitView(t.Context(), userEnv, CockpitViewRequest{Hub: hubB, Session: "session:epic"})
			if err != nil {
				t.Fatalf("%s: %v", label, err)
			}
			var showDoc struct {
				Lifecycle map[string]any `json:"lifecycle"`
			}
			if err := json.Unmarshal(showRaw, &showDoc); err != nil || showDoc.Lifecycle["state"] != store.EpicClosed ||
				showDoc.Lifecycle["closed_hand_back_seq"] != float64(hb.Seq) || showDoc.Lifecycle["closed_hand_back_digest"] != hb.Digest {
				t.Fatalf("%s lifecycle = %+v (%v)", label, showDoc.Lifecycle, err)
			}
		}
		// Without view.json (cockpitSession path).
		checkShow("hub B show without view.json")
		// With view.json (withStored path).
		if err := e.Store.PutView("session:epic", SessionView{
			Schema:  ViewSchema,
			Session: ViewSession{Server: fakeServer, SessionID: "session:epic", Epic: "epic"},
		}); err != nil {
			t.Fatal(err)
		}
		checkShow("hub B show with view.json")

		// Revisioned `epic state` keeps its committed pre-close state_seq snapshot until
		// replay commits the close transition atomically via projectLifecycle.
		preState, err := e.EpicStateOf("session:epic")
		if err != nil {
			t.Fatalf("EpicStateOf pre-replay: %v", err)
		}
		if preState.StateSeq != stPre.StateSeq || preState.Lifecycle == nil || preState.Lifecycle.State != store.EpicHandBack ||
			preState.Lifecycle.ClosedHandBackSeq != 0 || preState.Lifecycle.ClosedHandBackDigest != "" {
			t.Fatalf("EpicStateOf pre-replay mutated committed snapshot: %+v", preState)
		}
		if _, err := closeEpic(e, closerA, req); err != nil {
			t.Fatalf("replay close: %v", err)
		}
		postState, err := e.EpicStateOf("session:epic")
		if err != nil {
			t.Fatalf("EpicStateOf post-replay: %v", err)
		}
		if postState.StateSeq <= stPre.StateSeq || postState.Lifecycle == nil || postState.Lifecycle.State != store.EpicClosed ||
			postState.Lifecycle.ClosedHandBackSeq != hb.Seq || postState.Lifecycle.ClosedHandBackDigest != hb.Digest {
			t.Fatalf("EpicStateOf post-replay = %+v", postState)
		}
	})
}
