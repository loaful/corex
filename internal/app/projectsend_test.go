package app

import (
	"context"
	"errors"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/fault"
	"github.com/loaful/corex/internal/rex"
	"github.com/loaful/corex/internal/store"
)

// theUser is the Operator in a terminal of the fake Rex server.
func (w *projectEpics) user() Operator { return Operator{Loc: Location{Server: fakeServer}} }

// send is `project send` that must keep a message.
func (w *projectEpics) send(t *testing.T, op Operator, r ProjectSendRequest) ProjectSendResult {
	t.Helper()
	if op.Agent == nil {
		r.Hub = w.hub
	}
	res, err := w.e.SendToProject(context.Background(), op, r)
	if err != nil || res.Seq == 0 && !r.DryRun {
		t.Fatalf("project send %+v: %+v %v", r, res, err)
	}
	return res
}

// answer is `hub reply` to the message seq.
func (w *projectEpics) answer(op Operator, seq int64, body, opID string) (HubSendResult, error) {
	r := HubSendRequest{ReplyTo: seq, Body: body, OpID: opID}
	if op.Agent == nil {
		r.Hub = w.hub
	}
	return w.e.SendToLeadFor(context.Background(), op, r)
}

// unanswered is the seqs `project list` shows of the messages to project.
func (w *projectEpics) unanswered(t *testing.T, project string) []int64 {
	t.Helper()
	got, err := w.e.ListProjects(context.Background(), w.e.Getenv, "", project)
	if err != nil || len(got) != 1 {
		t.Fatalf("project list --project %s: %+v %v", project, got, err)
	}
	seqs := []int64{}
	for _, m := range got[0].Messages {
		seqs = append(seqs, m.Seq)
	}
	return seqs
}

// ringOf is the text of h's one unread ring for hub:<seq>.
func ringOf(t *testing.T, e Env, h core.Handle, seq int64) string {
	t.Helper()
	var got []string
	for _, m := range unreadMail(t, e, h) {
		if strings.Contains(m, `"subject": "notify hub:`+strconv.FormatInt(seq, 10)+`"`) {
			got = append(got, m)
		}
	}
	if len(got) != 1 {
		t.Fatalf("%s has %d rings for hub:%d", h, len(got), seq)
	}
	return got[0]
}

// A message to a project rings its holder once, with the sender and the user's
// words told apart, and the sender knows at once who is there. The answer
// rings the project that asked, and the message leaves the list; an answer asks
// for none.
func TestAMessageRingsTheHolderAndItsAnswerTheSender(t *testing.T) {
	w := newProjectEpics(t)
	a, _ := openAt(t, w.e, w.term, "block:a", "s1", projectFolder(w.hub, "alpha"))
	b, _ := openAt(t, w.e, w.term, "block:b", "s2", projectFolder(w.hub, "beta"))
	res := w.send(t, w.at(t, "block:a"), ProjectSendRequest{Project: "beta", Body: "the API moved\nto v2", Asked: "tell beta"})
	if res.Project.Name != "beta" || res.Project.Holder == nil || *res.Project.Holder != b.Handle || res.Shown || res.Replayed {
		t.Errorf("the sender is told %+v", res)
	}
	ring := ringOf(t, w.e, b.Handle, res.Seq)
	for _, want := range []string{"kind: message", `project: "beta"`, `from_project: "alpha"`, `by: "` + string(a.Handle) + `"`, "> the API moved\n> to v2\n", "The user's words, as the sender relayed them:\n> tell beta\n", "corex hub reply " + strconv.FormatInt(res.Seq, 10), "another agent's unless"} {
		if !strings.Contains(ring, want) {
			t.Errorf("the ring lacks %q:\n%s", want, ring)
		}
	}
	sweep(t, w.e, w.key(), 2)
	ringOf(t, w.e, b.Handle, res.Seq)
	if hubRings(t, w.e, a.Handle) != 0 || len(*w.shown) != 0 {
		t.Errorf("the sender was rung, or the desktop told: %q", *w.shown)
	}
	if got := w.unanswered(t, "beta"); !slices.Equal(got, []int64{res.Seq}) {
		t.Errorf("unanswered at beta: %v", got)
	}
	// Its mail is announced as the adapter's, never as the user's word.
	if _, notice := startHook(t, w.e, w.term, "block:b", "s2"); !strings.Contains(notice, "nothing has answered (1)") || !strings.Contains(notice, "1 unread from corex.") || !strings.Contains(notice, `from `+string(a.Handle)+` of the project alpha: "the API moved"`) {
		t.Errorf("the holder's next start:\n%s", notice)
	}

	ans, err := w.answer(w.at(t, "block:b"), res.Seq, "done", "op-a")
	if err != nil || ans.InReplyTo != res.Seq || ans.Project == nil || ans.Project.Name != "alpha" || ans.Project.Holder == nil || *ans.Project.Holder != a.Handle || ans.To != "" || ans.Epic != "" {
		t.Fatalf("the answer: %+v %v", ans, err)
	}
	if ring := ringOf(t, w.e, a.Handle, ans.Seq); !strings.Contains(ring, "in_reply_to: "+strconv.FormatInt(res.Seq, 10)) || !strings.Contains(ring, "> done\n") || strings.Contains(ring, "Answer it with") {
		t.Errorf("the answer's ring:\n%s", ring)
	}
	if again, err := w.answer(w.at(t, "block:b"), res.Seq, "done", "op-a"); err != nil || !again.Replayed || again.Seq != ans.Seq || hubRings(t, w.e, a.Handle) != 1 {
		t.Errorf("the answer again: %+v %v", again, err)
	}
	if got := append(w.unanswered(t, "beta"), w.unanswered(t, "alpha")...); len(got) != 0 {
		t.Errorf("unanswered after the answer: %v", got)
	}
}

// With nobody holding the project a message waits in the Hub's inbox, shown
// nothing on the desktop: what waits for the human is the human queue's (the
// delivery slot). The next agent there is told of it and rung, and one that
// leaves it unread passes it on.
func TestAMessageWaitsForAHolder(t *testing.T) {
	w := newProjectEpics(t)
	res := w.send(t, w.user(), ProjectSendRequest{Project: "alpha", Body: "look at the login page"})
	if res.Project.Holder != nil || res.Project.Folder != projectFolder(w.hub, "alpha") || res.Shown {
		t.Errorf("the sender is told %+v", res)
	}
	sweep(t, w.e, w.key(), 3)
	if got := *w.shown; len(got) != 0 {
		t.Errorf("shown %q; want nothing", got)
	}
	if waits, err := w.e.Store.HubWaits(noticeHub(w.hub)); err != nil || !slices.Contains(waits, res.Seq) {
		t.Errorf("waiting %v %v, want entry %d", waits, err, res.Seq)
	}
	first, notice := openAt(t, w.e, w.term, "block:a", "s1", projectFolder(w.hub, "alpha"))
	if !strings.Contains(notice, `from user: "look at the login page"`) {
		t.Errorf("the next holder's notice:\n%s", notice)
	}
	sweep(t, w.e, w.key(), 2)
	ringOf(t, w.e, first.Handle, res.Seq)
	leaveProject(t, w.e, "block:a")
	second, _ := openAt(t, w.e, w.term, "block:b", "s2", projectFolder(w.hub, "alpha"))
	sweep(t, w.e, w.key(), 2)
	ringOf(t, w.e, second.Handle, res.Seq)
	if len(*w.shown) != 0 {
		t.Errorf("shown again: %q", *w.shown)
	}
	// A second message, read by nobody before its holder left, waits then.
	next := w.send(t, w.user(), ProjectSendRequest{Project: "alpha", Body: "and the logout page"})
	leaveProject(t, w.e, "block:b")
	sweep(t, w.e, w.key(), 2)
	if got := *w.shown; next.Shown || len(got) != 0 {
		t.Errorf("left unread: %+v, shown %q; want it waiting, shown nothing", next, got)
	}
	if waits, err := w.e.Store.HubWaits(noticeHub(w.hub)); err != nil || !slices.Contains(waits, next.Seq) {
		t.Errorf("left unread: waiting %v %v, want entry %d", waits, err, next.Seq)
	}
	if got := w.unanswered(t, "alpha"); !slices.Equal(got, []int64{res.Seq, next.Seq}) {
		t.Errorf("unanswered %v", got)
	}
}

// The answer to an agent of no project rings that agent, and the answer to the
// user shows on the desktop once and needs nothing more.
func TestAnAnswerReachesASenderOfNoProject(t *testing.T) {
	w := newProjectEpics(t)
	panes := noticePanes(&w.e)
	root, _ := openAt(t, w.e, w.term, "block:c", "s0", w.hub)
	openAt(t, w.e, w.term, "block:a", "s1", projectFolder(w.hub, "alpha"))
	asked := w.send(t, w.at(t, "block:c"), ProjectSendRequest{Project: "alpha", Body: "is it done?"})
	ans, err := w.answer(w.at(t, "block:a"), asked.Seq, "yes", "")
	if err != nil || ans.To != root.Handle || ans.Project != nil {
		t.Fatalf("the answer to an agent: %+v %v", ans, err)
	}
	ringOf(t, w.e, root.Handle, ans.Seq)

	asked = w.send(t, w.user(), ProjectSendRequest{Project: "alpha", Body: "is it out?"})
	ans, err = w.answer(w.at(t, "block:a"), asked.Seq, "since noon", "")
	if err != nil || ans.To != "" || ans.Project != nil || !ans.Shown {
		t.Fatalf("the answer to the user: %+v %v", ans, err)
	}
	sweep(t, w.e, w.key(), 2)
	if got := *w.shown; len(got) != 1 || !strings.Contains(got[0], "an answer from alpha") || !strings.Contains(got[0], "since noon") {
		t.Errorf("shown %q", got)
	}
	wantPanes(t, panes, "block:a")
}

// What `project send` and an answer refuse keeps and rings nothing: a name that
// is no project, the sender's own project, a message with no words, an answer by an
// agent that does not hold its project or of another; an Epic's agent is no Operator at all. A
// dry run says who is there and keeps nothing.
func TestAMessageIsRefusedBeforeItIsKept(t *testing.T) {
	w := newProjectEpics(t)
	ctx := context.Background()
	openAt(t, w.e, w.term, "block:a", "s1", projectFolder(w.hub, "alpha"))
	epic := w.open(t, w.at(t, "block:a"), EpicRequest{Name: "login"})
	openAt(t, w.e, w.term, "block:b", "s2", projectFolder(w.hub, "alpha"))
	kept := func() int {
		t.Helper()
		all, err := w.e.Store.HubInbox(w.hub)
		if err != nil {
			t.Fatal(err)
		}
		return len(all)
	}
	before := kept()
	for _, c := range []struct {
		what   string
		r      ProjectSendRequest
		code   fault.Code
		reason string
	}{
		{"no such project", ProjectSendRequest{Project: "gamma", Body: "x", OpID: "op-1"}, fault.NotFound, ""},
		{"a path", ProjectSendRequest{Project: "../alpha", Body: "x"}, fault.NotFound, ""},
		{"its own project", ProjectSendRequest{Project: "alpha", Body: "x"}, fault.Conflict, "own_project"},
	} {
		for _, dry := range []bool{true, false} {
			c.r.DryRun = dry
			_, err := w.e.SendToProject(ctx, w.at(t, "block:a"), c.r)
			if code, reason := faultReason(err); code != c.code || c.reason != "" && reason != c.reason {
				t.Errorf("%s, dry run %v: %v", c.what, dry, err)
			}
		}
	}
	if _, err := w.e.SendToProject(ctx, w.at(t, "block:a"), ProjectSendRequest{Project: "beta", Body: " \n"}); !errors.Is(err, ErrUsage) {
		t.Errorf("no words: %v", err)
	}
	if op, err := asPane(w.e, epic.Lead.Block).ResolveOperator(paneEnv(epic.Lead.Block)); err == nil {
		t.Errorf("an Epic's lead is the Operator %+v", op)
	}
	if res := w.send(t, w.at(t, "block:a"), ProjectSendRequest{Project: "beta", Body: "x", DryRun: true}); !res.DryRun || res.Project.Name != "beta" || res.Project.Holder != nil || res.Seq != 0 {
		t.Errorf("a dry run: %+v", res)
	}
	if got := kept(); got != before {
		t.Fatalf("refused messages and a dry run kept %d entries", got-before)
	}

	// The bystander passes on to its project what is the project's, and answers
	// nothing for it; the holder of one project does not answer for another.
	toAlpha := w.send(t, w.at(t, "block:b"), ProjectSendRequest{Project: "alpha", Body: "yours"})
	toBeta := w.send(t, w.user(), ProjectSendRequest{Project: "beta", Body: "beta's"})
	for _, c := range []struct {
		block  string
		seq    int64
		reason string
	}{{"block:b", toAlpha.Seq, "project_not_held"}, {"block:a", toBeta.Seq, "other_project"}} {
		if _, err := w.answer(w.at(t, c.block), c.seq, "x", ""); err == nil {
			t.Errorf("%s answered hub:%d", c.block, c.seq)
		} else if code, reason := faultReason(err); code != fault.Conflict || reason != c.reason {
			t.Errorf("%s answers hub:%d: %v", c.block, c.seq, err)
		}
	}
	if got := kept(); got != before+2 {
		t.Errorf("%d entries, want the two messages", got-before)
	}
}

// An op id sends one message: a retry finds it, the project's folder gone or
// not, and another project or other words under it conflict.
func TestAnOpIDSendsOneMessage(t *testing.T) {
	w := newProjectEpics(t)
	ctx := context.Background()
	b, _ := openAt(t, w.e, w.term, "block:b", "s2", projectFolder(w.hub, "beta"))
	r := ProjectSendRequest{Project: "beta", Body: "once", Asked: "tell them", OpID: "op-1"}
	sent := w.send(t, w.user(), r)
	for _, change := range []func(*ProjectSendRequest){
		func(r *ProjectSendRequest) { r.Project = "alpha" },
		func(r *ProjectSendRequest) { r.Body = "twice" },
		func(r *ProjectSendRequest) { r.Asked = "" },
	} {
		other := r
		other.Hub = w.hub
		change(&other)
		for _, dry := range []bool{true, false} {
			other.DryRun = dry
			_, err := w.e.SendToProject(ctx, w.user(), other)
			if code, reason := faultReason(err); code != fault.Conflict || reason != "op_id_reused" {
				t.Errorf("%+v under a used op id: %v", other, err)
			}
		}
	}
	preview := r
	preview.DryRun = true
	if again := w.send(t, w.user(), preview); !again.Replayed || again.Seq != sent.Seq {
		t.Errorf("the retry's preview: %+v", again)
	}
	if err := os.Rename(projectFolder(w.hub, "beta"), projectFolder(w.hub, "moved")); err != nil {
		t.Fatal(err)
	}
	if again := w.send(t, w.user(), r); !again.Replayed || again.Seq != sent.Seq {
		t.Errorf("the retry: %+v", again)
	}
	ringOf(t, w.e, b.Handle, sent.Seq)
	if all, err := w.e.ListProjects(ctx, w.e.Getenv, "", "beta"); err != nil || len(all) != 1 || !all[0].Missing || len(all[0].Messages) != 1 {
		t.Errorf("a project whose folder is gone while a message waits there: %+v %v", all, err)
	}
	if _, err := w.answer(w.at(t, "block:b"), sent.Seq, "yes", "op-2"); err != nil {
		t.Fatal(err)
	}
	for _, dry := range []bool{true, false} {
		_, err := w.e.SendToLeadFor(ctx, w.at(t, "block:b"), HubSendRequest{ReplyTo: sent.Seq, Body: "no", OpID: "op-2", DryRun: dry})
		if code, reason := faultReason(err); code != fault.Conflict || reason != "op_id_reused" {
			t.Errorf("another answer under a used op id, dry run %v: %v", dry, err)
		}
	}
}

// A message sent as the holder leaves is not lost between the two: the next
// holder is rung for it once.
func TestAMessageSentAsTheHolderLeavesReachesTheNext(t *testing.T) {
	w := newProjectEpics(t)
	for round := range 6 {
		openAt(t, w.e, w.term, "block:a", "s"+strconv.Itoa(round), projectFolder(w.hub, "alpha"))
		var wg sync.WaitGroup
		var sent ProjectSendResult
		var err error
		wg.Go(func() {
			sent, err = w.e.SendToProject(context.Background(), w.user(), ProjectSendRequest{Hub: w.hub, Project: "alpha", Body: "round " + strconv.Itoa(round)})
		})
		leaveProject(t, w.e, "block:a")
		wg.Wait()
		if err != nil {
			t.Fatal(err)
		}
		w.term.mu.Lock()
		w.term.fgs["block:b"] = rex.Process{PID: agentProcess(t), Name: "pi", Cwd: projectFolder(w.hub, "alpha")}
		w.term.mu.Unlock()
		next, _ := startHook(t, w.e, w.term, "block:b", "n"+strconv.Itoa(round))
		sweep(t, w.e, w.key(), 2)
		ringOf(t, w.e, next.Handle, sent.Seq)
		leaveProject(t, w.e, "block:b")
	}
}

// The store takes a message with no Epic, and no other kind but a notice.
func TestOnlyANoticeAndAMessageAreOfNoEpic(t *testing.T) {
	w := newProjectEpics(t)
	for kind, ok := range map[string]bool{store.InboxMessage: true, store.InboxNotice: true, store.InboxHandBack: false, store.InboxOperator: false} {
		_, _, err := w.e.Store.AppendHubInbox(context.Background(), w.hub, store.HubInboxEntry{HubKey: noticeHub(w.hub), Kind: kind, DedupeKey: "k-" + kind}, w.e.Now())
		if (err == nil) != ok {
			t.Errorf("a %s of no Epic: %v", kind, err)
		}
	}
}

// The agent that asked is gone for good and another has its handle: the
// answer rings nobody and waits in the inbox, shown nothing, now and at every
// sweep.
func TestAnAnswerNeverRingsAnotherAgentOfTheSameHandle(t *testing.T) {
	w := newProjectEpics(t)
	ctx := context.Background()
	openAt(t, w.e, w.term, "block:a", "s1", projectFolder(w.hub, "alpha"))
	first, _ := openAt(t, w.e, w.term, "block:c", "s0", w.hub)
	asked := w.send(t, w.at(t, "block:c"), ProjectSendRequest{Project: "alpha", Body: "is it done?"})
	leaveProject(t, w.e, "block:c")
	now := w.e.Now().Add(ReserveFor + time.Hour)
	w.e.Now = func() time.Time { return now }
	if err := w.e.Collect(ctx); err != nil {
		t.Fatal(err)
	}
	second, _ := openAt(t, w.e, w.term, "block:c", "s7", w.hub)
	if second.Handle != first.Handle {
		t.Fatalf("the second agent is %s, not %s again", second.Handle, first.Handle)
	}
	shown := len(*w.shown)
	// The asker's handle is free again, so the answer names nobody: an
	// entry for nobody is shown once on the desktop and rings nobody.
	ans, err := w.answer(w.at(t, "block:a"), asked.Seq, "yes", "op-a")
	if err != nil || ans.To != "" || !ans.Shown {
		t.Fatalf("the answer: %+v %v", ans, err)
	}
	sweep(t, w.e, w.key(), 2)
	if hubRings(t, w.e, second.Handle) != 0 || len(*w.shown) != shown+1 {
		t.Errorf("%s, another agent, has %d rings; shown %q", second.Handle, hubRings(t, w.e, second.Handle), *w.shown)
	}
	// The same when the handle changed hands after the answer was addressed
	// and before it was kept; and an answer to no message rings nobody.
	for _, to := range []int64{asked.Seq, 999} {
		x := store.HubInboxEntry{To: first.Handle, Body: "yes", InReplyTo: to, By: "pi-01", FromProject: "alpha"}
		// Addressed to the handle before it changed hands, or to a message
		// that does not exist: it names an agent that is gone, and waits in
		// the inbox, shown nothing.
		if _, o, _, err := w.e.keepMessage(ctx, w.hub, x, "", ""); err != nil || o.Shown || o.Status != ringWaiting {
			t.Errorf("an answer to %d, addressed before: %+v %v; want it waiting, shown nothing", to, o, err)
		}
		sweep(t, w.e, w.key(), 2)
		if n := hubRings(t, w.e, second.Handle); n != 0 {
			t.Errorf("%s, another agent, has %d rings for an answer to %d", second.Handle, n, to)
		}
	}
	if len(*w.shown) != shown+1 {
		t.Errorf("shown %q; want the one notice of the answer that names nobody", *w.shown)
	}
}
