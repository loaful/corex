package core

import (
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/loaful/corex/internal/detect"
)

func set(hs ...Handle) map[Handle]bool {
	m := map[Handle]bool{}
	for _, h := range hs {
		m[h] = true
	}
	return m
}

// A handle is the agent's kind and the lowest free number; the role lives in
// the record, so a pane label never shapes it.
func TestNameHandle(t *testing.T) {
	cases := []struct {
		name  string
		kind  Kind
		taken map[Handle]bool
		want  Handle
	}{
		{"the first of a kind", Codex, nil, "codex-01"},
		{"taken handles are skipped, never shared", Codex, set("codex-01", "codex-02"), "codex-03"},
		{"the lowest free number is reused", Claude, set("claude-02"), "claude-01"},
		{"other kinds' numbers do not count", Pi, set("claude-01", "codex-01"), "pi-01"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := NameHandle(c.kind, c.taken); got != c.want {
				t.Fatalf("NameHandle(%s) = %q, want %q", c.kind, got, c.want)
			}
		})
	}
}

func TestParseHandle(t *testing.T) {
	for _, ok := range []string{"codex", "codex-2", "a_b", "1abc"} {
		if _, err := ParseHandle(ok); err != nil {
			t.Errorf("%q rejected: %v", ok, err)
		}
	}
	for _, bad := range []string{"", "Codex", "x.y", "-lead", "has space", strings.Repeat("a", 33)} {
		if _, err := ParseHandle(bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}

func TestCheckBinding(t *testing.T) {
	cases := []struct {
		b    Binding
		ok   bool
		want Progress
		code string
	}{
		{Binding{BlockGone: true}, false, Failed, "block_gone"},
		{Binding{ForegroundPID: 9, RecordPID: 9}, true, "", ""},
		{Binding{ForegroundPID: 7, RecordPID: 9, AgentGone: true}, false, Failed, "agent_gone"},
		// The agent opened an editor or pager: transient, retried.
		{Binding{ForegroundPID: 7, RecordPID: 9}, false, Deferred, "agent_not_foreground"},
	}
	for _, c := range cases {
		o, ok := CheckBinding(c.b)
		if ok != c.ok || o.Progress != c.want || o.Code != c.code {
			t.Errorf("%+v: got %+v ok=%v", c.b, o, ok)
		}
	}
}

func TestDecideWrite(t *testing.T) {
	cases := []struct {
		act   AgentActivity
		write bool
		code  string
	}{
		{AtPrompt{Box: detect.BoxEmpty, RawState: StateIdle}, true, ""},
		{AtPrompt{Box: detect.BoxEmpty, RawState: StateDone}, true, ""},
		{AtPrompt{Box: detect.BoxEmpty, RawState: StateError}, true, ""},
		{Unknown{Why: "no_signal", Box: detect.BoxEmpty}, true, ""},
		{InTurn{Backed: true}, false, CodeAgentWorking},
		{InTurn{Backed: false}, false, CodeWorkingUnconfirmed},
		{Unknown{Why: "stale_quiet", Box: detect.BoxEmpty}, false, "agent_state_unknown"},
		{AwaitingUser{Kind: "question"}, false, "agent_blocked"},
		{AwaitingUser{}, false, "agent_blocked"}, // Codex approval: no kind
		{Unknown{Why: "unknown_state:paused", Unrecognized: "paused", Box: detect.BoxEmpty}, false, "agent_state_unknown"},
		{AtPrompt{Box: detect.BoxDraft}, false, "draft_in_box"},
		{AtPrompt{Box: detect.BoxMissing}, false, "box_not_found"},
		{AwaitingUser{Cause: AwaitTrust, Trust: detect.TrustFolder, TrustText: "Trust this folder?"}, false, "trust_screen"},
	}
	for _, c := range cases {
		o, write := DecideWrite(c.act)
		if write != c.write || o.Code != c.code {
			t.Errorf("%#v: got write=%v code=%q, want write=%v code=%q", c.act, write, o.Code, c.write, c.code)
		}
		if !write && o.Progress != Deferred {
			t.Errorf("%#v: refusal must defer, got %s", c.act, o.Progress)
		}
	}
}

func TestDecideConfirm(t *testing.T) {
	cases := []struct {
		name    string
		c       Confirmation
		want    Progress
		code    string
		cleanup Cleanup
	}{
		{"OSC rising edge", Confirmation{PreOSCReports: true, PreOSCWorking: false, PostOSCWorking: true}, Accepted, "", NoCleanup},
		{"turn ledger seq edge", Confirmation{PreTurnSeq: 1, PostTurnSeq: 2, PreOSCReports: true, PreOSCWorking: true}, Accepted, "", NoCleanup},
		{"competing turn seq edge with our doorbell still in box is never Accepted", Confirmation{PreTurnSeq: 1, PostTurnSeq: 2, PreOSCReports: true, PreOSCWorking: true, Box: detect.BoxDraft, OursInBox: true}, Deferred, "not_submitted", ClearOurText},
		{"frozen OSC working level is never Accepted", Confirmation{PreTurnSeq: 1, PostTurnSeq: 1, PreOSCReports: true, PreOSCWorking: true, PostOSCWorking: true, Box: detect.BoxDraft, OursInBox: true}, Deferred, "not_submitted", ClearOurText},
		{"frozen OSC working with empty box twice accepts via box_emptied", Confirmation{PreTurnSeq: 1, PostTurnSeq: 1, PreOSCReports: true, PreOSCWorking: true, PostOSCWorking: true, EmptiedTwice: true}, Accepted, "box_emptied", NoCleanup},
		{"leftover doorbell erased", Confirmation{PreOSCReports: true, Box: detect.BoxDraft, OursInBox: true}, Deferred, "not_submitted", ClearOurText},
		{"user draft left untouched", Confirmation{PreOSCReports: true, Box: detect.BoxDraft}, Deferred, CodeDraftInBox, NoCleanup},
		{"OSC reporting empty without edge is unconfirmed", Confirmation{PreOSCReports: true, Box: detect.BoxEmpty}, Deferred, "unconfirmed", NoCleanup},
		// Without status reports one empty poll may precede the harness drawing the paste.
		{"statusless single empty poll is unconfirmed", Confirmation{PreOSCReports: false, Box: detect.BoxEmpty}, Deferred, "unconfirmed", NoCleanup},
		{"statusless emptied twice accepts", Confirmation{PreOSCReports: false, Box: detect.BoxEmpty, EmptiedTwice: true}, Accepted, "box_emptied", NoCleanup},
		{"OSC reporting idle with emptied twice does not accept", Confirmation{PreOSCReports: true, PreOSCWorking: false, Box: detect.BoxEmpty, EmptiedTwice: true}, Deferred, "unconfirmed", NoCleanup},
		{"statusless leftover doorbell erased", Confirmation{PreOSCReports: false, Box: detect.BoxDraft, OursInBox: true}, Deferred, "not_submitted", ClearOurText},
	}
	for _, tc := range cases {
		o, cl := DecideConfirm(tc.c)
		if o.Progress != tc.want || o.Code != tc.code || cl != tc.cleanup {
			t.Errorf("%s (%+v): got %s/%q/%v, want %s/%q/%v", tc.name, tc.c, o.Progress, o.Code, cl, tc.want, tc.code, tc.cleanup)
		}
	}
}

func TestOutcomeExitCode(t *testing.T) {
	if (Outcome{Progress: Accepted}).ExitCode() != 0 {
		t.Error("accepted must exit 0")
	}
	if (Outcome{Progress: Deferred}).ExitCode() == 0 || (Outcome{Progress: Failed}).ExitCode() == 0 {
		t.Error("deferred and failed must exit non-zero")
	}
}

func TestMailSentenceCarriesNoMessageContent(t *testing.T) {
	d := MailSentence(2, []Sender{ClassifySender(SenderVerdict{Committed: true, Op: OpSend, HasToken: true, From: "claude-02"})}, "/x/corex")
	want := `AMQ: 2 unread from claude-02. Run /x/corex mail drain --include-body`
	if d != want {
		t.Fatalf("got %q\nwant %q", d, want)
	}
	if !PrintableASCII(d) {
		t.Fatal("doorbell must be printable ASCII")
	}
}

func TestDecideAnnounce(t *testing.T) {
	ann := map[string]bool{"m1": true}
	cases := []struct {
		name  string
		in    AnnounceInput
		speak bool
		fresh int
	}{
		{"no mail, no notice", AnnounceInput{Event: ToolFinished}, false, 0},
		{"new mail mid-turn is announced", AnnounceInput{Event: ToolFinished, Unread: []string{"m1", "m2"}, Announced: ann}, true, 1},
		{"announced mail is not repeated mid-turn", AnnounceInput{Event: ToolFinished, Unread: []string{"m1"}, Announced: ann}, false, 0},
		{"announced mail is not repeated on a prompt", AnnounceInput{Event: PromptSubmitted, Unread: []string{"m1"}, Announced: ann}, false, 0},
		{"stopping with unread mail blocks once", AnnounceInput{Event: TurnEnding, Unread: []string{"m1"}, Announced: ann}, true, 0},
		{"an active stop block does not loop on the same mail", AnnounceInput{Event: TurnEnding, Unread: []string{"m1"}, Announced: ann, StopHookActive: true}, false, 0},
		{"an active stop block still announces new mail", AnnounceInput{Event: TurnEnding, Unread: []string{"m1", "m3"}, Announced: ann, StopHookActive: true}, true, 1},
		{"stopping with no mail does not block", AnnounceInput{Event: TurnEnding, Announced: ann}, false, 0},
		{"an idle agent is reminded of undrained mail after RemindAfter", AnnounceInput{Event: PromptSubmitted, Unread: []string{"m1"}, Announced: ann, Idle: true, Since: RemindAfter}, true, 0},
		{"an idle agent is not reminded sooner", AnnounceInput{Event: PromptSubmitted, Unread: []string{"m1"}, Announced: ann, Idle: true, Since: RemindAfter - time.Second}, false, 0},
		{"a busy agent is not reminded", AnnounceInput{Event: PromptSubmitted, Unread: []string{"m1"}, Announced: ann, Since: time.Hour}, false, 0},
		{"no mail, no reminder", AnnounceInput{Event: PromptSubmitted, Announced: ann, Idle: true, Since: time.Hour}, false, 0},
	}
	for _, c := range cases {
		a := DecideAnnounce(c.in)
		if a.Speak != c.speak || a.Fresh != c.fresh || a.Unread != len(c.in.Unread) {
			t.Errorf("%s: got %+v, want speak=%v fresh=%d", c.name, a, c.speak, c.fresh)
		}
	}
}

func TestMergeAnnouncedDropsDrainedIDs(t *testing.T) {
	got := MergeAnnounced(map[string]bool{"old": true, "m1": true}, []string{"m3", "m2"}, []string{"m3", "m1", "m2", "m4"})
	if strings.Join(got, ",") != "m1,m2,m3" {
		t.Fatalf("got %v", got)
	}
}

func TestMailSentenceTeachesAdapterDrainNotBareAmq(t *testing.T) {
	n := MailSentence(3, []Sender{ClassifySender(SenderVerdict{Committed: true, Op: OpSend, HasToken: true, From: "codex-07"})}, "/x/corex")
	if bareAmq.MatchString(n) {
		t.Errorf("notice teaches bare amq mail, which skips the gateway: %q", n)
	}
	want := "AMQ: 3 unread from codex-07. Run /x/corex mail drain --include-body"
	if n != want {
		t.Errorf("got %q, want %q", n, want)
	}
}

func TestParseKind(t *testing.T) {
	for _, k := range []string{"claude", "codex", "agy", "pi"} {
		if got, err := ParseKind(k); err != nil || string(got) != k {
			t.Errorf("%s: %v %v", k, got, err)
		}
	}
	for _, k := range []string{"", "gemini", "Claude"} {
		if _, err := ParseKind(k); err == nil {
			t.Errorf("%q accepted", k)
		}
	}
}

func TestOnlyPiDeliversInProcess(t *testing.T) {
	for _, k := range []Kind{Claude, Codex, Agy} {
		if k.InProcess() {
			t.Errorf("%s must be woken by amq wake", k)
		}
	}
	if !Pi.InProcess() {
		t.Error("pi delivers in-process")
	}
}

func TestBlockedNoteNamesTheKindOnlyWhenKnown(t *testing.T) {
	if o, _ := DecideWrite(AwaitingUser{}); o.Note != "the agent waits on the user" {
		t.Errorf("no kind: %q", o.Note)
	}
	if o, _ := DecideWrite(AwaitingUser{Kind: "permission"}); o.Note != "the agent waits on the user (permission)" {
		t.Errorf("with kind: %q", o.Note)
	}
}

func TestLastDelivery(t *testing.T) {
	t0 := time.Date(2026, 10, 19, 9, 0, 0, 0, time.UTC)
	at := func(min int, p Progress, code string) Attempt {
		return Attempt{At: t0.Add(time.Duration(min) * time.Minute), Outcome: Outcome{Progress: p, Code: code}}
	}
	now := t0.Add(30 * time.Minute)
	cases := []struct {
		name    string
		history []Attempt
		want    string
	}{
		{"no doorbell yet", nil, "-"},
		{"accepted", []Attempt{at(28, Accepted, "")}, "accepted 2m"},
		// The streak starts at the first of the identical outcomes, not the last.
		{"stuck on the same reason", []Attempt{at(1, Accepted, ""), at(7, Deferred, "box_not_found"), at(15, Deferred, "box_not_found"), at(29, Deferred, "box_not_found")}, "deferred box_not_found 23m"},
		{"a different reason restarts the streak", []Attempt{at(2, Deferred, "agent_working"), at(26, Deferred, "draft_in_box")}, "deferred draft_in_box 4m"},
		{"seconds", []Attempt{{At: now.Add(-40 * time.Second), Outcome: Outcome{Progress: Failed, Code: "block_gone"}}}, "failed block_gone 40s"},
	}
	for _, c := range cases {
		if got := LastDelivery(c.history, now); got != c.want {
			t.Errorf("%s: got %q, want %q", c.name, got, c.want)
		}
	}
	if Ago(3*24*time.Hour) != "3d" || Ago(5*time.Hour) != "5h" {
		t.Errorf("Ago: %s %s", Ago(3*24*time.Hour), Ago(5*time.Hour))
	}
}

func TestSessionMatesAreTheOtherAgentsInTheSameSession(t *testing.T) {
	windowOf := map[string]string{"b:self": "w1", "b:right": "w1", "b:below": "w1", "b:tab2": "w2"}
	peers := []Peer{
		{Handle: "codex-01", Kind: Codex, Block: "b:right"},
		{Handle: "pi-01", Kind: Pi, Block: "b:tab2"},
		{Handle: "claude-02", Kind: Claude, Block: "b:self"}, // replaced in this block
		{Handle: "agy-01", Kind: Agy, Block: "b:below"},
		{Handle: "codex-02", Kind: Codex, Block: "b:other-session"},
	}
	got := SessionMates("b:self", windowOf, peers)
	if len(got) != 3 || got[0].Handle != "codex-01" || got[1].Handle != "pi-01" || got[2].Handle != "agy-01" {
		t.Fatalf("got %+v, want codex-01, pi-01 (another tab), and agy-01", got)
	}
	if got := SessionMates("b:self", nil, peers); got != nil {
		t.Fatalf("an unknown session has no mates, got %+v", got)
	}
	got = []Peer{got[0], got[2]}
	if s := MatesNotice(got); !strings.Contains(s, "codex-01 (codex), agy-01 (agy)") || !strings.Contains(s, "corex mail send --to <handle>") {
		t.Fatalf("mates notice %q", s)
	}
	if MatesNotice(nil) != "" {
		t.Fatal("no mates must say nothing")
	}
	if s := JoinedNotice(got[0]); !strings.Contains(s, "codex-01 (codex) joined") || !strings.Contains(s, "corex mail send --to codex-01") {
		t.Fatalf("joined notice %q", s)
	}
}

func TestUndeliveredNoticeSaysOnlyWhatIsKnown(t *testing.T) {
	alone := UndeliveredNotice("claude-26", nil, nil)
	if !strings.Contains(alone, "mail to claude-26") || !strings.Contains(alone, "corex agent list") || strings.Contains(alone, "pane") {
		t.Errorf("alone: %q", alone)
	}
	next := Peer{Handle: "claude-33", Kind: Claude}
	full := UndeliveredNotice("claude-26", &next, []Peer{next})
	if !strings.Contains(full, "claude-33 (claude) now runs in its pane") || !strings.Contains(full, "Agents beside you") || strings.Contains(full, "corex agent list") {
		t.Errorf("replaced: %q", full)
	}
}

func TestBriefNoticeCarriesConventionsThenRole(t *testing.T) {
	b := Briefing{Crew: "pair", Conventions: "Review before commit.", Role: "reviewer", RolePrompt: "You are the reviewer."}
	s := BriefNotice(b)
	conv, role := strings.Index(s, "Review before commit."), strings.Index(s, "You are the reviewer.")
	if conv < 0 || role < conv || !strings.Contains(s, `crew "pair"`) || !strings.Contains(s, "role here is reviewer") {
		t.Fatalf("briefing %q", s)
	}
	if BriefNotice(Briefing{Role: "reviewer"}) != "" {
		t.Fatal("a role without a prompt says nothing")
	}
	long := strings.Repeat("x", MaxInline+1)
	if s := BriefNotice(Briefing{Role: "r", RolePrompt: long, RolePath: "/p/r.md"}); strings.Contains(s, long) || !strings.Contains(s, "read /p/r.md") {
		t.Fatalf("a long file must be named, not inlined: %.80q", s)
	}
}

// Local additions to a built-in prompt are carried apart, after both
// built-in prompts, saying those win; when a notice must give something up,
// the additions become pointers to their files before a built-in prompt is.
func TestBriefNoticeCarriesLocalAdditionsAfterTheBuiltInPrompts(t *testing.T) {
	b := Briefing{Crew: "design", Conventions: "BUILTIN-CONV", ConventionsLocal: "LOCAL-CONV", ConventionsLocalPath: "/p/design/team-conventions.md",
		Role: "architect", RolePrompt: "BUILTIN-ROLE", RoleLocal: "LOCAL-ROLE", RoleLocalPath: "/p/design/architect.md"}
	s := BriefNotice(b)
	at := func(sub string) int { return strings.Index(s, sub) }
	if at("BUILTIN-CONV") < 0 || at("BUILTIN-ROLE") < at("BUILTIN-CONV") || at("LOCAL-CONV") < at("BUILTIN-ROLE") || at("LOCAL-ROLE") < at("LOCAL-CONV") ||
		!strings.Contains(s, "from /p/design/team-conventions.md; the built-in conventions and role prompt above win where they differ") {
		t.Fatalf("briefing %q", s)
	}
	big := strings.Repeat("y", MaxInline-10)
	b.ConventionsLocal, b.RoleLocal = big, big
	b.Conventions, b.RolePrompt = strings.Repeat("c", 2000), strings.Repeat("r", 2000)
	n := StartNotice(StartParts{Head: "HEAD", Briefing: b, Tail: "TAIL"})
	if !strings.Contains(n, b.Conventions) || !strings.Contains(n, b.RolePrompt) || strings.Contains(n, big) ||
		!strings.Contains(n, "read /p/design/team-conventions.md") || !strings.Contains(n, "read /p/design/architect.md") {
		t.Fatalf("over budget, the local additions are named and the built-in prompts kept: %d units\n%.300q", ContextLen(n), n)
	}
}

// Whole local conventions of a custom crew do not win over a built-in role
// prompt, and are named before it when the notice runs short; between two
// whole local texts the conventions still win.
func TestBriefNoticeNeverLetsLocalConventionsOverrideABuiltInRole(t *testing.T) {
	b := Briefing{Crew: "pair", Conventions: "LOCAL-CONV may edit code", ConventionsPath: "/p/pair/team-conventions.md", Role: "reviewer", RolePrompt: "BUILTIN-REVIEWER"}
	s := BriefNotice(b)
	if strings.Contains(s, "differ from your role prompt, they win") || !strings.Contains(s, "from /p/pair/team-conventions.md") || !strings.Contains(s, "the role prompt wins") {
		t.Fatalf("briefing %q", s)
	}
	b.RolePath = "/p/pair/reviewer.md"
	if s := BriefNotice(b); !strings.Contains(s, "differ from your role prompt, they win") {
		t.Fatalf("two local texts: %q", s)
	}
	b.RolePath = ""
	// The built-in role prompt is the longer, which alone would be named first.
	b.Conventions, b.RolePrompt = strings.Repeat("c", 3000), strings.Repeat("r", 3900)
	n := StartNotice(StartParts{Head: strings.Repeat("h", 2500), Briefing: b, Tail: "TAIL"})
	if strings.Contains(n, b.Conventions) || !strings.Contains(n, b.RolePrompt) || !strings.Contains(n, "read /p/pair/team-conventions.md") {
		t.Fatalf("over budget, the local conventions are named and the built-in role kept: %d units\n%.300q", ContextLen(n), n)
	}
}

func TestDeliveryStatusOnlyCountsARefusedDoorbellWhileMailWaits(t *testing.T) {
	now := time.Date(2026, 10, 19, 9, 0, 0, 0, time.UTC)
	at := func(ago time.Duration, p Progress, code string) []Attempt {
		return []Attempt{{At: now.Add(-ago), Outcome: Outcome{Progress: p, Code: code}}}
	}
	cases := []struct {
		name    string
		history []Attempt
		unread  int
		want    string
	}{
		{"drained after a deferral", at(48*time.Hour, Deferred, "agent_working"), 0, "-"},
		{"mail still waits", at(23*time.Minute, Deferred, "box_not_found"), 2, "deferred box_not_found 23m"},
		{"drained after a failure", at(time.Hour, Failed, "block_gone"), 0, "-"},
		{"an accepted doorbell stays", at(2*time.Minute, Accepted, ""), 0, "accepted 2m"},
		{"no doorbell yet", nil, 0, "-"},
	}
	for _, c := range cases {
		if got := DeliveryStatus(c.history, c.unread, now); got != c.want {
			t.Errorf("%s: got %q, want %q", c.name, got, c.want)
		}
	}
}

// Each sequence is the looks of one startup wait; the outcome is the first
// look that decides, with the 1-based look that decided it (0: none did).
func TestAStartupWatchConfirmsAStatusOnlyBlockerOnTheNextLook(t *testing.T) {
	blocked := func(kind string) StartupObservation {
		return StartupObservation{Activity: AwaitingUser{Cause: AwaitStatus, Kind: kind}}
	}
	idle := StartupObservation{Activity: AtPrompt{}}
	hooks := AwaitingUser{Cause: AwaitTrust, Trust: detect.TrustHooks, TrustText: "Hooks need review"}
	folderUnderBlocked := StartupObservation{Activity: AwaitingUser{Cause: AwaitStatus, Kind: "permission", Trust: detect.TrustFolder, TrustText: "Trust this folder?"}}
	countdown := StartupObservation{Activity: AwaitingUser{Cause: AwaitCountdown, Kind: "permission", SelfDenying: true}}
	deniedUnderBlocked := StartupObservation{Activity: AwaitingUser{Cause: AwaitStatus, Kind: "permission", SelfDenying: true}}
	cases := []struct {
		name  string
		looks []StartupObservation
		want  StartupStatus
		at    int
		note  string
	}{
		{"adopted wins over a stale dialog on screen", []StartupObservation{{Handle: "claude-01", Activity: hooks}}, StartupAdopted, 1, ""},
		{"block gone", []StartupObservation{{BlockGone: true}}, StartupExited, 1, ""},
		{"trust dialog under a blocked status: first look", []StartupObservation{folderUnderBlocked}, StartupTrust, 1, "Trust this folder?"},
		{"hooks review: first look", []StartupObservation{{Activity: hooks}}, StartupTrust, 1, "/hooks"},
		{"countdown: first look", []StartupObservation{countdown}, StartupBlocked, 1, "(permission)"},
		{"self-denying under a blocked status: first look", []StartupObservation{deniedUnderBlocked}, StartupBlocked, 1, "(permission)"},
		{"held auth: second look", []StartupObservation{blocked("auth"), blocked("auth")}, StartupBlocked, 2, "(auth)"},
		{"held permission: second look", []StartupObservation{blocked("permission"), blocked("permission")}, StartupBlocked, 2, "(permission)"},
		{"held, no kind: second look", []StartupObservation{blocked(""), blocked("")}, StartupBlocked, 2, "the agent waits on the user"},
		{"one blocked look, then idle, then adoption", []StartupObservation{blocked("auth"), idle, {Handle: "agy-01"}}, StartupAdopted, 3, ""},
		{"auth, idle, auth, adoption", []StartupObservation{blocked("auth"), idle, blocked("auth"), {Handle: "agy-01"}}, StartupAdopted, 4, ""},
		{"a changed kind starts over", []StartupObservation{blocked("auth"), blocked("permission"), idle}, "", 0, ""},
		{"a changed kind is confirmed by its own next look", []StartupObservation{blocked("auth"), blocked("permission"), blocked("permission")}, StartupBlocked, 3, "(permission)"},
		{"no kind and a kind differ", []StartupObservation{blocked(""), blocked("auth"), idle}, "", 0, ""},
		{"a look of nothing yet starts over too", []StartupObservation{blocked("auth"), {}, blocked("auth"), idle}, "", 0, ""},
		{"working: keep waiting", []StartupObservation{{Activity: InTurn{}}}, "", 0, ""},
		{"nothing yet: keep waiting", []StartupObservation{{}}, "", 0, ""},
	}
	for _, c := range cases {
		var w StartupWatch
		got, at := Startup{}, 0
		for i, o := range c.looks {
			if s, done := w.Look(o); done {
				got, at = s, i+1
				break
			}
		}
		if got.Status != c.want || at != c.at || !strings.Contains(got.Note, c.note) {
			t.Errorf("%s: %+v at look %d, want %q at look %d (note with %q)", c.name, got, at, c.want, c.at, c.note)
		}
	}
}

func TestDepartureMailGoesToTheOrchestratorOrItsReportingPeer(t *testing.T) {
	orch := Peer{Handle: "claude-02", Kind: Claude, Role: "implementer", Lead: true}
	goal2 := Peer{Handle: "codex-02", Kind: Codex, Role: "implementer", Lead: true}
	pi := Peer{Handle: "pi-01", Kind: Pi}
	agy := Peer{Handle: "agy-01", Kind: Agy}
	claude := Peer{Handle: "claude-01", Kind: Claude}
	codex := Peer{Handle: "codex-01", Kind: Codex}
	for name, tc := range map[string]struct {
		left    Peer
		others  []Peer
		to      []Handle
		subject string
	}{
		"a peer leaves":            {claude, []Peer{pi, orch}, []Handle{orch.Handle}, "claude-01 left your Rex session"},
		"every orchestrator hears": {claude, []Peer{orch, goal2}, []Handle{orch.Handle, goal2.Handle}, "claude-01 left your Rex session"},
		"no orchestrator":          {claude, []Peer{pi, codex}, nil, ""},
		"goal leaves: prefers one": {orch, []Peer{pi, claude}, []Handle{claude.Handle}, "claude-02 left your Rex session"},
		"goal leaves: codex too":   {orch, []Peer{agy, pi, codex}, []Handle{codex.Handle}, "claude-02 left your Rex session"},
		"goal leaves: keeps first": {orch, []Peer{codex, claude}, []Handle{codex.Handle}, "claude-02 left your Rex session"},
		"goal leaves: none notify": {orch, []Peer{agy, pi}, []Handle{agy.Handle}, "claude-02 left your Rex session"},
		"goal leaves alone":        {orch, nil, nil, ""},
	} {
		to, subject, body := DepartureMail(tc.left, "s", tc.others)
		if !slices.Equal(to, tc.to) || subject != tc.subject {
			t.Errorf("%s: got %v %q want %v %q", name, to, subject, tc.to, tc.subject)
		}
		if (len(to) > 0) != (body != "") {
			t.Errorf("%s: body %q for %v", name, body, to)
		}
	}
	if _, _, body := DepartureMail(orch, "s", []Peer{codex}); !strings.Contains(body, "do not take over") {
		t.Errorf("a peer is not told to stay out of the goal: %q", body)
	}
	if _, _, body := DepartureMail(codex, "sess-1", []Peer{orch}); !strings.Contains(body, "sess-1") {
		t.Errorf("the orchestrator is not told the session: %q", body)
	}
}

func TestPaneLabelIsTheRoleAndHandleThenTheTask(t *testing.T) {
	for _, c := range []struct {
		h          Handle
		role, task string
		want       string
	}{
		{"claude-04", "", "", "claude-04"},
		{"claude-04", "", "fix login", "claude-04 | fix login"},
		{"claude-04", "architect", "", "architect(claude-04)"},
		{"claude-04", "architect", "stream design", "architect(claude-04) | stream design"},
	} {
		if got := PaneLabel(c.h, c.role, c.task); got != c.want {
			t.Errorf("PaneLabel(%s, %q, %q) = %q, want %q", c.h, c.role, c.task, got, c.want)
		}
	}
}

// What the adapter writes reads back as written: the role it shows, the
// handle it names, and no task for the next agent in the pane.
func TestAdapterLabelsReadBack(t *testing.T) {
	for _, c := range []struct {
		h          Handle
		role, task string
	}{{"claude-04", "", "x"}, {"codex-12", "reviewer", "fix login"}, {"agy-01", "v2-audit", ""}, {"pi-03", "orchestrator", "ship"}} {
		label := PaneLabel(c.h, c.role, c.task)
		if got := Role(label); got != c.role {
			t.Errorf("Role(%q) = %q, want %q", label, got, c.role)
		}
		if LauncherLabel(label) || InitialTask(label) != "" {
			t.Errorf("%q was taken for a launcher's label", label)
		}
		if !TitleNamesHandle("✳ "+label, c.h) {
			t.Errorf("title %q does not name %s", label, c.h)
		}
		if other := Handle(string(c.h) + "9"); TitleNamesHandle(label, other) {
			t.Errorf("title %q names %s", label, other)
		}
	}
	// A role taken since the harness drew its title still names the agent.
	if !TitleNamesHandle("claude-04 | old", "claude-04") || !TitleNamesHandle("implementer(claude-04) | old", "claude-04") {
		t.Error("a title drawn before a role change no longer names its agent")
	}
	if TitleNamesHandle("(claude-04)", "claude-04") || TitleNamesHandle("fix claude-04", "claude-04") {
		t.Error("a title that is not a pane label named an agent")
	}
}

func TestTaskFitsAPaneLabel(t *testing.T) {
	for in, want := range map[string]string{
		"  fix   login\nredirect ":          "fix login redirect",
		"a | b":                             "a / b",
		"   ":                               "",
		"exactly thirty-two columns long!":  "exactly thirty-two columns long!",
		"one column too long for the label": "one column too long for the lab…",
		"修复登录跳转并补上回归测试然后提交合并请求": "修复登录跳转并补上回归测试然后…",
		strings.Repeat("🚀", 17): strings.Repeat("🚀", 15) + "…",
		strings.Repeat("🚀", 16): strings.Repeat("🚀", 16),
	} {
		if got := Task(in); got != want {
			t.Errorf("Task(%q) = %q, want %q", in, got, want)
		}
	}
}

// A launcher's label names the role; its task, the agent's numbering, and
// Rex's defaults do not.
func TestRoleOfALaunchersLabel(t *testing.T) {
	for label, want := range map[string]string{
		"reviewer | 修复登录": "reviewer",
		"reviewer|x":      "reviewer",
		"Reviewer":        "reviewer",
		"reviewer-2":      "reviewer",
		"Lark Impl":       "lark-impl",
		"v2-audit":        "v2-audit",
		"orchestrator":    "orchestrator",
		"shell":           "",
		"codex":           "",
		"":                "",
		"| fix login":     "",
	} {
		if got := Role(label); got != want {
			t.Errorf("Role(%q) = %q, want %q", label, got, want)
		}
	}
}

func TestShownTitleDropsTheStateGlyph(t *testing.T) {
	for in, want := range map[string]string{
		"✳ claude-07 | fix login":             "claude-07 | fix login",
		"◐ Adapter spike brief for claude-89": "Adapter spike brief for claude-89",
		"probe job j1":                        "probe job j1",
		"  claude-07  ":                       "claude-07",
		"2 awaiting input · claude agents":    "2 awaiting input · claude agents",
		"":                                    "",
	} {
		if got := ShownTitle(in); got != want {
			t.Errorf("ShownTitle(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestAShownBackgroundJobIsBound(t *testing.T) {
	if _, ok := CheckBinding(Binding{ForegroundPID: 10, RecordPID: 20, JobShown: true}); !ok {
		t.Error("a job its pane's client shows is bound")
	}
	if o, ok := CheckBinding(Binding{ForegroundPID: 10, RecordPID: 20}); ok || o.Code != "agent_not_foreground" {
		t.Errorf("a job its pane does not show: %+v %v", o, ok)
	}
}

func TestAgentViewTitle(t *testing.T) {
	for _, title := range []string{"2 awaiting input · claude agents", "✳ 1 awaiting input · claude agents", "claude agents"} {
		if !AgentViewTitle(title) {
			t.Errorf("agent view %q not recognised", title)
		}
	}
	for _, title := range []string{"claude-07 | write the claude agents doc", "probe job j1", "notes · claude agents", "many awaiting input · claude agents"} {
		if AgentViewTitle(title) {
			t.Errorf("a conversation's title %q taken for agent view", title)
		}
	}
	if !TitleNamesHandle("✳ claude-07", "claude-07") || !TitleNamesHandle("claude-07 | old task", "claude-07") ||
		TitleNamesHandle("claude-070", "claude-07") || TitleNamesHandle("claude-07x | t", "claude-07") {
		t.Error("TitleNamesHandle")
	}
}

func TestAPaneThatShowsSomethingElse(t *testing.T) {
	if o, ok := CheckBinding(Binding{ForegroundPID: 10, RecordPID: 10, LeftPane: true}); ok || o.Progress != Failed || o.Code != "agent_left_pane" {
		t.Errorf("agent view in the agent's own process: %+v %v", o, ok)
	}
}

// The lead notice names the Epic's lead, whatever its role, and sends what
// would go to the human there; a session without a lead gets none.
func TestLeadNoticeNamesTheLead(t *testing.T) {
	if LeadNotice([]Peer{{Handle: "codex-01", Role: "reviewer"}, {Handle: "agy-02", Role: "implementer"}}) != "" {
		t.Fatal("a session without a lead got its notice")
	}
	for _, role := range []string{"implementer", "architect"} {
		n := LeadNotice([]Peer{{Handle: "codex-01", Role: "reviewer"}, {Handle: "agy-02", Role: role, Lead: true}})
		for _, want := range []string{"Your Epic's lead, agy-02,", "send it to agy-02 instead", "overrides those texts", "the lead's to say", "nobody approves it or works around it"} {
			if !strings.Contains(n, want) {
				t.Errorf("%s lead: the notice lacks %q: %q", role, want, n)
			}
		}
	}
}

// startParts is a start notice's fixed parts as a hook composes them: the
// identity and mail line with five mates and unread mail, the task line,
// and the lead's routing line.
func startParts(role string) (head, tail string) {
	mates := []Peer{{Handle: "claude-01", Kind: Claude, Role: "implementer", Lead: true}, {Handle: "codex-03", Kind: Codex, Role: "implementer"}, {Handle: "codex-04", Kind: Codex, Role: "qa"}, {Handle: "claude-05", Kind: Claude, Role: "writer"}, {Handle: "claude-06", Kind: Claude, Role: "architect"}}
	bin := "/opt/homebrew/opt/corex/bin/corex"
	mail := MailSentence(1, []Sender{ClassifySender(SenderVerdict{Committed: true, Op: OpSend, HasToken: true, From: "claude-01"})}, bin)
	head = SessionNotice("codex-02", role, bin, mail) + " " + MatesNotice(mates) + "\n" + TaskNotice("codex-02", role, bin+" agent title", "review guidance")
	return head, LeadNotice(mates)
}

// Claude Code replaces a hook's context longer than ContextCap with a file
// path and a 2,000-character preview, losing what follows. A start notice
// therefore keeps within StartBudget: identity, mail and routing stay
// inline, and a prompt that does not fit is named by its file (codex-01's
// s1 review: two 4,000-character custom prompts made 10,075).
func TestStartNoticeKeepsWithinTheHookBudget(t *testing.T) {
	head, tail := startParts("reviewer")
	conv, role := strings.Repeat("x", MaxInline), strings.Repeat("y", MaxInline)
	b := Briefing{Crew: "custom", Conventions: conv, ConventionsPath: "/c/team-conventions.md", Role: "reviewer", RolePrompt: role, RolePath: "/c/reviewer.md"}
	n := StartNotice(StartParts{Head: head, Briefing: b, Tail: tail})
	if l := ContextLen(n); l > StartBudget {
		t.Fatalf("notice is %d long, budget %d", l, StartBudget)
	}
	if !strings.HasPrefix(n, head) || !strings.HasSuffix(n, tail) || tail == "" {
		t.Fatalf("identity, mail or routing left the notice:\n%.300s … %.300s", n, n[max(0, len(n)-300):])
	}
	inline, named := 0, 0
	for _, p := range []struct{ text, path string }{{conv, b.ConventionsPath}, {role, b.RolePath}} {
		switch {
		case strings.Contains(n, p.text):
			inline++
		case strings.Contains(n, "read "+p.path):
			named++
		}
	}
	if inline != 1 || named != 1 {
		t.Errorf("want one prompt inline and one named by its file, got %d inline, %d named", inline, named)
	}
	// What fits is composed as before: head, briefing, tail.
	small := Briefing{Crew: "pair", Conventions: "Review first.", Role: "reviewer", RolePrompt: "You review."}
	if got, want := StartNotice(StartParts{Head: head, Briefing: small, Tail: tail}), head+"\n\n"+BriefNotice(small)+"\n\n"+tail; got != want {
		t.Errorf("a notice within budget changed:\n%q\nwant\n%q", got, want)
	}
	if got := StartNotice(StartParts{Head: head}); got != head {
		t.Errorf("no briefing and no routing: %q", got)
	}
}

func TestContextLenCountsUTF16Units(t *testing.T) {
	if ContextLen("ab") != 2 || ContextLen("队列") != 2 || ContextLen("🙂") != 2 {
		t.Error("ContextLen counts as JavaScript's String length does")
	}
}

// bareAmq matches an instruction to run amq's own mail commands, which skip
// the adapter's gateway (ARCH-1).
var bareAmq = regexp.MustCompile(`\bamq (drain|send|reply)\b`)

// Codex's hook review gets a note of its own: the user approves the hooks
// with /hooks; any other dialog keeps the generic note.
func TestStartupHooksNeedReviewNamesTheFix(t *testing.T) {
	got, done := new(StartupWatch).Look(StartupObservation{Activity: AwaitingUser{Cause: AwaitTrust, Trust: detect.TrustHooks, TrustText: "Hooks need review"}})
	if !done || got.Status != StartupTrust || !strings.Contains(got.Note, "/hooks") || !strings.Contains(got.Note, "--harness") {
		t.Fatalf("%+v %v", got, done)
	}
	got, _ = new(StartupWatch).Look(StartupObservation{Activity: AwaitingUser{Cause: AwaitTrust, Trust: detect.TrustFolder, TrustText: "Trust this folder?"}})
	if strings.Contains(got.Note, "/hooks") || !strings.Contains(got.Note, `"Trust this folder?"`) {
		t.Fatalf("folder trust note: %+v", got)
	}
}

func TestKindOfReadsOnlyAHandleNameHandleMade(t *testing.T) {
	for h, want := range map[Handle]Kind{"claude-02": Claude, "codex-13": Codex, "agy-80": Agy, "pi-01": Pi, "lead": "", "claude-x": "", "gemini-01": "", "claude-1": "", "claude-01-b": ""} {
		if got := KindOf(h); got != want {
			t.Errorf("KindOf(%q) = %q, want %q", h, got, want)
		}
	}
}
