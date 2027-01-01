package crew_test

import (
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/crew"
)

func TestRoutingFirstHarnessMatchesBuiltinRolesOnly(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	lib := crew.Load("")
	first := func(role string) core.Kind {
		r, err := lib.Routing(role)
		if err != nil {
			t.Fatal(err)
		}
		return r.Harnesses[0]
	}
	entries, err := lib.List()
	if err != nil {
		t.Fatal(err)
	}
	var shared []string
	for _, e := range entries {
		if e.Crew == "" {
			shared = e.Roles
			break
		}
	}
	if len(shared) == 0 {
		t.Fatal("missing shared built-in roles")
	}

	codexRoles := []string{"reviewer"}
	for _, r := range codexRoles {
		if !slices.Contains(shared, r) {
			t.Errorf("Codex-default role %q has no built-in roles/%s.md prompt", r, r)
		}
		if got := first(r); got != core.Codex {
			t.Errorf("first harness of %q = %v, want %v", r, got, core.Codex)
		}
	}
	for _, r := range shared {
		want := core.Claude
		switch {
		case slices.Contains(codexRoles, r):
			want = core.Codex
		}
		if got := first(r); got != want {
			t.Errorf("first harness of %q = %v, want %v", r, got, want)
		}
	}
	// Removed orphan role must not exist in built-in roles or carry a special-case harness.
	if slices.Contains(shared, "explorer") {
		t.Error("orphan role explorer should not be in shared built-in roles")
	}
	if got := first("explorer"); got != core.Claude {
		t.Errorf("first harness of explorer = %v, want default %v", got, core.Claude)
	}
}

func TestProbeBeforeAskingRulesPresent(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	lib := crew.Load("")

	arch, ok, err := lib.Role("", "architect")
	if err != nil || !ok {
		t.Fatalf("architect role: ok=%v err=%v", ok, err)
	}
	if !strings.Contains(arch.Text, "safe, self-cleaning probe before proposing or asking") {
		t.Errorf("architect prompt missing probe-before-asking rule: %s", arch.Text)
	}

	design, ok, err := lib.Conventions("design")
	if err != nil || !ok {
		t.Fatalf("design conventions: ok=%v err=%v", ok, err)
	}
	if !strings.Contains(design.Text, "safe, self-cleaning probes outside the repository") {
		t.Errorf("design conventions missing disposable probe allowance: %s", design.Text)
	}
	// The design crew keeps the seal (carrying the brief's Assume: lines), the
	// verbatim broadcast, members mailing only the lead, a debate bounded to
	// one rebuttal round plus one for new facts, the idle-seat drop, and one
	// closing round per frozen snapshot spec.r<N>.md, answered `sign-off r<N>`
	// with a waking reply (never a passive `--labels done` one), and the last
	// snapshot is what is handed back. After a round spec.md changes
	// only for located factual errors, batched per revision, never for a policy
	// dissent, and at most three times; what is still open at the cap is
	// reported as a known defect. A typo or citation nit in a sign-off opens
	// no revision and stops no sign-off (her-personal-lane-redesign r9 handed
	// back "unanimous sign-off not met" over three such nits), and a policy
	// change the Operator asks for is a new draft whose rounds count afresh.
	// It never numbers claims or votes.
	for _, want := range []string{
		"Members mail only the lead",
		"`corex agent summon architect --council --cwd <dir> --grant <file> --kind brainstorm --subject S --body @F`",
		"idle (`rex block call -b <block> program_status`)",
		"The lead writes and holds its own proposal",
		"with the brief's `Assume:` lines, to every member",
		"each relayed verbatim",
		"one rebuttal round, and one more only when a seat brings a new `file:line` or probe fact",
		"a split on policy or risk stays a split",
		"One closing round",
		"round N freezes `spec.md` as `spec.r<N>.md`, never edited after",
		"each replies, with no `--labels done`",
		"`sign-off r<N>` or a dissent of at most five lines naming `r<N>`",
		"Hand back the last snapshot as `spec.md`",
		"The report includes every dissent verbatim",
		"if it idles again, the lead drops it",
		"One closing round on the draft and one after each revision",
		"only to fix a located factual error, never for a policy dissent",
		"each revision fixes every one then known",
		"After three revisions `spec.md` is final",
		"each factual error still open, verbatim, as a known defect",
		"A nit (typo, stale `file:line`) opens no revision and blocks no sign-off; the report lists it.",
		"An Operator's policy change restarts the count as a new draft.",
	} {
		if !strings.Contains(design.Text, want) {
			t.Errorf("design conventions lack %q: %s", want, design.Text)
		}
	}
	for _, gone := range []string{"C1", "ledger", "Ledger", "third", "Vote", "vote", "once at most", "sha256"} {
		if strings.Contains(design.Text, gone) {
			t.Errorf("design conventions still have %q", gone)
		}
	}
	// F15: a member's `nmem t` search during the seal surfaced the lead's
	// unsent proposal from a live session summary.
	if !strings.Contains(design.Text, "until then nobody searches session transcripts (`nmem t`, `rex-history`, transcript files)") {
		t.Errorf("design conventions do not seal session transcripts before the broadcast: %s", design.Text)
	}
}

// Opt 4 (§5.4): the personal prompt owns the crew choice; a design Epic's
// lead chairs and drafts outside the repository; every built-in prompt
// teaches v:2 commands only.
func TestCrewSelectionAndLeadRules(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	lib := crew.Load("")
	role := func(r string) string {
		p, ok, err := lib.Role("", r)
		if err != nil || !ok {
			t.Fatalf("role %s: %v %v", r, ok, err)
		}
		return p.Text
	}
	personal, arch := role("personal"), role("architect")
	for _, want := range []string{"`--crew design`", "no `--crew`", "skill `run-goal`", "You own the crew choice", "the Hub's standing instruction"} {
		if !strings.Contains(personal, want) {
			t.Errorf("personal prompt lacks %q", want)
		}
	}
	// run-goal owns the Slice count; reading an Epic's diffs is no one-way
	// door; closing defers to the Hub's standing instruction.
	for _, gone := range []string{"at most 3", "read an Epic's code or diffs", "Never close one on your own"} {
		if strings.Contains(personal, gone) {
			t.Errorf("personal prompt still says %q", gone)
		}
	}
	if !strings.Contains(personal, "reading an Epic's code and diffs") {
		t.Errorf("personal prompt does not let it read an Epic's code and diffs")
	}
	// The implementer points at run-goal instead of restating its git
	// procedure, and an implementer running run-goal (an Epic's lead, which
	// gets this prompt too) is not held to the standalone working-tree
	// review loop.
	impl := role("implementer")
	if strings.Contains(strings.ToLower(impl), "submodule") || strings.Contains(impl, "a lead running a goal does") || strings.Contains(impl, "Cut a new branch") ||
		!strings.Contains(impl, "run-goal sets how you cut branches, commit, get reviewed, and hand back; the review loop below is for work outside it") {
		t.Errorf("implementer prompt restates or contradicts run-goal:\n%s", impl)
	}
	for _, want := range []string{"`corex agent summon architect --council --cwd <dir> --grant <grant file> --kind brainstorm", "outside the target repository", "`lint_goal.py`", "`corex epic handback @<report> --artifact"} {
		if !strings.Contains(arch, want) {
			t.Errorf("architect prompt lacks %q", want)
		}
	}
	entries, err := lib.List()
	if err != nil {
		t.Fatal(err)
	}
	v1 := regexp.MustCompile(`corex (who|env|title|join|crews|summon|await|retire|collect|send|reply|read|drain|thread|trace|dlq|list|link|unlink|view|hand-back|notify-personal|events|panel)\b|epic "|sol` + `-loop`)
	for _, e := range entries {
		texts := []string{}
		for _, r := range e.Roles {
			p, _, _ := lib.Role(e.Crew, r)
			texts = append(texts, p.Text)
		}
		if e.Conventions {
			c, _, _ := lib.Conventions(e.Crew)
			texts = append(texts, c.Text)
		}
		for _, txt := range texts {
			if m := v1.FindAllString(txt, -1); len(m) > 0 {
				t.Errorf("crew %q teaches v1 forms %v", e.Crew, m)
			}
		}
	}
}

// The reviewer advises inside the brief's Assume: lines, groups shared
// structural root causes in the same round, and tags each finding's proof;
// the implementer rules on each finding with the shared vocabulary under a
// 3-round circuit breaker (implicit state-machine zoom-out after round 2,
// hard stop after round 3).
func TestReviewProtocolInBuiltinRoles(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	lib := crew.Load("")

	rev, ok, err := lib.Role("", "reviewer")
	if err != nil || !ok {
		t.Fatalf("reviewer role: ok=%v err=%v", ok, err)
	}
	for _, want := range []string{
		"whoever asked rules on each finding",
		"Grade inside the brief's `Assume:` lines",
		"VERDICT: CLEAN | FINDINGS",
		"[executed|reproduced|located|speculative]",
		"Group two or more findings sharing one implicit state machine or wrong boundary as one structural root cause in the same round",
		"`<last reviewed tip>..<new tip>` and open ids only",
		"Accept a rejection backed by counter-evidence, an `Assume:` line, or a `cost` naming who would hit it",
		"unless executed evidence, old or new, proves data loss, a security hole, or a broken main path on a reachable path within `Assume:`: that stays `still open`",
	} {
		if !strings.Contains(rev.Text, want) {
			t.Errorf("reviewer prompt lacks %q", want)
		}
	}
	for _, gone := range []string{"APPROVE", "CHANGES", "wontfix", "however rare"} {
		if strings.Contains(rev.Text, gone) {
			t.Errorf("reviewer prompt still has %q", gone)
		}
	}

	impl, ok, err := lib.Role("", "implementer")
	if err != nil || !ok {
		t.Fatalf("implementer role: ok=%v err=%v", ok, err)
	}
	for _, want := range []string{
		"A finding is a claim to check, not an order",
		"`rejected[disproved|baseline|scope|cost]`",
		"Fix what someone will hit in real use, and always data loss, a security hole, or a broken main path",
		"a `cost` naming who would hit it",
		"extract the implicit state machine, reshape cleanly (no shim or dual path), and send round 3 (final)",
		"Never open round 4",
	} {
		if !strings.Contains(impl.Text, want) {
			t.Errorf("implementer prompt lacks %q", want)
		}
	}
	if strings.Contains(impl.Text, "wontfix") {
		t.Error("implementer prompt still has the wontfix vocabulary")
	}
}

// Design seats must not cap or compress proposals/rebuttals to dodge
// the 16 KiB read-side inline preview, and combined council broadcasts over
// 256 KiB fall back to one verbatim message per seat on the same --thread.
func TestDesignConventionsPayloadRules(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	lib := crew.Load("")

	design, ok, err := lib.Conventions("design")
	if err != nil || !ok {
		t.Fatalf("design conventions: ok=%v err=%v", ok, err)
	}
	if len(design.Text) > 3000 {
		t.Errorf("design conventions exceed 3000-byte prompt budget: %d bytes", len(design.Text))
	}
	for _, want := range []string{
		"Never cap or compress proposals or rebuttals: the 16 KiB read preview is lossless (`mail` guide)",
		"each relayed verbatim in one message (past 256 KiB, one per seat on that thread, subject `Broadcast 1/3`); seats debate only after every part arrives",
	} {
		if !strings.Contains(design.Text, want) {
			t.Errorf("design conventions lack %q:\n%s", want, design.Text)
		}
	}
}

// The report stays far under the 256 KiB artifact cap: every dissent
// verbatim, the decision, contested splits, and a round table citing seat,
// message ID, and verdict; proposals and rebuttals stay in the thread, and
// `epic handback --artifact` records digests.
func TestDesignConventionsConciseReport(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	design, ok, err := crew.Load("").Conventions("design")
	if err != nil || !ok {
		t.Fatalf("design conventions: ok=%v err=%v", ok, err)
	}
	for _, want := range []string{
		"7. Report. The report includes every dissent verbatim, plus the decision, contested splits, and a per-round table of seat, message ID, and verdict",
		"It never inlines proposals, rebuttals (the thread keeps them), or digests (`epic handback` records them)",
	} {
		if !strings.Contains(design.Text, want) {
			t.Errorf("design conventions lack %q:\n%s", want, design.Text)
		}
	}
}

// Design leads must keep council seats alive after handback (no
// corex agent retire) and in revision rounds mail live seats or resume
// departed ones by handle rather than re-running --council/--cwd.
func TestDesignConventionsSeatRetentionAndResumeRules(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	lib := crew.Load("")

	design, ok, err := lib.Conventions("design")
	if err != nil || !ok {
		t.Fatalf("design conventions: ok=%v err=%v", ok, err)
	}
	if len(design.Text) > 3000 {
		t.Errorf("design conventions exceed 3000-byte prompt budget: %d bytes", len(design.Text))
	}
	for _, want := range []string{
		"Keep council seats alive after handback until `epic close` (no `corex agent retire`)",
		"in revision rounds mail live seats or resume departed ones by handle (`corex agent summon <handle>`, never `--council` or `--cwd`)",
	} {
		if !strings.Contains(design.Text, want) {
			t.Errorf("design conventions lack %q:\n%s", want, design.Text)
		}
	}

	arch, ok, err := lib.Role("", "architect")
	if err != nil || !ok {
		t.Fatalf("architect role: ok=%v err=%v", ok, err)
	}
	if len(arch.Text) > 3000 {
		t.Errorf("architect prompt exceeds 3000-byte budget: %d bytes", len(arch.Text))
	}
	if !strings.Contains(arch.Text, "Keep council seats alive after handback (no `corex agent retire`); in revision rounds mail live seats or resume departed ones by handle.") {
		t.Errorf("architect prompt lacks post-handback seat retention rule:\n%s", arch.Text)
	}
}

// Operators (personal) and Coordinators may close stopped, wedged (turn_error),
// or superseded Epics directly (including --force after checking epic diff),
// stay strictly under the 3,000-byte prompt cap, and preserve user-word gates
// on hub take --force and epic materialize --replace.
func TestOperatorAndCoordinatorCloseForcePolicyAndBudget(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	lib := crew.Load("")

	for _, role := range []string{"personal", "coordinator"} {
		p, ok, err := lib.Role("", role)
		if err != nil || !ok {
			t.Fatalf("%s role: ok=%v err=%v", role, ok, err)
		}
		if len(p.Text) >= 3000 {
			t.Errorf("%s prompt is %d bytes, must stay strictly under 3000", role, len(p.Text))
		}
		if strings.Contains(p.Text, "If an agent works or holds mail, say which; `--force` only on the user's word.") {
			t.Errorf("%s prompt still blocks epic close --force behind separate user confirmation:\n%s", role, p.Text)
		}
		for _, want := range []string{
			"Once closing is authorized",
			"stopped, wedged (`turn_error`), or superseded Epics",
			"`--force`",
			"`epic diff`",
			"kept slots stay on `epic list`",
		} {
			if !strings.Contains(p.Text, want) {
				t.Errorf("%s prompt lacks %q:\n%s", role, want, p.Text)
			}
		}
	}

	personal, _, _ := lib.Role("", "personal")
	for _, want := range []string{
		"`hub take` lists waiting Epics with no live owner; `hub take <session_id>` takes one, with its report and contract; `--force` (a live owner's) only on the user's word.",
		"(`--replace` only on the user's word)",
	} {
		if !strings.Contains(personal.Text, want) {
			t.Errorf("personal prompt lost preserved user-word gate %q:\n%s", want, personal.Text)
		}
	}
}
