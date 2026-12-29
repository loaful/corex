package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/fault"
	"github.com/loaful/corex/internal/store"
)

// Once an amendment is approved, every reader of the Epic's grant names
// its head: epic grant, the lead's start notice and its receipt, epic show
// (the session view), and epic list (the cockpit).
func TestGrantReadersNameTheHead(t *testing.T) {
	e, _, goal := amendWorld(t)
	v2 := strings.NewReplacer("SCOPE: propose", "SCOPE: land", "title: v1", "title: v2\nsupersedes: [goal.md]").Replace(amendContract)
	p := proposeOK(t, e, userEnv, AmendRequest{Goal: []byte(v2), Asked: "merge it yourself", OpID: "op-1",
		Releases: []string{"Reserved: merging to main=repo x PR 3 base main head abc123"}})
	lead := recordNamed(t, e, "agy-05")
	if g1, ok := e.leadGrant(lead); !ok || !strings.Contains(grantLines(g1), "Goal: "+goal) || !strings.Contains(grantLines(g1), "Grant: "+e.Paths.GrantPath("session:e")) {
		t.Fatalf("the start notice at r1: ok=%v %s", ok, grantLines(g1))
	}
	if _, err := approve(e, userEnv, p, ""); err != nil {
		t.Fatal(err)
	}
	md, snap := e.Paths.RevisionMarkdownPath("session:e", 2), e.Paths.RevisionGoalPath("session:e", 2)

	if g := grantOf(t, e, "session:e"); g.Revision != 2 || g.GrantPath != md || *g.Contract != snap {
		t.Errorf("epic grant: %+v", g)
	}
	g, ok := e.leadGrant(lead)
	if !ok {
		t.Fatal("the lead has no grant")
	}
	n := grantLines(g)
	if !strings.Contains(n, "Goal: "+snap) || !strings.Contains(n, "Grant: "+md+" (revision r2") || strings.Contains(n, goal) {
		t.Errorf("the start notice: %s", n)
	}
	r := grantReceipt(g)
	if !r.Complete() || !strings.Contains(r.Render(), "revision r2") || !strings.Contains(r.Render(), "> merge it yourself") || !strings.Contains(r.Render(), "- contract_path: "+snap) ||
		!strings.Contains(r.Render(), "- releases:\n> Reserved: merging to main = repo x PR 3 base main head abc123\n") {
		t.Errorf("the receipt:\n%s", r.Render())
	}
	// Withheld (no room in the start notice), it carries neither the words
	// nor the releases, and sends the lead to epic grant.
	if w := r.Withheld(); w.Complete() || strings.Contains(w.Render(), "abc123") || !strings.Contains(w.Render(), "next_action: corex epic grant") {
		t.Errorf("the withheld receipt:\n%s", w.Render())
	}

	raw, err := e.ReadCockpitView(context.Background(), userEnv, CockpitViewRequest{Session: "session:e"})
	if err != nil {
		t.Fatal(err)
	}
	var v SessionView
	if err := json.Unmarshal(raw, &v); err != nil || v.GoalPath != snap || v.GrantPath != md || v.GrantRevision != 2 {
		t.Errorf("epic show: %+v %v", v, err)
	}
	raw, err = e.ReadCockpitView(context.Background(), userEnv, CockpitViewRequest{})
	if err != nil {
		t.Fatal(err)
	}
	var c CockpitView
	if err := json.Unmarshal(raw, &c); err != nil {
		t.Fatal(err)
	}
	i := slices.IndexFunc(c.Epics, func(x CockpitEpic) bool { return x.SessionID == "session:e" })
	if i < 0 || c.Epics[i].GoalPath != snap || c.Epics[i].GrantRevision != 2 {
		t.Errorf("epic list: %+v", c.Epics)
	}
	if goalPath, grantPath := e.grantPaths("session:e"); goalPath != snap || grantPath != md {
		t.Errorf("grantPaths: %s %s", goalPath, grantPath)
	}

	// A chain that does not verify leaves the receipt incomplete.
	if err := chmodWrite(e.Paths.GrantPath("session:e"), "run the cache goal", "run every goal"); err != nil {
		t.Fatal(err)
	}
	g, _ = e.leadGrant(lead)
	if r := grantReceipt(g); r.Complete() || !strings.Contains(r.Render(), "revision chain does not verify") {
		t.Errorf("the receipt over a broken chain:\n%s", r.Render())
	}
}

// handBackWorld is closeWorld with a notarized grant on session:epic, its
// Hub linked so the personal agent in block:me proposes and approves
// amendments, and the lead in block:o.
func handBackWorld(t *testing.T) (e Env, personal func(string) string, lead Location, closer Location) {
	t.Helper()
	e, _, personal, lead, closer = handBackWorldTerm(t)
	return e, personal, lead, closer
}

func handBackWorldTerm(t *testing.T) (e Env, term *fakeTerm, personal func(string) string, lead Location, closer Location) {
	t.Helper()
	e, term, loc := closeWorld(t)
	e.Ancestors = func() ([]proc, error) { return []proc{{PID: fakePID + 9001}}, nil }
	hub := physical(t, t.TempDir())
	key := core.NewHubKey(fakeServer, hub)
	putHub(t, e, "session:me", key)
	if err := e.Store.PutLink(core.Link{Hub: key, Personal: core.SessionKey{Server: fakeServer, SessionID: "session:me"}, PreferredPersonal: "claude-01",
		Epic: core.SessionKey{Server: fakeServer, SessionID: "session:epic"}}); err != nil {
		t.Fatal(err)
	}
	if err := e.Store.PutEpicLifecycle(store.EpicLifecycle{SessionID: "session:epic", Server: fakeServer, Hub: key, State: store.EpicOpened}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.Store.PutGrant(store.Grant{Asked: "go", RelayedBy: "claude-01", RelayedAt: e.Now(), SessionID: "session:epic"}); err != nil {
		t.Fatal(err)
	}
	return e, term, paneEnv("block:me"), Location{Block: "block:o"}, loc
}

func recordPinned(e Env, lead Location, r HandBackRequest) (store.HandBack, bool, error) {
	return e.RecordHandBackWith(context.Background(), lead, r)
}

func dryClose(e Env, loc Location) error {
	_, err := closeEpic(e, loc, CloseRequest{Session: "session:epic", Asked: "关掉", Force: true, DryRun: true})
	return err
}

func headSHA(t *testing.T, e Env, k int) string {
	t.Helper()
	c, _, err := e.Store.GrantChain("session:epic")
	if err != nil || len(c.Links) < k {
		t.Fatalf("chain %+v %v", c, err)
	}
	return c.Links[k-1].SHA256
}

// The hand-back pin (spec 2.5, 2.7): an undeclared hand-back counts as r1,
// so close takes it while the head is r1 and refuses it at r2. Once r2
// commits, a hand-back declared under r1 or undeclared is refused at
// hand-back itself (stale_grant), recorded nowhere and kept in no Hub inbox,
// with the head's revision and digest to act on; a declaration that matches
// no revision is refused alike. The same report declared under r2 is a new
// hand-back, which close takes. Closing voids the amendments still pending.
func TestCloseRefusesAHandBackBelowTheHead(t *testing.T) {
	e, personal, lead, closer := handBackWorld(t)
	const report = "## Review queue\n- S1 merged\n"
	h, _, err := recordPinned(e, lead, HandBackRequest{Body: report})
	if err != nil || h.Seq != 1 || h.GrantRevision != 0 || h.DeclaredRevision() != 1 {
		t.Fatalf("undeclared hand-back: %+v %v", h, err)
	}
	if err := dryClose(e, closer); err != nil {
		t.Fatalf("close on an undeclared hand-back at r1: %v", err)
	}

	p, err := asPane(e, "block:me").ProposeAmendment(context.Background(), personal, AmendRequest{Session: "session:epic", Asked: "also cover logout", OpID: "am-op-1"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := asPane(e, "block:me").ApproveAmendment(context.Background(), personal, ApproveRequest{AmID: p.AmID, ExpectedSHA256: p.ProposalSHA256, Asked: "批准"}); err != nil {
		t.Fatal(err)
	}
	err = dryClose(e, closer)
	if reasonOf(err) != "stale_hand_back" {
		t.Fatalf("close on an undeclared hand-back at r2: %v", err)
	}
	if f, _ := fault.As(err); f.Details["head_revision"] != 2 || f.Details["hand_back_revision"] != 1 {
		t.Errorf("details %+v", f.Details)
	}

	r2 := headSHA(t, e, 2)
	stale := func(declared int) func(error) bool {
		return func(err error) bool {
			f, ok := fault.As(err)
			return ok && f.Code == fault.Conflict && reasonOf(err) == "stale_grant" && f.Details["head_revision"] == 2 &&
				f.Details["head_grant_sha256"] == r2 && f.Details["declared_revision"] == declared &&
				strings.Contains(f.NextAction, "--grant-revision 2 ")
		}
	}
	for label, c := range map[string]struct {
		r    HandBackRequest
		want func(error) bool
	}{
		"a revision past the head":    {HandBackRequest{Body: report, GrantRevision: 3}, func(err error) bool { return reasonOf(err) == "grant_mismatch" }},
		"undeclared at r2":            {HandBackRequest{Body: "another report"}, stale(1)},
		"undeclared, the same report": {HandBackRequest{Body: report}, stale(1)},
		"declared under r1 at r2":     {HandBackRequest{Body: report, OpID: "hb-1", GrantRevision: 1}, stale(1)},
	} {
		if _, _, err := recordPinned(e, lead, c.r); !c.want(err) {
			t.Errorf("%s: %v", label, err)
		}
		if _, err := e.PreviewHandBackWith(lead, c.r); !c.want(err) {
			t.Errorf("%s, previewed: %v", label, err)
		}
	}
	if lc, _, _ := e.Store.EpicLifecycle("session:epic"); len(lc.HandBacks) != 1 {
		t.Errorf("a refused hand-back reached the lifecycle: %+v", lc.HandBacks)
	}
	if stored, _, _ := e.Store.HandBack("session:epic"); stored.Seq != 1 || stored.GrantRevision != 0 {
		t.Errorf("a refused hand-back replaced the stored one: %+v", stored)
	}
	if reasonOf(dryClose(e, closer)) != "stale_hand_back" {
		t.Error("close took the r1 hand-back at r2")
	}

	h, changed, err := recordPinned(e, lead, HandBackRequest{Body: report, OpID: "hb-2", GrantRevision: 2})
	if err != nil || !changed || h.Seq != 2 || h.GrantRevision != 2 || h.GrantSHA256 != r2 {
		t.Fatalf("the same report declared under r2: %+v %v", h, err)
	}
	if again, changed, err := recordPinned(e, lead, HandBackRequest{Body: report, OpID: "hb-2", GrantRevision: 2}); err != nil || changed || again.Seq != 2 {
		t.Errorf("a retry under hb-2: %+v %v %v", again, changed, err)
	}
	if _, _, err := recordPinned(e, lead, HandBackRequest{Body: "another report", OpID: "hb-2", GrantRevision: 2}); !isCode(err, fault.Conflict) || reasonOf(err) != "op_id_reused" {
		t.Errorf("hb-2 with another report: %v", err)
	}
	lc, _, _ := e.Store.EpicLifecycle("session:epic")
	if latest, _ := lc.LatestHandBack(); latest.Seq != 2 || latest.GrantRevision != 2 || latest.GrantSHA256 != r2 {
		t.Errorf("the lifecycle's latest %+v", latest)
	}
	hub := lc.Hub.Dir()
	x, _ := e.Store.HubInbox(hub)
	var rows []string
	for _, r := range x {
		if r.Kind == store.InboxHandBack {
			rows = append(rows, fmt.Sprintf("%d %d %s", r.HandBackSeq, r.GrantRevision, r.GrantSHA256))
		}
	}
	if want := []string{"1 0 ", "2 2 " + r2}; !slices.Equal(rows, want) {
		t.Errorf("handback rows %q, want %q", rows, want)
	}

	pending, err := asPane(e, "block:me").ProposeAmendment(context.Background(), personal, AmendRequest{Session: "session:epic", Asked: "and the audit log", OpID: "am-op-2"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := closeEpic(e, closer, CloseRequest{Session: "session:epic", Asked: "关掉", Force: true}); err != nil {
		t.Fatalf("close on the r2 hand-back: %v", err)
	}
	all, err := asPane(e, "block:me").ListAmendments(personal, AmendListRequest{All: true})
	if i := slices.IndexFunc(all, func(v AmendView) bool { return v.AmID == pending.AmID }); err != nil || i < 0 || all[i].State != store.AmendVoid || all[i].Reason != "epic_closed" {
		t.Errorf("the pending amendment after close: %+v %v", all, err)
	}
}

// A retry of a hand-back's op id after an approval moved the head is
// refused (stale_grant), not answered from the hand-back it recorded: the
// lead learns its report is below the head when it retries, not at close.
func TestHandBackRetryAfterAnApprovalIsStale(t *testing.T) {
	e, personal, lead, _ := handBackWorld(t)
	req := HandBackRequest{Body: "done", OpID: "hb-1", GrantRevision: 1}
	if _, changed, err := recordPinned(e, lead, req); err != nil || !changed {
		t.Fatalf("the hand-back under r1: %v %v", changed, err)
	}
	if _, changed, err := recordPinned(e, lead, req); err != nil || changed {
		t.Fatalf("its retry under r1: %v %v", changed, err)
	}
	p, err := asPane(e, "block:me").ProposeAmendment(context.Background(), personal, AmendRequest{Session: "session:epic", Asked: "also cover logout", OpID: "am-op-1"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := asPane(e, "block:me").ApproveAmendment(context.Background(), personal, ApproveRequest{AmID: p.AmID, ExpectedSHA256: p.ProposalSHA256, Asked: "批准"}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := recordPinned(e, lead, req); reasonOf(err) != "stale_grant" {
		t.Errorf("the retry after r2: %v", err)
	}
	// The same report re-declared under r2 is another hand-back: under the
	// op id that recorded it at r1, a conflict.
	if _, _, err := recordPinned(e, lead, HandBackRequest{Body: "done", OpID: "hb-1", GrantRevision: 2}); !isCode(err, fault.Conflict) || reasonOf(err) != "op_id_reused" {
		t.Errorf("hb-1 re-declared under r2: %v", err)
	}
	if h, changed, err := recordPinned(e, lead, HandBackRequest{Body: "done", OpID: "hb-2", GrantRevision: 2}); err != nil || !changed || h.Seq != 2 {
		t.Errorf("the report under r2 with a new op id: %+v %v %v", h, changed, err)
	}
}

// chmodWrite replaces old with new in the read-only file at path.
func chmodWrite(path, old, new string) error {
	b, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	if !strings.Contains(string(b), old) {
		return errors.New(path + " does not hold " + old)
	}
	if err := os.Chmod(path, 0o644); err != nil {
		return err
	}
	return os.WriteFile(path, []byte(strings.Replace(string(b), old, new, 1)), 0o644)
}

// A keyed close recorded before an amendment, whose run died before its
// fence, is checked again when retried: the hand-back it would close on is
// below the head now, preview and retry alike.
func TestKeyedCloseReplayChecksTheHandBack(t *testing.T) {
	e, personal, lead, closeLoc := handBackWorld(t)
	if _, _, err := recordPinned(e, lead, HandBackRequest{Body: "done"}); err != nil {
		t.Fatal(err)
	}
	req := CloseRequest{Session: "session:epic", Asked: "关掉", Force: true, OpID: "close-1"}
	op, err := asPane(e, closeLoc.Block).ResolveOperator(locEnv(closeLoc))
	if err != nil {
		t.Fatal(err)
	}
	c := closer{op: op}
	if c.me, err = e.gatewayEndpoint(*op.Agent); err != nil {
		t.Fatal(err)
	}
	hash, err := e.closeHash(c, req)
	if err != nil {
		t.Fatal(err)
	}
	hubs, err := e.epicHubDirs("session:epic")
	if err != nil {
		t.Fatal(err)
	}
	now := e.Now().UTC()
	// What the first run left: its op record, and nothing after it.
	if err := e.Store.PutEpicOp(store.EpicOpRecord{Kind: store.EpicOpClose, OpID: req.OpID, RequestHash: hash, SessionID: "session:epic", Server: fakeServer, HubDirs: hubs,
		PersonalHandle: op.Agent.Handle, PersonalSessionID: op.Agent.SessionID, State: store.EpicClosing, CreatedAt: now, UpdatedAt: now}); err != nil {
		t.Fatal(err)
	}
	p, err := asPane(e, "block:me").ProposeAmendment(context.Background(), personal, AmendRequest{Session: "session:epic", Asked: "also cover logout", OpID: "am-op-1"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := asPane(e, "block:me").ApproveAmendment(context.Background(), personal, ApproveRequest{AmID: p.AmID, ExpectedSHA256: p.ProposalSHA256, Asked: "批准"}); err != nil {
		t.Fatal(err)
	}
	dry := req
	dry.DryRun = true
	if _, err := closeEpic(e, closeLoc, dry); reasonOf(err) != "stale_hand_back" {
		t.Errorf("a preview of the retry: %v", err)
	}
	if _, err := closeEpic(e, closeLoc, req); reasonOf(err) != "stale_hand_back" {
		t.Errorf("the retry: %v", err)
	}
	if lc, _, _ := e.Store.EpicLifecycle("session:epic"); lc.State == store.EpicClosed {
		t.Error("the retry closed the Epic")
	}
	if _, _, err := recordPinned(e, lead, HandBackRequest{Body: "done", OpID: "hb-2", GrantRevision: 2}); err != nil {
		t.Fatal(err)
	}
	if res, err := closeEpic(e, closeLoc, req); err != nil || res.LifecycleState != store.EpicClosed {
		t.Errorf("the retry on a hand-back under r2: %+v %v", res, err)
	}
}

// A hand-back the lifecycle lists but that was never published (a run
// that died between the two) closes nothing: the report the Hub reads is
// still the old one.
func TestCloseRefusesAnUnpublishedHandBack(t *testing.T) {
	e, personal, lead, closer := handBackWorld(t)
	if _, _, err := recordPinned(e, lead, HandBackRequest{Body: "done"}); err != nil {
		t.Fatal(err)
	}
	p, err := asPane(e, "block:me").ProposeAmendment(context.Background(), personal, AmendRequest{Session: "session:epic", Asked: "also cover logout", OpID: "am-op-1"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := asPane(e, "block:me").ApproveAmendment(context.Background(), personal, ApproveRequest{AmID: p.AmID, ExpectedSHA256: p.ProposalSHA256, Asked: "批准"}); err != nil {
		t.Fatal(err)
	}
	lc, _, _ := e.Store.EpicLifecycle("session:epic")
	lc.NoteHandBack(store.HandBack{By: "pi-01", At: e.Now().UTC(), Seq: 2, Digest: "sha256:listed-only", GrantRevision: 2})
	if err := e.Store.PutEpicLifecycle(lc); err != nil {
		t.Fatal(err)
	}
	if hb, _, _ := e.Store.HandBack("session:epic"); numbered(hb).Seq != 1 {
		t.Fatalf("the published hand-back %+v", hb)
	}
	if err := dryClose(e, closer); reasonOf(err) != "hand_back_unpublished" {
		t.Errorf("close on an unpublished r2 hand-back: %v", err)
	}
	if _, _, err := recordPinned(e, lead, HandBackRequest{Body: "done again", OpID: "hb-2", GrantRevision: 2}); err != nil {
		t.Fatal(err)
	}
	if err := dryClose(e, closer); err != nil {
		t.Errorf("close once an r2 hand-back is published: %v", err)
	}
}

// Once a close fenced the grant, the hand-back it checked is final: a close
// whose kill failed leaves the lead live, and a new hand-back from it is
// refused, so the retry closes on the one it checked.
func TestAFencedCloseKeepsItsHandBack(t *testing.T) {
	e, term, personal, lead, closer := handBackWorldTerm(t)
	p, err := asPane(e, "block:me").ProposeAmendment(context.Background(), personal, AmendRequest{Session: "session:epic", Asked: "also cover logout", OpID: "am-op-1"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := asPane(e, "block:me").ApproveAmendment(context.Background(), personal, ApproveRequest{AmID: p.AmID, ExpectedSHA256: p.ProposalSHA256, Asked: "批准"}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := recordPinned(e, lead, HandBackRequest{Body: "done", GrantRevision: 2}); err != nil {
		t.Fatal(err)
	}
	req := CloseRequest{Session: "session:epic", Asked: "关掉", Force: true, OpID: "close-1"}
	term.killErr = errors.New("rex went away mid-kill")
	if _, err := closeEpic(e, closer, req); err == nil {
		t.Fatal("the close finished despite its kill failing")
	}
	if _, fenced, _ := e.Store.ClosingOf("session:epic"); !fenced {
		t.Fatal("the close left no fence")
	}
	if _, _, err := recordPinned(e, lead, HandBackRequest{Body: "something else"}); reasonOf(err) != "epic_closed" {
		t.Errorf("a hand-back after the fence: %v", err)
	}
	if hb, _, _ := e.Store.HandBack("session:epic"); numbered(hb).Seq != 1 || hb.DeclaredRevision() != 2 {
		t.Errorf("the hand-back the close checked: %+v", hb)
	}
	term.killErr = nil
	if res, err := closeEpic(e, closer, req); err != nil || res.LifecycleState != store.EpicClosed {
		t.Errorf("the retry: %+v %v", res, err)
	}
}

// An Epic's lead summons on its Epic's grant without naming it, the head
// revision's; anyone else still names the grant or the user's words.
func TestALeadSummonsOnItsEpicsGrant(t *testing.T) {
	e, _, _ := amendWorld(t)
	lead := recordNamed(t, e, "agy-05")
	at := Location{Block: lead.BlockID}
	term := e.Rex.(*fakeTerm)
	term.windows, term.sessions = map[string]string{lead.BlockID: "window:e"}, map[string]string{"window:e": "session:e"}
	e.TranscriptHome = physical(t, t.TempDir())
	trustTemp(t, e)
	e.LookPath = installedOnly(core.Claude)
	r := SummonRequest{Target: "reviewer", Subject: "s", Body: "b", Cwd: workDir(t, e, "app"), DryRun: true}
	res, err := e.Summon(context.Background(), at, r)
	if err != nil || res.Action == "refused" || res.Action == "" {
		t.Fatalf("the lead: %+v %v", res, err)
	}
	if err := e.Store.PutSessionPolicy(store.SessionPolicy{Kind: store.PolicyEpic, SessionID: "session:e", Server: fakeServer, LeadRole: lead.Role, LeadHandle: "agy-99"}); err != nil {
		t.Fatal(err)
	}
	if res, err := e.Summon(context.Background(), at, r); err != nil || res.Action != "refused" || !strings.Contains(res.Reason, "--grant") {
		t.Errorf("one that is no lead: %+v %v", res, err)
	}
	for target, want := range map[string]string{"reviewer": "review_request", "architect": "todo", "codex-01": "question"} {
		if got := summonKind(target); got != want {
			t.Errorf("a message to %s is a %s, want %s", target, got, want)
		}
	}
}
