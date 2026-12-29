package app

import (
	"encoding/json"
	"errors"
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
