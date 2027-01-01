package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/loaful/corex/internal/app"
	"github.com/loaful/corex/internal/cli"
	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/out"
	"github.com/loaful/corex/internal/store"
)

const textSession = "session:01a1eac4-f222-7d79-9291-9a8a86d39ec3"

// hostile is an agent's text that would clear the screen, reorder the
// line, and forge a line of its own; the views print none of it live.
const hostileCell = "evil\x1b[2J\u202e\nFORGED row"

func checkText(t *testing.T, name, text string, want, hidden []string) {
	t.Helper()
	for _, w := range want {
		if !strings.Contains(text, w) {
			t.Errorf("%s lacks %q:\n%s", name, w, text)
		}
	}
	for _, h := range append([]string{"\x1b", "\u202e", "\nFORGED", "map[", "0x"}, hidden...) {
		if strings.Contains(text, h) {
			t.Errorf("%s shows %q:\n%s", name, h, text)
		}
	}
}

// epic show prints what a person asks of an Epic (its state, contract,
// Slices, agents, what is owed, its newest mail, what the view misses, and
// the start of the hand-back), and the commands that print the rest; no
// digest list, limits, or op hash. --fields and the JSON keep every value.
func TestEpicShowText(t *testing.T) {
	at := time.Date(2026, 12, 18, 9, 30, 0, 0, time.UTC)
	pct := 50
	var report []string
	for i := range 50 {
		report = append(report, fmt.Sprintf("report line %d", i))
	}
	report[1] = "- item\x1b[31m red"
	v := app.SessionView{
		Session:   app.ViewSession{Server: "unix:///s.sock", SessionID: textSession, Epic: "login"},
		AsOf:      app.ViewCursor{At: at, Pulse: "pulse-digest"},
		Lifecycle: &app.ShownLifecycle{SessionID: textSession, State: store.EpicHandBack, Dir: "/w/repo with space", HandBacks: []store.HandBackRef{{Seq: 1, OpHash: "ophash"}}},
		GoalPath:  "/me/goal.md", GrantPath: "/state/grant.md", GrantRevision: 2,
		Narrative: &app.ViewNarrative{Text: "S1 done\nS2 " + hostileCell, At: at},
		Progress: &store.EpicProgress{TotalSlices: 2, DoneSlices: 1, Percent: &pct, PlanComplete: true,
			Slices: []store.SliceProgress{{ID: "S1", Title: "Core", Stage: "done"}, {ID: "S2", Title: hostileCell, Stage: "review", Note: "waits"}}},
		Members: []app.ViewMember{{Handle: "claude-02", Kind: core.Claude, Role: "implementer", Live: true, Task: hostileCell},
			{Handle: "codex-03", Kind: core.Codex, Role: "reviewer", DepartReason: "process_exited"}},
		Obligations:  []app.ViewObligation{{Ref: "m-1", Kind: "todo", Subject: "answer me", OwedBy: "claude-02", OwedTo: "agy-01", AgeSeconds: 90}},
		CoverageGaps: []app.CoverageGap{{Kind: app.GapUnverified, Refs: []string{"m-8", "m-9"}, Note: "sent without corex"}},
		HandBack:     &store.HandBack{By: "claude-02", At: at, Seq: 1, Digest: "sha256:abc", Body: strings.Join(report, "\r\n"), OpHash: "ophash", GrantRevision: 2},
		Limits:       app.ViewLimits{RecentMessages: 40, ExcerptChars: 777},
	}
	for i := range 13 {
		v.Activity = append(v.Activity, app.ViewMessage{Ref: fmt.Sprintf("m-%d", 100-i), From: "agy-01", To: []string{"claude-02", "codex-03"}, Subject: fmt.Sprintf("mail %d", i), Created: at, Kind: "status"})
	}
	r := declared(t, func(*cli.Ctx, cli.Input) (cli.Result, error) {
		return cli.Result{Data: v, Human: sessionText(v, "/h/my hub", "agy-01")}, nil
	}, "epic", "show")
	code, text := runAs(r, out.Human, "epic", "show")
	if code != 0 {
		t.Fatalf("exit %d %s", code, text)
	}
	checkText(t, "epic show", text, []string{
		"login  " + textSession + "  hand_back\n", "dir: /w/repo with space\n", "goal: /me/goal.md\n", "grant: /state/grant.md (r2)\n",
		"\nNarrative (", "\n  S1 done\n  S2 evil", "Slices, 1 of 2 done (50%):", "S2  review", "claude-02  implementer  claude  live", "departed (process_exited)",
		"Open obligations:", "answer me", "1m30s", "mail 0", "mail 9", "… 3 more message(s): corex epic show " + textSession + " --hub '/h/my hub' --personal agy-01 --fields activity",
		"unverified_provenance: sent without corex (2 message(s))", "Hand-back #1 (", "digest: sha256:abc", "report line 0\n  - item\\u001b[31m red\n", "report line 19\n",
		"… 30 more line(s): corex epic show " + textSession + " --hub '/h/my hub' --personal agy-01 --fields hand_back"},
		[]string{"mail 10", "report line 20", "ophash", "777", "pulse-digest", "\\u000d"})
	if _, text := runAs(r, out.Human, "epic", "show", "--fields", "hand_back"); !strings.Contains(text, "report line 49") {
		t.Errorf("--fields hand_back cut the report:\n%s", text)
	}
	if _, raw := runAs(r, out.Machine, "epic", "show", "--fields", "limits,hand_back,as_of"); !strings.Contains(raw, `"excerpt_chars":777`) || !strings.Contains(raw, "report line 49") || !strings.Contains(raw, `"pulse":"pulse-digest"`) {
		t.Errorf("the JSON lost a field: %s", raw)
	}
	empty := app.SessionView{Session: app.ViewSession{SessionID: textSession}}
	r = declared(t, func(*cli.Ctx, cli.Input) (cli.Result, error) {
		return cli.Result{Data: empty, Human: sessionText(empty, "", "")}, nil
	}, "epic", "show")
	if code, text := runAs(r, out.Human, "epic", "show"); code != 0 || !strings.HasPrefix(text, "-  "+textSession+"  -\n") || !strings.HasSuffix(text, "Open obligations: none\n") {
		t.Errorf("a view of the records alone: exit %d\n%s", code, text)
	}
}

// A stop that stands is told beside the lifecycle state, by epic list and
// epic show alike; a closed Epic is only closed. The JSON has it as stopped,
// and lacks it when none stands.
func TestStoppedEpicText(t *testing.T) {
	for _, c := range []struct {
		state   string
		stopped bool
		want    string
	}{{store.EpicOpened, false, "opened"}, {store.EpicOpened, true, "opened (stopped)"}, {store.EpicHandBack, true, "hand_back (stopped)"},
		{store.EpicPartialStart, true, "partial_start (stopped)"}, {store.EpicClosed, true, "closed"}, {"", false, "-"}, {"", true, "- (stopped)"}} {
		var lc *app.ShownLifecycle
		if c.state != "" {
			lc = &app.ShownLifecycle{State: c.state}
		}
		v := app.SessionView{Session: app.ViewSession{SessionID: textSession, Epic: "login"}, Lifecycle: lc, Stopped: c.stopped}
		show := declared(t, func(*cli.Ctx, cli.Input) (cli.Result, error) {
			return cli.Result{Data: v, Human: sessionText(v, "", "")}, nil
		}, "epic", "show")
		if code, text := runAs(show, out.Human, "epic", "show"); code != 0 || !strings.HasPrefix(text, "login  "+textSession+"  "+c.want+"\n") {
			t.Errorf("epic show of %+v: exit %d\n%s", c, code, text)
		}
		list := declared(t, func(_ *cli.Ctx, in cli.Input) (cli.Result, error) {
			page, err := cli.Page([]app.CockpitEpic{{SessionID: textSession, Name: "login", Lifecycle: lc, Stopped: c.stopped}}, in, "t")
			data := epicPage{List: page}
			return cli.Result{Data: data, Human: data.text}, err
		}, "epic", "list")
		if code, text := runAs(list, out.Human, "epic", "list"); code != 0 || !strings.Contains(text, textSession+"  "+c.want+"  ") {
			t.Errorf("epic list of %+v: exit %d\n%s", c, code, text)
		}
		for name, r := range map[string]*cli.Registry{"show": show, "list": list} {
			if code, raw := runAs(r, out.Machine, "epic", name, "--fields", "stopped"); code != 0 || strings.Contains(raw, `"stopped":true`) != c.stopped || strings.Contains(raw, `"stopped":false`) {
				t.Errorf("epic %s --fields stopped of %+v: exit %d %s", name, c, code, raw)
			}
		}
	}
}

// hub inbox prints a block per entry: what it is, of which Epic, and the
// start of its body, with the command that prints the rest; then the hub,
// the store its numbers belong to, and the --since that reads on.
func TestHubInboxText(t *testing.T) {
	at := time.Date(2026, 12, 18, 9, 30, 0, 0, time.UTC)
	p := app.HubInboxPage{Hub: "/Users/x/my me", StoreID: "store-1", NextSince: 10, Truncated: true, Items: []app.InboxEntry{
		{Schema: 1, Seq: 7, At: at, Epic: textSession, Kind: store.InboxHandBack, HandBackSeq: 2, GrantRevision: 1, Body: strings.Repeat("line\n", 60), By: "claude-02", Digest: "sha256:feed", DedupeKey: "dedupe"},
		{Schema: 1, Seq: 8, At: at, Epic: textSession, Kind: "amendment", AmendID: "am-3", AmendState: "approved", GrantRevision: 2, By: "agy-01", DedupeKey: "dedupe"},
		{Schema: 1, Seq: 9, At: at, Epic: textSession, Kind: "operator", Subject: hostileCell, Body: "wait\x1b[2J\n" + strings.Repeat("x", 1000) + strings.Repeat("\nmore", 30), InReplyTo: 7, By: "agy-01", DedupeKey: "dedupe"},
		// One line cut short, and nothing after it: still named.
		{Schema: 1, Seq: 10, At: at, Epic: textSession, Kind: "operator", Body: strings.Repeat("y", 401), By: "agy-01", DedupeKey: "dedupe"},
	}}
	r := declared(t, func(*cli.Ctx, cli.Input) (cli.Result, error) {
		return cli.Result{Data: p, Human: inboxText(p)}, nil
	}, "hub", "inbox")
	code, text := runAs(r, out.Human, "hub", "inbox")
	if code != 0 {
		t.Fatalf("exit %d %s", code, text)
	}
	checkText(t, "hub inbox", text, []string{
		"#7  ", "handback #2 (r1)  " + textSession + "  by claude-02\n", "… 40 more line(s): corex hub inbox --hub '/Users/x/my me' --since 6 --limit 1 --json",
		"amendment am-3 approved (r2)", "operator (answers #7)", "  subject: evil", "  wait\\u001b[2J\n", "xxx…\n",
		"… 12 more line(s), 1 long line(s) cut: corex hub inbox --hub '/Users/x/my me' --since 8 --limit 1 --json",
		"yyy…\n  … 1 long line(s) cut: corex hub inbox --hub '/Users/x/my me' --since 9 --limit 1 --json\n",
		"\nhub: /Users/x/my me\nstore: store-1\n", "Showing 4 items (truncated); next since: 10\n"},
		[]string{"dedupe", "sha256:feed", strings.Repeat("x", 500), "schema"})
	if _, raw := runAs(r, out.Machine, "hub", "inbox"); !strings.Contains(raw, `"dedupe_key":"dedupe"`) || !strings.Contains(raw, strings.Repeat("x", 1000)) {
		t.Errorf("the JSON lost a field: %s", raw)
	}
}

// epic amend list prints a block per amendment: its Epic and state, who
// proposed it, what it would change, and the command that shows its diff;
// one whose record was changed since says so.
func TestAmendListText(t *testing.T) {
	at := time.Date(2026, 12, 18, 9, 30, 0, 0, time.UTC)
	sha, src := strings.Repeat("ab", 32), "/me/goal v2.md"
	items := []app.AmendView{
		{Amendment: store.Amendment{AmID: "am-1", SessionID: textSession, HubDir: "/h", BaseRevision: 1, BaseGrantSHA256: sha, ProposedBy: "agy-01", ProposedAt: at, OpID: "op-secret-1",
			Words: "also cover\n" + hostileCell, Releases: []store.Release{{Item: "Reserved: merge", Target: "repo x PR 12"}}, ContractSHA256: &sha, SourceGoalPath: &src, ProposalSHA256: sha}, State: "proposed", Intact: true},
		{Amendment: store.Amendment{AmID: "am-2", SessionID: textSession, HubDir: "/h", BaseRevision: 1, ProposedBy: "user", ProposedAt: at, ContractSHA256: &sha}, State: "approved", StateAt: &at, Revision: 2},
	}
	run := func(items []app.AmendView) *cli.Registry {
		return declared(t, func(*cli.Ctx, cli.Input) (cli.Result, error) {
			return cli.Result{Data: map[string]any{"items": items}, Human: amendsText(items)}, nil
		}, "epic", "amend", "list")
	}
	code, text := runAs(run(items), out.Human, "epic", "amend", "list")
	if code != 0 {
		t.Fatalf("exit %d %s", code, text)
	}
	checkText(t, "epic amend list", text, []string{
		"am-1  " + textSession + "  proposed\n", " by agy-01, on r1\n", "new contract: /me/goal v2.md\n", "releases: Reserved: merge = repo x PR 12\n",
		"    also cover\n    evil", "diff: corex epic amend show am-1 --hub /h\n", "am-2  " + textSession + "  approved as r2 ", "NOT INTACT", "new contract: stdin\n"},
		[]string{sha, "op-secret-1"})
	if strings.Count(text, "NOT INTACT") != 1 {
		t.Errorf("an intact amendment is called changed:\n%s", text)
	}
	if _, text := runAs(run([]app.AmendView{}), out.Human, "epic", "amend", "list"); text != "No items.\n" {
		t.Errorf("no amendments: %q", text)
	}
}

// The commands themselves print these views in text, and their JSON keeps
// its shape.
func TestTextViewsAreWired(t *testing.T) {
	home := isolate(t)
	stubTools(t)
	const server = "unix:///t.sock"
	fakeRex(t, `*whoami*) echo '{"instance_id":"t","endpoint":"`+server+`"}' ;;
*"block ls"*) echo '{"blocks":[]}' ;;`)
	t.Setenv("REX_SERVER", server)
	hub := filepath.Join(home, "hub")
	if err := os.MkdirAll(hub, 0o700); err != nil {
		t.Fatal(err)
	}
	hub, err := filepath.EvalSymlinks(hub)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("ME_HUB", hub)
	s, now := store.Store{P: store.Paths{Home: os.Getenv("COREX_HOME")}}, time.Now().UTC()
	key := core.NewHubKey(server, hub)
	for _, err := range []error{
		s.PutLink(core.Link{Hub: key, Epic: core.SessionKey{Server: server, SessionID: textSession}, CreatedAt: now}),
		s.PutSessionPolicy(store.SessionPolicy{Kind: store.PolicyEpic, SessionID: textSession, Server: server, LeadRole: "implementer", LeadHandle: "claude-02"}),
		s.PutEpicLifecycle(store.EpicLifecycle{SessionID: textSession, Server: server, Hub: key, Name: "wired-epic", State: store.EpicOpened, OpenedAt: now, UpdatedAt: now}),
		func() error {
			_, err := s.PutGrant(store.Grant{Asked: "run it", RelayedBy: core.UserHandle, RelayedRole: core.GrantRoleUser, RelayedAt: now, SessionID: textSession})
			return err
		}(),
	} {
		if err != nil {
			t.Fatal(err)
		}
	}
	// A harness session corex has no record of asks: the request am-1 is
	// kept in the Hub and grants nothing.
	t.Setenv("CLAUDE_CODE_SESSION_ID", "a-desktop-session")
	if code, env := machine(t, "epic", "amend", textSession, "--hub", hub, "--asked", "also cover logout", "--op-id", "op-1"); code != 0 {
		t.Fatalf("propose: exit %d %+v", code, env.Error)
	}
	t.Setenv("CLAUDE_CODE_SESSION_ID", "")
	for _, c := range []struct {
		args []string
		text []string
		json string
	}{
		{[]string{"epic", "show", textSession}, []string{"wired-epic  " + textSession + "  opened\n", "Open obligations: none"}, `"grant":{`},
		{[]string{"epic", "amend", "list"}, []string{"am-1  " + textSession + "  proposed\n", "    also cover logout\n"}, `"items":[{"am_id":"am-1"`},
		{[]string{"hub", "inbox"}, []string{"#1  ", "amendment am-1 proposed", "next since: 1\n"}, `"next_since":1`},
	} {
		r := invoke(t, "", append(c.args, "--text")...)
		if r.code != 0 {
			t.Fatalf("%q --text: exit %d %s%s", c.args, r.code, r.stdout, r.stderr)
		}
		checkText(t, strings.Join(c.args, " "), r.stdout, c.text, nil)
		if r := invoke(t, "", c.args...); r.code != 0 || !strings.Contains(r.stdout, c.json) {
			t.Errorf("%q: exit %d %s", c.args, r.code, r.stdout)
		}
	}
}

// Where corex saw a Slice further on than the lead recorded, epic show says so
// beside the lead's stage, and by what; where it did not, the table is the
// lead's alone.
func TestEpicShowTextOfWhatCorexSaw(t *testing.T) {
	at := time.Date(2026, 12, 28, 15, 0, 0, 0, time.UTC)
	p, _, err := store.DeriveProgress(store.ProgressInput{PlanComplete: true, Slices: []store.SliceProgress{
		{ID: "S1", Title: "Core", Stage: store.StageQueued}, {ID: "S2", Title: "Disk", Stage: store.StageQueued}, {ID: "S3", Title: "Net", Stage: store.StageQueued}}}, nil, at)
	if err != nil {
		t.Fatal(err)
	}
	saw := func(k store.EvidenceKind, ref, slice string) store.SliceEvidence {
		return store.SliceEvidence{Evidence: store.Evidence{Kind: k, Ref: ref, At: at.Add(time.Minute)}, Slices: []string{slice}}
	}
	for _, c := range []struct {
		seen         []store.SliceEvidence
		want, hidden []string
	}{
		{[]store.SliceEvidence{saw(store.EvidenceReviewRequest, "m-7", "S1"), saw(store.EvidenceCommit, strings.Repeat("ab12", 10), "S2")},
			[]string{"Slices, 0 of 3 done (0%), as the lead recorded ", "; corex sees more since (35%):", "COREX SEES", "review, by review request m-7", "implementing, by commit ab12ab12ab12  "}, nil},
		{nil, []string{"Slices, 0 of 3 done (0%):"}, []string{"COREX SEES", "since"}},
	} {
		v := app.SessionView{Session: app.ViewSession{SessionID: textSession}, Progress: &p, Observed: store.Observe(&p, at, c.seen)}
		var b strings.Builder
		if err := sessionText(v, "", "")(&b); err != nil {
			t.Fatal(err)
		}
		checkText(t, "epic show", b.String(), c.want, c.hidden)
	}
}
