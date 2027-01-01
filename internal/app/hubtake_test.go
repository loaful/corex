package app

import (
	"context"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/fault"
	"github.com/loaful/corex/internal/rex"
	"github.com/loaful/corex/internal/store"
)

// takeWorld is ownerWorld whose Epic, owned by claude-09, is linked to the
// Hub and runs a contract, with a third personal agent of the Hub, claude-07;
// each personal agent is a process of its own, so a command runs as the pane
// it is given (takeAs). contract is the contract's text.
func takeWorld(t *testing.T) (e Env, key core.SessionKey, hub, contract string) {
	t.Helper()
	e, key, hub, _ = ownerWorld(t, "claude-09")
	hubKey := core.NewHubKey(fakeServer, hub)
	putHub(t, e, "session:p7", hubKey)
	add(t, e, seed{Handle: "claude-07", Kind: core.Claude, Role: core.PersonalRole, Server: fakeServer, BlockID: "block:p7",
		SessionID: "session:p7", Cwd: hub, AgentPID: agentProcess(t), AdoptedAt: e.Now()})
	for _, h := range []core.Handle{"claude-09", "claude-05"} {
		s := seedOf(recordOf(t, e, h))
		s.AgentPID = agentProcess(t)
		put(t, e, s)
	}
	e.Ancestors = func() ([]proc, error) { return []proc{{PID: fakePID + 9001}}, nil }
	if err := e.Store.PutLink(core.Link{Hub: hubKey, Personal: core.SessionKey{Server: fakeServer, SessionID: "session:p"},
		PreferredPersonal: "claude-09", Epic: key, CreatedBy: "claude-09", CreatedAt: e.Now()}); err != nil {
		t.Fatal(err)
	}
	contract = "GOAL: fix the login\nDONE WHEN: the tests pass\n"
	path := filepath.Join(t.TempDir(), "goal.md")
	if err := os.WriteFile(path, []byte(contract), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := e.Store.PutGrant(store.Grant{Asked: "fix it", RelayedBy: "claude-09", RelayedRole: core.GrantRolePersonal, RelayedAt: e.Now().UTC(),
		SessionID: key.SessionID, Contract: path, ContractSHA256: store.ContractDigest([]byte(contract))}); err != nil {
		t.Fatal(err)
	}
	return e, key, hub, contract
}

// takeAs is `hub take` run in the pane of the personal agent h.
func takeAs(t *testing.T, e Env, h core.Handle, r TakeRequest) (TakeResult, error) {
	t.Helper()
	block := recordOf(t, e, h).BlockID
	return asPane(e, block).TakeEpic(context.Background(), paneEnv(block), r)
}

func unownedOf(t *testing.T, e Env, hub string) []UnownedEpic {
	t.Helper()
	items, err := e.UnownedEpics(context.Background(), userEnv, hub)
	if err != nil {
		t.Fatal(err)
	}
	return items
}

func handBackNow(t *testing.T, e Env, body string) {
	t.Helper()
	if _, _, err := e.RecordHandBackWith(context.Background(), Location{Block: "block:o"}, HandBackRequest{Body: body}); err != nil {
		t.Fatal(err)
	}
}

// A dry run says what the take would do of an owner that is gone and still on
// record, as a killed one is until something collects it, and collects nothing.
func TestAPreviewOfATakeSeesThatTheOwnerIsGone(t *testing.T) {
	e, key, _, _ := takeWorld(t)
	killed := seedOf(recordOf(t, e, "claude-09"))
	killed.AgentPID = fakePID
	put(t, e, killed)
	res, err := takeAs(t, e, "claude-05", TakeRequest{Session: key.SessionID, DryRun: true})
	if err != nil || !res.Changed || !res.DryRun || res.LastOwner != "claude-09" || res.TakenFrom != "" {
		t.Errorf("the dry run: %+v %v", res, err)
	}
	if !recordOf(t, e, "claude-09").Live() {
		t.Error("the dry run parked the owner")
	}
	res, err = takeAs(t, e, "claude-05", TakeRequest{Session: key.SessionID})
	if err != nil || !res.Changed || res.LastOwner != "claude-09" || res.TakenFrom != "" {
		t.Errorf("the take: %+v %v", res, err)
	}
}

// An owner Rex cannot speak for is not taken from by accident, and a dry run
// says so as the take does.
func TestATakeAndItsPreviewRefuseAnOwnerRexCannotSpeakFor(t *testing.T) {
	e, key, _, _ := takeWorld(t)
	killed := seedOf(recordOf(t, e, "claude-09"))
	killed.AgentPID = fakePID
	put(t, e, killed)
	term := e.Rex.(*fakeTerm)
	e.RexOn = func(string) Terminal { return cannotSay{Terminal: term} }
	for _, dry := range []bool{true, false} {
		_, err := takeAs(t, e, "claude-05", TakeRequest{Session: key.SessionID, DryRun: dry})
		if code, reason := faultReason(err); code != fault.Conflict || reason != reasonOwnerLive {
			t.Errorf("dry run %v: %v, want %s", dry, err, reasonOwnerLive)
		}
	}
}

// cannotSay is a Rex server that answers for no block.
type cannotSay struct{ Terminal }

func (cannotSay) InspectBlock(context.Context, string) (rex.Block, error) {
	return rex.Block{}, rex.ErrUnreachable
}

func (cannotSay) Foreground(context.Context, string) (rex.Process, bool, error) {
	return rex.Process{}, false, rex.ErrUnreachable
}

// Its owner gone, an Epic that waits is listed, and a starting personal
// agent's notice says it can be taken, and the one that takes it gets the
// latest report, the contract, and what is open. From then on it is the one
// rung, a third agent is refused naming it, and nothing lists the Epic. What
// waits is shown nothing on the desktop: it is the human queue's (the
// delivery slot).
func TestAnEpicWhoseOwnerLeftIsTakenOver(t *testing.T) {
	e, key, hub, contract := takeWorld(t)
	ctx := context.Background()
	shown := onDesktop(&e)
	handBackNow(t, e, "first report")
	if got := unownedOf(t, e, hub); len(got) != 0 {
		t.Fatalf("listed with a live owner: %+v", got)
	}
	leave(t, e, "claude-09")
	handBackNow(t, e, "PR #9")
	// Both: the first rang claude-09, which left it unread.
	if len(*shown) != 0 {
		t.Fatalf("shown %q; want nothing", *shown)
	}
	if got := unownedOf(t, e, hub); len(got) != 1 || got[0].LastOwner != "claude-09" || len(got[0].Waits) != 1 {
		t.Fatalf("listed %+v, want the Epic with its latest report", got)
	}
	hubKey := core.NewHubKey(fakeServer, hub)
	ask, _, err := e.Store.AppendHubInbox(ctx, hub, store.HubInboxEntry{Epic: key.SessionID, HubKey: hubKey, Kind: store.InboxAttention, Subject: attentionQuestion,
		Body: "Which one?\n\n1. a\n2. b", Choices: []string{"a", "b"}, By: "codex-01", DedupeKey: "ask-1"}, e.Now())
	if err != nil {
		t.Fatal(err)
	}
	if err := e.noteInterventionOfAttention(ctx, key.SessionID, ask); err != nil {
		t.Fatal(err)
	}
	req := requester(t, e)
	am, err := asPane(e, "block:codex-12").Amend(ctx, req, AmendRequest{Hub: hub, Session: key.SessionID, Asked: "also cover logout", OpID: "op-1"})
	if err != nil {
		t.Fatal(err)
	}

	list := unownedOf(t, e, hub)
	if len(list) != 1 || list[0].SessionID != key.SessionID || list[0].LastOwner != "claude-09" || len(list[0].Waits) != 3 {
		t.Fatalf("listed %+v, want the Epic with its latest report, question, and amendment", list)
	}
	if got := e.obligationNotice(ctx, recordOf(t, e, "claude-05")); got != core.UnownedNotice(1) {
		t.Errorf("claude-05's start notice %q", got)
	}

	res, err := takeAs(t, e, "claude-05", TakeRequest{Session: key.SessionID})
	if err != nil {
		t.Fatal(err)
	}
	if !res.Changed || res.Owner != "claude-05" || res.LastOwner != "claude-09" || res.TakenFrom != "" ||
		res.HandBack == nil || res.HandBack.Body != "PR #9" || res.HandBack.Seq != 2 ||
		res.Contract == nil || res.Contract.Text == nil || *res.Contract.Text != contract || res.Contract.Words != "fix it" ||
		len(res.Questions) != 1 || res.Questions[0].Seq != ask.Seq || !slices.Equal(res.Questions[0].Choices, []string{"a", "b"}) ||
		len(res.Amendments) != 1 || res.Amendments[0].AmID != am.AmID {
		t.Fatalf("taken: %+v", res)
	}

	_, err = takeAs(t, e, "claude-07", TakeRequest{Session: key.SessionID})
	f, _ := fault.As(err)
	if code, reason := faultReason(err); code != fault.Conflict || reason != reasonOwnerLive || f.Details["owner"] != "claude-05" || !strings.Contains(err.Error(), "claude-05") {
		t.Fatalf("a third agent: %v", err)
	}
	if got := unownedOf(t, e, hub); len(got) != 0 {
		t.Errorf("still listed: %+v", got)
	}
	if got := e.obligationNotice(ctx, recordOf(t, e, "claude-07")); got != "" {
		t.Errorf("claude-07's start notice %q", got)
	}
	if got := e.obligationNotice(ctx, recordOf(t, e, "claude-05")); got != core.ObligationNotice(1) {
		t.Errorf("its owner's start notice %q", got)
	}

	sweep(t, e, hubKey, 1) // what waited rings its new owner first
	before := hubRings(t, e, "claude-05")
	handBackNow(t, e, "PR #9, reworked")
	if got := hubRings(t, e, "claude-05"); got != before+1 || hubRings(t, e, "claude-07") != 0 || hubRings(t, e, "claude-09") != 1 {
		t.Errorf("rings: claude-05 %d after %d, claude-07 %d, claude-09 %d", got, before, hubRings(t, e, "claude-07"), hubRings(t, e, "claude-09"))
	}
	if len(*shown) != 0 {
		t.Errorf("shown %q; want nothing", *shown)
	}
	if waits, err := e.Store.HubWaits(hubKey); err != nil || len(waits) != 0 {
		t.Errorf("still waiting after the take: %v %v", waits, err)
	}
	// A later write of the lifecycle keeps who owns the Epic, and since when.
	if lc, _, err := e.Store.EpicLifecycle(key.SessionID); err != nil || lc.PersonalHandle != "claude-05" || lc.OwnedAt.IsZero() || len(lc.HandBacks) != 3 {
		t.Errorf("lifecycle %+v %v", lc, err)
	}
}

// What waited while an Epic had no owner rings the one that took it, once.
func TestATakenEpicsWaitingEntriesRingItsNewOwner(t *testing.T) {
	e, key, hub, _ := takeWorld(t)
	onDesktop(&e)
	openRingStore(t, e, hub)
	leave(t, e, "claude-09")
	handBackNow(t, e, "PR #9")
	var swept []core.HubKey
	e.StartHubSweep = func(h core.HubKey) error { swept = append(swept, h); return nil }
	if _, err := takeAs(t, e, "claude-05", TakeRequest{Session: key.SessionID}); err != nil {
		t.Fatal(err)
	}
	hubKey := core.NewHubKey(fakeServer, hub)
	if !slices.Equal(swept, []core.HubKey{hubKey}) {
		t.Fatalf("swept %v", swept)
	}
	sweep(t, e, hubKey, 2)
	if got := hubRings(t, e, "claude-05"); got != 1 {
		t.Errorf("claude-05 rang %d times, want once", got)
	}
}

// Of agents that take one Epic at once, one gets it and the others are
// refused naming it.
func TestTwoAgentsTakeOneEpicAndOneGetsIt(t *testing.T) {
	e, key, _, _ := takeWorld(t)
	onDesktop(&e)
	leave(t, e, "claude-09")
	handBackNow(t, e, "PR #9")
	takers := []core.Handle{"claude-05", "claude-07"}
	for range 8 {
		lc, _, _ := e.Store.EpicLifecycle(key.SessionID)
		lc.PersonalHandle = "claude-09"
		if err := e.Store.PutEpicLifecycle(lc); err != nil {
			t.Fatal(err)
		}
		results, errs := make([]TakeResult, 2), make([]error, 2)
		var wg sync.WaitGroup
		start := make(chan struct{})
		for i, h := range takers {
			block := recordOf(t, e, h).BlockID
			pane := asPane(e, block)
			wg.Go(func() {
				<-start
				results[i], errs[i] = pane.TakeEpic(context.Background(), paneEnv(block), TakeRequest{Session: key.SessionID})
			})
		}
		close(start)
		wg.Wait()
		won := slices.IndexFunc(errs, func(err error) bool { return err == nil })
		if won < 0 || !results[won].Changed {
			t.Fatalf("nobody took it: %v", errs)
		}
		f, ok := fault.As(errs[1-won])
		if !ok || f.Details["reason"] != reasonOwnerLive || f.Details["owner"] != string(takers[won]) {
			t.Fatalf("%s took it, and %s got %v", takers[won], takers[1-won], errs[1-won])
		}
		if owner, err := e.ownerOf(core.NewHubKey(fakeServer, results[won].Hub), key.SessionID); err != nil || owner.Handle != takers[won] {
			t.Fatalf("the owner is %q %v, want %s", owner, err, takers[won])
		}
	}
}

// A live owner keeps its Epic unless the taker says --force, which moves it
// and tells that agent; doing it again changes nothing and tells nobody.
func TestALiveOwnersEpicIsTakenOnlyByForce(t *testing.T) {
	e, key, _, _ := takeWorld(t)
	shown := onDesktop(&e)
	if _, err := takeAs(t, e, "claude-05", TakeRequest{Session: key.SessionID}); err == nil || !strings.Contains(err.Error(), "claude-09") {
		t.Fatalf("taken from a live owner: %v", err)
	}
	told := func() (n int) {
		for _, m := range unreadMail(t, e, "claude-09") {
			if strings.Contains(m, `"subject": "notify epic taken over by claude-05"`) && strings.Contains(m, key.SessionID) {
				n++
			}
		}
		return n
	}
	yes := true
	for i, want := range []TakeResult{{Changed: true, TakenFrom: "claude-09", Told: &yes}, {}} {
		res, err := takeAs(t, e, "claude-05", TakeRequest{Session: key.SessionID, Force: true})
		if err != nil || res.Changed != want.Changed || res.TakenFrom != want.TakenFrom || (res.Told != nil && *res.Told) != (want.Told != nil) {
			t.Fatalf("take %d: %+v %v", i, res, err)
		}
		if n := told(); n != 1 {
			t.Fatalf("take %d: claude-09 was told %d times", i, n)
		}
	}
	// corex's own notice: admitted, and it names nobody a reply could reach.
	kept, err := e.admitMail(context.Background(), recordOf(t, e, "claude-09"))
	if err != nil || len(kept) != 1 {
		t.Fatalf("admitted %d %v", len(kept), err)
	}
	handBackNow(t, e, "PR #9")
	if hubRings(t, e, "claude-05") != 1 || hubRings(t, e, "claude-09") != 0 || len(*shown) != 0 {
		t.Errorf("rings: claude-05 %d, claude-09 %d; shown %q", hubRings(t, e, "claude-05"), hubRings(t, e, "claude-09"), *shown)
	}
}

// An Epic with no lifecycle has its owner in its link, and taking it changes
// that record: no second one is made.
func TestTakingAnEpicWithNoLifecycleChangesItsLink(t *testing.T) {
	e, key, hub, _ := takeWorld(t)
	hubKey := core.NewHubKey(fakeServer, hub)
	if err := os.Remove(filepath.Join(e.Paths.SessionDir(key.SessionID), "lifecycle.json")); err != nil {
		t.Fatal(err)
	}
	leave(t, e, "claude-09")
	if _, err := takeAs(t, e, "claude-05", TakeRequest{Session: key.SessionID}); err != nil {
		t.Fatal(err)
	}
	links := mustLinks(t, e)
	if len(links) != 1 || links[0].PreferredPersonal != "claude-05" || links[0].OwnedAt.IsZero() || links[0].CreatedBy != "claude-09" {
		t.Fatalf("links %+v", links)
	}
	if _, ok, err := e.Store.EpicLifecycle(key.SessionID); ok || err != nil {
		t.Fatalf("a lifecycle was made: %v %v", ok, err)
	}
	if a, live, err := e.liveOwner(context.Background(), hubKey, key.SessionID); err != nil || !live || a.Handle != "claude-05" {
		t.Fatalf("owner %s %v %v", a.Handle, live, err)
	}
}

// Who may not take an Epic, and which is not taken; a refusal and a dry run
// write nothing.
func TestTakeRefusesAndPreviewsWithoutWriting(t *testing.T) {
	for _, c := range []struct {
		name   string
		by     core.Handle
		set    func(t *testing.T, e *Env, key core.SessionKey)
		code   fault.Code
		reason string
	}{
		{"an Epic a client program opened", "claude-05", func(t *testing.T, e *Env, key core.SessionKey) {
			if err := e.Store.PutEpicOrigin(store.EpicOrigin{SessionID: key.SessionID, OpenedBy: "acp:zed", OpenedAt: e.Now()}); err != nil {
				t.Fatal(err)
			}
		}, fault.PermissionDenied, "client_epic"},
		{"a closed Epic", "claude-05", func(t *testing.T, e *Env, key core.SessionKey) { closeLifecycle(t, *e, key) }, fault.Conflict, "epic_closed"},
		{"an Epic of no link to the Hub", "claude-05", func(t *testing.T, e *Env, key core.SessionKey) {
			for _, l := range mustLinks(t, *e) {
				if _, err := e.Store.DeleteLink(l); err != nil {
					t.Fatal(err)
				}
			}
		}, fault.PermissionDenied, core.ReasonNotLinked},
		{"the user outside Rex", "", nil, fault.PermissionDenied, "refused"},
		{"a dry run", "claude-05", nil, "", ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			e, key, hub, _ := takeWorld(t)
			onDesktop(&e)
			leave(t, e, "claude-09")
			handBackNow(t, e, "PR #9")
			if c.set != nil {
				c.set(t, &e, key)
			}
			// Settles what any command does first (settledState).
			_, _ = takeAs(t, e, "claude-05", TakeRequest{Session: "session:none"})
			before := settledState(t, e)
			var res TakeResult
			var err error
			if c.by == "" {
				res, err = e.TakeEpic(context.Background(), userEnv, TakeRequest{Session: key.SessionID})
			} else {
				res, err = takeAs(t, e, c.by, TakeRequest{Session: key.SessionID, DryRun: c.code == ""})
			}
			if code, reason := faultReason(err); code != c.code || reason != c.reason {
				t.Fatalf("%v, want %s %s", err, c.code, c.reason)
			}
			if c.code == "" && (!res.Changed || !res.DryRun || res.HandBack == nil) {
				t.Errorf("preview %+v", res)
			}
			if got := stateFiles(t, e); !maps.Equal(got, before) {
				t.Errorf("state changed")
			}
			if n := len(unownedOf(t, e, hub)); n != map[bool]int{true: 1}[c.by == "" || c.code == ""] {
				t.Errorf("listed %d", n)
			}
		})
	}
}

// Targeted resolution (P1/I3): each wait is an intervention in EpicState
// resolved only by its own object. Answering q1 resolves only q1, leaving both
// stalled and q2 open; an untargeted operator message resolves neither; the
// lead's answer opens nothing; a hand-back supersedes the prior question while
// leaving stalled open and opening the hand-back.
func TestWhatAnEpicWaitsOn(t *testing.T) {
	e, key, hub, _ := takeWorld(t)
	ctx := context.Background()
	hubKey, n := core.NewHubKey(fakeServer, hub), 0
	keep := func(kind, subject string, replyTo int64) store.HubInboxEntry {
		t.Helper()
		n++
		x, _, err := e.Store.AppendHubInbox(ctx, hub, store.HubInboxEntry{Epic: key.SessionID, HubKey: hubKey, Kind: kind, Subject: subject,
			Body: "b", InReplyTo: replyTo, By: "codex-01", DedupeKey: "row-" + string(rune('a'+n))}, e.Now())
		if err != nil {
			t.Fatal(err)
		}
		switch kind {
		case store.InboxAttention:
			if err := e.noteInterventionOfAttention(ctx, key.SessionID, x); err != nil {
				t.Fatal(err)
			}
		case store.InboxHandBack:
			e.noteHandBackIntervention(ctx, key.SessionID, store.HandBackRef{Seq: 1, Digest: "sha256:hb1", By: "codex-01", At: x.At}, &x, x.At)
		}
		return x
	}
	want := func(what string, seqs ...int64) {
		t.Helper()
		waits, err := e.openWaits(hubKey.Dir(), key.SessionID)
		var got []int64
		for _, w := range waits {
			got = append(got, w.Seq)
		}
		if err != nil || !slices.Equal(got, seqs) {
			t.Errorf("%s: waits on %v %v, want %v", what, got, err, seqs)
		}
	}
	want("nothing kept")
	keep(store.InboxAttention, attentionGuardDenied, 0)
	want("a silent row")
	stalled := keep(store.InboxAttention, attentionLeadStalled, 0)
	q1, q2 := keep(store.InboxAttention, attentionQuestion, 0), keep(store.InboxAttention, attentionQuestion, 0)
	want("a stall and two questions", stalled.Seq, q1.Seq, q2.Seq)
	keep(store.InboxOperator, "", q1.Seq)
	e.resolveInterventionOfReply(ctx, key.SessionID, q1, e.Now())
	want("only the answered question resolves", stalled.Seq, q2.Seq)
	keep(store.InboxOperator, "", 0)
	want("an untargeted word leaves every open wait standing", stalled.Seq, q2.Seq)
	keep(store.InboxAttention, attentionAnswer, 6)
	want("the lead's answer opens nothing", stalled.Seq, q2.Seq)
	back := keep(store.InboxHandBack, "", 0)
	want("a hand-back supersedes the earlier question and opens itself", stalled.Seq, back.Seq)
}
