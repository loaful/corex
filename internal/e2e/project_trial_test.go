package e2e

import (
	"fmt"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"
)

// An update in the middle of the work loses nothing. What v1.12.0, which called
// a project a desk, wrote is listed by this corex: an open Epic, an appointed
// project, and an unanswered task. The lead that v1.12.0 started hands back, and
// the Epic closes. Gone back to v1.12.0, it lists what this one wrote.
// COREX_E2E_OLD=<checkout of v1.12.0> runs it.
func TestAnUpdateInTheMiddleOfTheWork(t *testing.T) {
	a := newHubWorld(t, world{source: olderCorex(t)})
	a.sit("one", a.folder("alpha"))
	a.run("p1", 0, "desk", "appoint", "alpha", "--repo", a.app, "--asked", "give alpha a coordinator")
	a.turn("one")
	a.is("one", "coordinator", true)
	a.run("p1", 0, "desk", "send", "alpha", "--body", "Add a login page.", "--asked", "a login page")
	login := a.open("one", "login", "--for", "hub:1")
	a.run("login", 0, "epic", "refresh", "--summary", "The form is being written.", "--progress",
		`{"plan_complete":true,"slices":[{"id":"S1","title":"The form","stage":"implementing"},{"id":"S2","title":"The session","stage":"queued"}]}`)
	a.run("p1", 0, "desk", "send", "alpha", "--body", "Which browsers do we support?", "--asked", "ask alpha")
	was := a.run("login", 0, "epic", "grant")

	next := a.adapter + ".next"
	if err := buildAdapterFrom("", next, ""); err != nil {
		t.Fatal(err)
	}
	swap := func(from, to string) {
		t.Helper()
		if err := os.Rename(from, to); err != nil {
			t.Fatal(err)
		}
	}
	swap(a.adapter, a.adapter+".v1.12.0")
	swap(next, a.adapter)
	a.older = false
	t.Log("corex is this one from here on; every agent goes on as v1.12.0 started it")

	if d := a.run("p1", 2, "desk", "list"); d.str("next_action") != "corex project list" {
		t.Errorf("the old command leads to %q", d.str("next_action"))
	}
	alpha := func() doc {
		t.Helper()
		items, _ := a.run("p1", 0, "project", "list", "--project", "alpha")["items"].([]any)
		if len(items) != 1 {
			t.Fatalf("alpha is listed %d times", len(items))
		}
		return doc(items[0].(map[string]any))
	}
	p := alpha()
	if got := fmt.Sprint(p["epics"]); !strings.Contains(got, login) {
		t.Errorf("the open Epic is not alpha's: %s", got)
	}
	if got := fmt.Sprint(p["messages"]); !strings.Contains(got, "Which browsers") {
		t.Errorf("the unanswered task is not alpha's: %s", got)
	}
	if got := fmt.Sprint(p["holder"], p["coordinator"]); !strings.Contains(got, a.handleOf("one")) || p["coordinator"] == nil {
		t.Errorf("alpha's Coordinator is %s", got)
	}
	items, _ := a.run("p1", 0, "epic", "list")["items"].([]any)
	if len(items) != 1 {
		t.Fatalf("%d Epics are open", len(items))
	}
	if e := doc(items[0].(map[string]any)); e.str("session_id") != login || e.str("project") != "alpha" || fmt.Sprint(e.at("progress.percent")) != "15" {
		t.Errorf("the Epic is listed as %v", e)
	}
	if is := a.run("login", 0, "epic", "grant"); is["chain_ok"] != true || is.str("grant_sha256") != was.str("grant_sha256") {
		t.Errorf("the grant v1.12.0 wrote: %v", is)
	}

	a.run("login", 0, "epic", "handback", "## Review queue\nPR 7 adds the login page.")
	a.hears("one", "kind: handback")
	if got := a.run("one", 0, "epic", "show", login, "--fields", "hand_back").str("hand_back.body"); !strings.Contains(got, "PR 7 adds the login page") {
		t.Errorf("the hand-back reads %q", got)
	}
	a.run("one", 0, "hub", "reply", "2", "--body", "The two newest of each.")
	a.run("one", 0, "epic", "close", login, "--asked", "close it", "--force")
	a.hears("p1", "The two newest of each", "The work for hub:1 is over")
	p = alpha()
	if got := fmt.Sprint(p["epics"], p["messages"]); strings.Contains(got, login) || strings.Contains(got, "Which browsers") {
		t.Errorf("after the close alpha still has %s", got)
	}
	a.is("one", "coordinator", true)

	logout := a.open("one", "logout", "--for", "hub:"+a.run("p1", 0, "project", "send", "alpha", "--body", "Add a logout page.", "--asked", "a logout page").seq())
	a.run("p1", 0, "project", "send", "alpha", "--body", "Which languages?", "--asked", "ask alpha")
	swap(a.adapter+".v1.12.0", a.adapter)
	a.older = true
	t.Log("corex is v1.12.0 again")
	p = alpha()
	if got := fmt.Sprint(p["epics"], p["messages"], p["holder"]); p["coordinator"] == nil || !strings.Contains(got, logout) || !strings.Contains(got, "Which languages") || !strings.Contains(got, a.handleOf("one")) {
		t.Errorf("v1.12.0 lists alpha as %v", p)
	}
	a.run("p1", 0, "project", "dismiss", "alpha", "--asked", "no coordinator any more")
}

// An Epic opened on v1.13.0 is worked on, handed back, and closed on this
// corex. Its agents know only the words of v1.13.0: each is refused with the
// command of today, and that one does the work.
//
// COREX_E2E_OLD=<checkout of v1.13.0> runs it.
func TestAnEpicOfV1130EndsOnThisCorex(t *testing.T) {
	a := newHubWorld(t, world{source: olderCorex(t)})
	a.older = false
	if _, code := a.try("p1", "project", "list"); code != 0 {
		t.Skip("COREX_E2E_OLD is older than v1.13.0")
	}
	session := a.open("p1", "greet")
	lead := "slot-011" // the first agent of its worktree
	a.blocks[lead] = a.blocks["greet"]
	plan := func(s1, s2 string) string {
		return `{"plan_complete":true,"slices":[{"id":"S1","title":"A name","stage":"` + s1 + `"},{"id":"S2","title":"It's French","stage":"` + s2 + `"}]}`
	}
	a.run("greet", 0, "epic", "refresh", "--summary", "S1 is in hand.", "--progress", plan("implementing", "queued"))
	a.run("p1", 0, "hub", "send", session, "--body", "Keep it plain sh.")
	am := a.run("p1", 0, "epic", "amend", session, "--asked", "also greet in German")
	was := a.run("greet", 0, "epic", "grant")

	next := a.adapter + ".next"
	if err := buildAdapterFrom("", next, ""); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(next, a.adapter); err != nil {
		t.Fatal(err)
	}
	t.Log("corex is this one from here on; every agent goes on as v1.13.0 started it")

	// old has who run a command of v1.13.0, and then what its refusal names.
	old := func(who string, args ...string) doc {
		t.Helper()
		refusal := a.run(who, 2, args...)
		line, ok := strings.CutPrefix(refusal.str("next_action"), "corex ")
		if !ok || refusal.str("code") != "usage" {
			t.Fatalf("refused with %v", refusal)
		}
		out, code := a.execIn(a.blocks[who], `"$ADAPTER" `+line)
		t.Logf("%s $ corex %s\nexit %d\n%.1500s", a.called(who), line, code, out)
		if code != 0 {
			t.Fatalf("the command it names: exit %d %s", code, out)
		}
		return decoded(out)
	}
	mail, _ := old("greet", "mail", "drain", "--include-body")["items"].([]any)
	if len(mail) == 0 || !strings.Contains(fmt.Sprint(mail), "Keep it plain sh.") {
		t.Fatalf("the mail sent before the update: %v", mail)
	}
	id := doc(mail[0].(map[string]any)).str("id")
	if got := old("greet", "mail", "read", "--id", id); !strings.Contains(fmt.Sprint(got["items"]), "Keep it plain sh.") {
		t.Errorf("read again: %v", got)
	}
	if is := a.run("greet", 0, "epic", "grant"); is["chain_ok"] != true || is.str("grant_sha256") != was.str("grant_sha256") {
		t.Errorf("the grant v1.13.0 wrote: %v", is)
	}
	a.run(user, 0, "epic", "amend", "approve", am.str("am_id"), "--expected-sha256", am.str("proposal_sha256"), "--hub", a.hub)
	a.hears(lead, "is now revision r2")
	head := a.run("greet", 0, "epic", "grant")
	if fmt.Sprint(head["revision"]) != "2" || head["chain_ok"] != true {
		t.Fatalf("the amendment v1.13.0 proposed, approved: %v", head)
	}
	if p := old("greet", "epic", "refresh", "--progress", plan("done", "implementing")); fmt.Sprint(p.at("progress.done_slices")) != "1" {
		t.Errorf("the progress: %v", p)
	}
	old("greet", "epic", "handback", "## Review queue\nS1 and S2 are on their branches.", "--grant-revision", "2", "--grant-sha256", head.str("grant_sha256"))
	a.hears("p1", "kind: handback")
	hb := a.run("p1", 0, "epic", "show", session, "--fields", "hand_back")
	if !strings.Contains(hb.str("hand_back.body"), "S1 and S2") {
		t.Errorf("the hand-back: %v", hb)
	}
	over := old("p1", "epic", "close", session, "--asked", "close it", "--force", "--expected-seq", fmt.Sprint(hb.at("hand_back.seq")), "--expected-digest", hb.str("hand_back.digest"))
	if over.str("lifecycle_state") != "closed" || !strings.Contains(fmt.Sprint(over["parked"]), a.leads["greet"]) {
		t.Errorf("the close: %v", over)
	}
}

// What the list of Epics shows while a lead that reported once only works: it
// commits, has its work reviewed, and commits again. The supervisor reads the
// work and the list shows what it last read (app.ObserveEvery), so each step
// waits until the list has counted it.
func TestTheListOfEpicsFollowsTheWork(t *testing.T) {
	a := newHubWorld(t, world{observeEvery: "1s"})
	a.open("p1", "cache")
	lane := a.app + ".slots/slot-01" // the worktree corex leased for it
	git := func(args ...string) {
		t.Helper()
		if out, err := exec.Command("git", append([]string{"-C", lane, "-c", "user.name=t", "-c", "user.email=t@localhost"}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
		t.Logf("the lead of cache $ git %s", strings.Join(args, " "))
	}
	// A commit's time is a whole second, and one in the second of the record
	// before it is not known to come after it.
	later := func() { time.Sleep(1100 * time.Millisecond) }
	// listed is what the list says: the lead's percent, then what corex saw,
	// with how many commits, review requests, and answers it counted.
	listed := func() string {
		t.Helper()
		items, _ := a.run("p1", 0, "epic", "list")["items"].([]any)
		if len(items) != 1 {
			t.Fatalf("%d Epics are open", len(items))
		}
		e := doc(items[0].(map[string]any))
		got := fmt.Sprintf("lead %v", e.at("progress.percent"))
		if o, ok := e.at("observed").(map[string]any); ok {
			got += fmt.Sprintf(", corex %v", o["percent"])
			for _, s := range o["slices"].([]any) {
				got += " " + doc(s.(map[string]any)).str("stage")
			}
			got += fmt.Sprintf(" (%v, %v, %v)", e.at("observed.activity.commits"), e.at("observed.activity.review_requests"), e.at("observed.activity.review_answers"))
		}
		return got
	}
	look := func(step, want string) {
		t.Helper()
		got := listed()
		for by := time.Now().Add(20 * time.Second); got != want && time.Now().Before(by); got = listed() {
			time.Sleep(200 * time.Millisecond)
		}
		out, code := a.fromTerminal(`"$ADAPTER" epic list --text --hub '` + a.hub + `'`)
		if code != 0 {
			t.Fatalf("exit %d %s", code, out)
		}
		t.Logf("STEP %s\n%s\n%s", step, got, out)
		if got != want {
			t.Errorf("%s: %s, want %s", step, got, want)
		}
	}

	a.run("cache", 0, "epic", "progress", "S1=queued:Core model", "S2=queued:Disk", "--branch", "S1=cache/s1-core", "--branch", "S2=cache/s2-disk", "--summary", "Two Slices.")
	look("the lead reports, once", "lead 0")
	later()
	git("checkout", "-q", "-b", "cache/s1-core")
	git("commit", "-q", "--allow-empty", "-m", "The core model")
	look("it commits on S1", "lead 0, corex 15 implementing queued (1, 0, 0)")
	a.run("cache", 0, "agent", "summon", "reviewer", "--grant", a.run("cache", 0, "epic", "grant").str("grant_path"), "--kind", "review_request", "--subject", "Review S1", "--body", "Please review cache/s1-core.")
	const reviewer = "slot-012" // the second CLI started there
	a.launched(reviewer)
	look("it asks a reviewer to review S1", "lead 0, corex 38 review queued (1, 1, 0)")
	var asked string
	a.until("the request to reach the reviewer", 30*time.Second, func() bool {
		items, _ := a.run(reviewer, 0, "mail", "drain")["items"].([]any)
		for _, x := range items {
			asked = doc(x.(map[string]any)).str("id")
		}
		return asked != ""
	})
	a.run(reviewer, 0, "mail", "reply", asked, "--kind", "status", "--notify", "passive", "--body", "Still reading.")
	a.run(reviewer, 0, "mail", "reply", asked, "--kind", "review_response", "--body", "One finding.")
	look("the reviewer answers", "lead 0, corex 38 review queued (1, 1, 1)")
	later()
	git("commit", "-q", "--allow-empty", "-m", "Fix the finding")
	look("it commits the fix", "lead 0, corex 43 rework queued (2, 1, 1)")
	git("checkout", "-q", "-b", "cache/s2-disk")
	git("commit", "-q", "--allow-empty", "-m", "Write to the disk")
	look("it commits on S2, stacked on S1", "lead 0, corex 58 rework implementing (3, 1, 1)")
	later()
	a.run("cache", 0, "epic", "progress", "S1=done", "S2=implementing", "--summary", "S1 is done.")
	// What was seen before the record is not shown beside it, from the first read.
	if got := listed(); got != "lead 65" {
		t.Errorf("right after the lead reports again: %s, want lead 65", got)
	}
	look("the lead reports again", "lead 65")
	time.Sleep(8 * time.Second) // the supervisor reads the work again
	look("nothing has moved since", "lead 65")
}
