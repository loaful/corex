package app

import (
	"context"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/detect"
	"github.com/loaful/corex/internal/rex"
)

// Black-box regressions of the detection boundary (OWL-37 goal 02). They use
// only entry points whose shape predates internal/detect, so the same file
// replays against the base and fails there at its assertion.

func regressionFixture(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("..", "detect", "testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// A launcher knows the harness it started, so the pane is judged by that
// harness's profile from its first look: a Claude or Codex pane at its empty
// prompt whose transcript quotes a trust dialog is no trust screen.
func TestALaunchedPaneQuotingATrustPhraseIsNoTrustScreen(t *testing.T) {
	for kind, vt := range map[core.Kind]string{
		core.Claude: "synthetic-claude-empty-quoting-trust.ansi",
		core.Codex:  "synthetic-codex-empty-quoting-trust.ansi",
	} {
		term := &agyTerm{fakeTerm: &fakeTerm{}, block: block, vt: regressionFixture(t, vt)}
		e := fixture(t, term.fakeTerm)
		e.Rex, e.RexOn = term, func(string) Terminal { return term }
		if err := unplant(e.Store, "codex"); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 400*time.Millisecond)
		_, s, err := e.AwaitConsult(ctx, ConsultResult{Block: block, Harness: kind})
		cancel()
		if err != nil || s.Status != core.StartupTimeout {
			t.Errorf("%s: startup %+v %v, want a timeout and no trust_screen", kind, s, err)
		}
	}
}

// Real agy captures carry OSC 8 hyperlinks; inside an empty box they are no
// draft, so the doorbell is typed, with or without agy's passive Approve plan.
// Under that banner a draft still defers the doorbell and stays untouched.
func TestAnOSCSequenceInAnEmptyAgyBoxTakesTheDoorbell(t *testing.T) {
	vt := regressionFixture(t, "synthetic-agy-empty-osc8.ansi")
	plan := rex.Status{State: "blocked", Kind: "permission", App: "antigravity", EffectiveApp: "antigravity", Msg: "Approve plan"}
	for name, st := range map[string]rex.Status{
		"idle":                 {State: "idle", App: "antigravity"},
		"passive Approve plan": plan,
	} {
		e, term := agyEnv(t, core.Agy, st, vt, "m1")
		if o := inject(e); o.Progress != core.Accepted || len(term.writes) != 1 {
			t.Errorf("%s: %+v, %d writes; want the doorbell typed", name, o, len(term.writes))
		}
	}
	e, term := agyEnv(t, core.Agy, plan, regressionFixture(t, "rex-agy-draft.ansi"), "m1")
	if o := inject(e); o.Code != core.CodeDraftInBox || len(term.writes) != 0 || len(term.keys) != 0 {
		t.Errorf("passive Approve plan over a draft: %+v, %d writes, keys %v; want the draft left alone", o, len(term.writes), term.keys)
	}
}

// wrapTerm draws its fakeTerm's input box as Claude Code does: a ruled box
// whose text wraps at word boundaries onto indented rows of width cols,
// swallowing the run of spaces it breaks at; a word longer than a row
// starts on a fresh row and is split at the edge.
type wrapTerm struct {
	*fakeTerm
	cols int
}

// wrapWords splits a line into its words, each with the spaces before it.
var wrapWords = regexp.MustCompile(`( *)([^ ]+)`)

func (w *wrapTerm) CaptureVT(ctx context.Context, b string) (string, error) {
	if b != block {
		return w.fakeTerm.CaptureVT(ctx, b)
	}
	w.mu.Lock()
	text := w.box
	w.mu.Unlock()
	var rows []string
	for _, para := range strings.Split(text, "\n") { // a newline the user typed
		row := ""
		for i, m := range wrapWords.FindAllStringSubmatch(para, -1) {
			spaces, word := m[1], m[2]
			switch {
			case i == 0:
				row = spaces + word
			case len(row)+len(spaces)+len(word) > w.cols:
				rows = append(rows, row)
				row = word
			default:
				row += spaces + word
				continue
			}
			for len(row) > w.cols {
				rows = append(rows, row[:w.cols])
				row = row[w.cols:]
			}
		}
		rows = append(rows, row+para[len(strings.TrimRight(para, " ")):]) // trailing spaces typed
	}
	rule := strings.Repeat("─", w.cols+2)
	return "\x1b[38;2;136;136;136m" + rule + "\x1b[0m\n❯ " + strings.Join(rows, "\n  ") + "\n\x1b[38;2;136;136;136m" + rule + "\x1b[0m\n  \x1b[38;2;153;153;153m? for shortcuts\x1b[0m\n", nil
}

func wrapEnv(t *testing.T, box string, submit bool) (Env, *wrapTerm) {
	t.Helper()
	term := &wrapTerm{fakeTerm: &fakeTerm{state: "idle", box: box, submit: submit}, cols: 60}
	e := fixture(t, term.fakeTerm, "m1")
	e.Rex, e.RexOn = term, func(string) Terminal { return term }
	if err := putSeed(e.Store, seed{Handle: "codex", Kind: core.Claude, Server: "unix:///fake.sock", BlockID: block, AgentPID: os.Getpid()}); err != nil {
		t.Fatal(err)
	}
	return e, term
}

// The doorbell is ours only as the renderer wraps it. A doorbell whose
// spacing the user edited (a doubled space, a line broken early where the
// next word fits, a trailing space or newline, a short word split, a newline
// where a narrower box would wrap) is their
// draft: nothing erases it, whether it is a dead attempt's leftover or the
// doorbell just pasted. A doorbell left soft-wrapped in the box, by either
// path and at either width, is ours and erased.
func TestOnlyASoftWrappedDoorbellIsErased(t *testing.T) {
	// A path short enough for form 1 on one row (core.MailSentence).
	left := sentence(1, []core.Sender{core.ClassifySender(core.SenderVerdict{})}, "/opt/hb/corex")
	if !strings.Contains(left, "unread from unverified") {
		t.Fatalf("the edits need form 1: %q", left)
	}
	edits := map[string]struct {
		cols int
		edit func(string) string
	}{
		"a doubled space":    {60, func(s string) string { return strings.Replace(s, "unread from", "unread  from", 1) }},
		"an early break":     {60, func(s string) string { return strings.Replace(s, "AMQ: ", "AMQ:\n", 1) }},
		"a trailing space":   {60, func(s string) string { return s + " " }},
		"a trailing newline": {60, func(s string) string { return s + "\n" }},
		"a short word split": {40, func(s string) string { return strings.Replace(s, "from unverified", "from u\nnverified", 1) }},
		// The genuine row ends exactly at the box's edge; the edit breaks it
		// where a box two cells narrower would.
		"a no-break space for a space": {240, func(s string) string { return strings.Replace(s, "unread from", "unread\u00a0from", 1) }},
		"a newline where a narrower box wraps": {50, func(s string) string {
			return strings.Replace(s, "mail drain --include-body", "mail drain\n--include-body", 1)
		}},
	}
	for name, tc := range edits {
		edit := tc.edit
		edited := edit(left)
		e, term := wrapEnv(t, edited, true)
		term.cols = tc.cols
		if err := e.Store.SetPending(block, left); err != nil {
			t.Fatal(err)
		}
		o := inject(e)
		if o.Code != core.CodeDraftInBox || len(term.keys) != 0 || len(term.writes) != 0 || term.box != edited {
			t.Errorf("a leftover with %s: %+v keys=%v writes=%d box=%q", name, o, term.keys, len(term.writes), term.box)
		}

		e, term = wrapEnv(t, "", false)
		term.cols = tc.cols
		term.wrote = func(string, string) {
			term.mu.Lock()
			term.box = edit(term.box)
			term.mu.Unlock()
		}
		o = inject(e)
		if len(term.keys) != 0 || term.box == "" || o.Progress == core.Accepted {
			t.Errorf("a pasted doorbell the user edited with %s: %+v keys=%v box=%q", name, o, term.keys, term.box)
		}
	}

	for _, cols := range []int{40, 60} {
		e, term := wrapEnv(t, left, true)
		term.cols = cols
		if err := e.Store.SetPending(block, left); err != nil {
			t.Fatal(err)
		}
		if o := inject(e); o.Progress != core.Accepted || strings.Join(term.keys, ",") != "ctrl+u" || len(term.writes) != 1 {
			t.Errorf("a soft-wrapped leftover at %d columns: %+v keys=%v writes=%d", cols, o, term.keys, len(term.writes))
		}

		e, term = wrapEnv(t, "", false)
		term.cols = cols
		if o := inject(e); o.Code != "not_submitted" || strings.Join(term.keys, ",") != "ctrl+u" || term.box != "" {
			t.Errorf("an unsubmitted soft-wrapped doorbell at %d columns: %+v keys=%v box=%q", cols, o, term.keys, term.box)
		}
	}
}

// A doorbell wrapped where the profile cannot tell it from an edit (a word
// too long for a row, which a renderer may start on either row) is not
// provably ours, so nothing erases it; nor is it taken for gone: a
// competing rise to working confirms nothing while it may still sit in the
// box, and its pending record stays.
func TestAnAmbiguouslyWrappedDoorbellIsNeitherErasedNorTakenForGone(t *testing.T) {
	for _, tc := range []struct {
		cols    int
		selfBin string
		rises   bool
	}{
		{30, "/opt/homebrew/opt/corex/bin/corex", true},
		{30, "/opt/homebrew/opt/corex/bin/corex", false},
		// A wrap swallows both spaces of a run in the path (form 4 of
		// core.MailSentence: the path is too long for a sender).
		{24, "/a/b  c/" + strings.Repeat("y", 22), true},
		{24, "/a/b  c/" + strings.Repeat("y", 22), false},
	} {
		rises := tc.rises
		e, term := wrapEnv(t, "", false)
		term.cols = tc.cols
		e.SelfBin = tc.selfBin
		if rises {
			term.wrote = func(string, string) {
				term.mu.Lock()
				term.state = "working"
				term.mu.Unlock()
			}
		}
		o := inject(e)
		vt, _ := term.CaptureVT(context.Background(), block)
		v, err := detect.Evaluate("claude", detect.Input{Captured: true, VT: vt, Doorbell: term.box})
		if err != nil || v.OursInBox || !v.MayHoldDoorbell {
			t.Fatalf("the case needs an ambiguous wrap: %+v %v\n%s", v, err, vt)
		}
		_, pending, err := e.Store.Pending(block)
		if err != nil {
			t.Fatal(err)
		}
		if o.Progress == core.Accepted || o.Code != "not_submitted" || len(term.keys) != 0 || term.box == "" || !pending {
			t.Errorf("%d cols, rise=%v: %+v keys=%v box=%q pending=%v; want not_submitted, nothing erased, pending kept", tc.cols, rises, o, term.keys, term.box, pending)
		}
	}
}

// A blocked status that no rule of the harness's profile explains keeps the
// agent blocked: no doorbell is typed, and the activity projection names
// the rule, unmatched_osc_blocked.
func TestAnUnmatchedBlockedStatusWritesNothingAndNamesItsRule(t *testing.T) {
	f := &fakeTerm{state: "blocked"}
	e := fixture(t, f, "m1")
	if o := inject(e); o.Code != "agent_blocked" || len(f.writes) != 0 || len(f.keys) != 0 {
		t.Errorf("doorbell: %+v writes=%d keys=%v", o, len(f.writes), f.keys)
	}

	e, term := eventsWorld(t)
	term.states = map[string]rex.Status{"block:a": {State: "blocked", Kind: "permission", App: "codex"}}
	out, stop := startStream(t, e, Scope{Kind: ScopeSession, Server: "unix:///fake.sock", SessionID: "session:s"})
	defer stop()
	snap := await(t, out, "the snapshot", func(f map[string]any) bool { return f["type"] == "snapshot" })
	for _, a := range snap["agents"].([]any) {
		if field(a.(map[string]any), "handle") != "codex-reviewer-01" {
			continue
		}
		if field(a.(map[string]any), "activity", "state") != "blocked" || field(a.(map[string]any), "activity", "rule") != "unmatched_osc_blocked" {
			t.Errorf("activity %v, want blocked by unmatched_osc_blocked", field(a.(map[string]any), "activity"))
		}
		return
	}
	t.Fatalf("no codex-reviewer-01 in %v", snap["agents"])
}
