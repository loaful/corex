package detect

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func fixture(t testing.TB, name string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", name+".ansi"))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// judge evaluates a captured vt for kind, failing the test on a lookup error.
func judge(t testing.TB, kind, vt string, doorbell ...string) Verdict {
	t.Helper()
	in := Input{Captured: true, VT: vt}
	if len(doorbell) > 0 {
		in.Doorbell = doorbell[0]
	}
	v, err := Evaluate(kind, in)
	if err != nil {
		t.Fatal(err)
	}
	return v
}

func boxOf(t testing.TB, kind, vt string) Box {
	t.Helper()
	return judge(t, kind, vt).Box
}

// rowsOf is the text on each row of kind's box in vt.
func rowsOf(t testing.TB, kind, vt string) []string {
	t.Helper()
	p, err := lookup(kind)
	if err != nil {
		t.Fatal(err)
	}
	lines := decode(vt)
	b, ok := p.inputBox(look{lines: lines, plain: plainLines(lines)})
	if !ok {
		t.Fatalf("no %s box", kind)
	}
	var rows []string
	for _, r := range p.textRows(b) {
		rows = append(rows, r.text)
	}
	return rows
}

// oursUnder reports whether kind's box on vt holds text as a renderer
// wrapping by w would lay it out.
func oursUnder(t testing.TB, kind, vt, text string, w wrapModel) bool {
	t.Helper()
	p, err := lookup(kind)
	if err != nil {
		t.Fatal(err)
	}
	lines := decode(vt)
	b, ok := p.inputBox(look{lines: lines, plain: plainLines(lines)})
	if !ok {
		t.Fatalf("no %s box", kind)
	}
	return softWrapped(p.textRows(b), b.width, text, w)
}

// Renderers whose geometry is known: they fill a row to the box's edge, and
// start a word too long for a row on a fresh row (fresh) or on the row it
// reaches (fill).
var (
	fresh = wrapModel{fills: []bool{false}}
	fill  = wrapModel{fills: []bool{true}}
)

// holds reports whether kind's box on vt holds exactly text.
func holds(t testing.TB, kind, vt, text string) bool {
	t.Helper()
	return judge(t, kind, vt, text).OursInBox
}

func TestEverySupportedKindTellsAnEmptyBoxFromADraft(t *testing.T) {
	for _, kind := range []string{"claude", "codex", "pi"} {
		if got := boxOf(t, kind, fixture(t, kind+"-empty")); got != BoxEmpty {
			t.Errorf("%s empty: got %v", kind, got)
		}
		if got := boxOf(t, kind, fixture(t, kind+"-draft")); got != BoxDraft {
			t.Errorf("%s draft: got %v", kind, got)
		}
	}
	if got := boxOf(t, "claude", fixture(t, "claude-empty-after-turn")); got != BoxEmpty {
		t.Errorf("claude-empty-after-turn: got %v", got)
	}
}

// Claude keeps its input box while working: the dim "Press up to edit queued
// messages" hint is not a draft, text the user types meanwhile is.
func TestClaudeWhileWorking(t *testing.T) {
	for name, want := range map[string]Box{
		"claude-working":        BoxEmpty,
		"claude-working-queued": BoxEmpty,
		"claude-working-draft":  BoxDraft,
	} {
		if got := boxOf(t, "claude", fixture(t, name)); got != want {
			t.Errorf("%s: got %v want %v", name, got, want)
		}
	}
}

func TestAScreenWithoutItsBoxIsMissing(t *testing.T) {
	if got := boxOf(t, "claude", "some output\nno box here\n"); got != BoxMissing {
		t.Errorf("no box: got %v", got)
	}
	if got := boxOf(t, "codex", fixture(t, "claude-empty")); got != BoxMissing {
		t.Errorf("wrong kind layout: got %v", got)
	}
	// An unsupported harness's layout (kept only as negative input) is no
	// supported harness's box.
	for _, kind := range []string{"claude", "codex", "agy"} {
		if got := boxOf(t, kind, fixture(t, "negative-opencode-empty")); got != BoxMissing {
			t.Errorf("%s on an OpenCode screen: got %v", kind, got)
		}
	}
}

func TestAnUnknownHarnessAuthorizesNothing(t *testing.T) {
	v, err := Evaluate("copilot", Input{Captured: true, VT: fixture(t, "claude-empty")})
	if err == nil || v.Box != BoxMissing {
		t.Fatalf("unknown harness: %+v %v, want an error and no box", v, err)
	}
	v, err = Evaluate("", Input{Captured: true, VT: fixture(t, "claude-empty")})
	if err != nil || v.Box != BoxMissing || v.Dialog.Kind != DialogNone || v.RuleID != RuleUnidentified {
		t.Fatalf("unidentified harness: %+v %v, want no box, no dialog", v, err)
	}
}

func TestMenusAndMultiLineDraftsCountAsTyped(t *testing.T) {
	rule := strings.Repeat("─", 40)
	for name, tc := range map[string]struct {
		kind, screen string
		want         Box
	}{
		// Codex's trust menu uses the same `›` for its selection.
		"codex menu":  {"codex", "  Do you trust the contents of this directory?\n\x1b[1m›\x1b[0m 1. Yes, continue\n  2. No, quit\n", BoxDraft},
		"multi-line":  {"claude", rule + "\n❯ \n  second line typed\n" + rule + "\n", BoxDraft},
		"placeholder": {"claude", rule + "\n❯ \x1b[2mTry \"fix lint\"\x1b[0m\n" + rule + "\n", BoxEmpty},
		// A transcript line with `❯` that is not under a rule is not the box.
		"transcript": {"claude", "❯ an earlier prompt\n\n" + rule + "\n❯ \n" + rule + "\n", BoxEmpty},
		// A typed character under the harness cursor is text; a cursor on a
		// dim placeholder is not.
		"cursor on text":        {"pi", rule + "\n\x1b[7mx\x1b[0m   \n" + rule + "\n", BoxDraft},
		"cursor on placeholder": {"claude", rule + "\n❯ \x1b[7mT\x1b[0m\x1b[2mry \"fix lint\"\x1b[0m\n" + rule + "\n", BoxEmpty},
	} {
		if got := boxOf(t, tc.kind, tc.screen); got != tc.want {
			t.Errorf("%s: got %v want %v", name, got, tc.want)
		}
	}
}

// Claude Code paints a prompt suggestion (est9 keeps them on) in the box
// without dim: `\x1b[0m` then its theme's secondary text color, the ink of
// the footer's hints (live on claude-02/03, Claude Code 2.1.351). That ink
// is the harness's under any theme and in any language; text typed in the
// default foreground, or in an ink the footer does not use, is a draft.
func TestClaudePromptSuggestionIsHintInk(t *testing.T) {
	rule := strings.Repeat("─", 40)
	gray := "\x1b[38;2;95;95;95m"
	footer := "  \x1b[0m\x1b[38;2;255;107;128m⏵⏵ bypass permissions on\x1b[0m" + gray + " (shift+tab to cycle)\x1b[0m\n"
	screen := func(box, under string) string { return rule + "\n" + box + "\n" + rule + "\n" + under }
	ghost := "❯ \x1b[0m" + gray + "继续\x1b[0m"
	for name, tc := range map[string]struct {
		screen string
		want   Box
		rows   []string
	}{
		"ghost over the footer's ink":   {screen(ghost, footer), BoxEmpty, []string{""}},
		"light theme ghost":             {screen("❯ \x1b[0m\x1b[38;2;102;102;102mrun the tests\x1b[0m", "  \x1b[38;2;102;102;102m? for shortcuts\x1b[0m\n"), BoxEmpty, []string{""}},
		"256-color ghost":               {screen("❯ \x1b[38;5;244mcommit this\x1b[0m", "  \x1b[38;5;244m? for shortcuts\x1b[0m\n"), BoxEmpty, []string{""}},
		"ghost with no footer to place": {screen(ghost, ""), BoxDraft, []string{"继续"}},
		"ghost in an ink not below":     {screen(ghost, "  \x1b[38;2;153;153;153m? for shortcuts\x1b[0m\n"), BoxDraft, []string{"继续"}},
		"typed text over the footer":    {screen("❯ 继续", footer), BoxDraft, []string{"继续"}},
		"typed text, then a ghost":      {screen("❯ fix the\x1b[0m"+gray+" failing test\x1b[0m", footer), BoxDraft, []string{"fix the"}},
		"typed text in another ink":     {screen("❯ \x1b[38;2;220;220;220mfix lint\x1b[0m", footer), BoxDraft, []string{"fix lint"}},
	} {
		if got := boxOf(t, "claude", tc.screen); got != tc.want {
			t.Errorf("%s: got %v want %v", name, got, tc.want)
		}
		if got := rowsOf(t, "claude", tc.screen); !slices.Equal(got, tc.rows) {
			t.Errorf("%s: rows %q, want %q", name, got, tc.rows)
		}
	}
	// The doorbell is written over a ghost, and refused over a draft.
	doorbell := "AMQ: 1 unread from claude-01. Run corex mail drain --include-body"
	if v := judge(t, "claude", screen(ghost, footer), doorbell); v.Box != BoxEmpty || v.MayHoldDoorbell {
		t.Errorf("a ghost suggestion: %+v", v)
	}
	if v := judge(t, "claude", screen("❯ "+doorbell, footer), doorbell); v.Box != BoxDraft || !v.OursInBox {
		t.Errorf("our doorbell over the footer: %+v", v)
	}
}

// Claude Code shows the session title in the input box's top border
// (`──── <title> ─`). The box is still found, so a draft there is seen.
func TestClaudeBoxWithATitledBorder(t *testing.T) {
	rule := strings.Repeat("─", 60)
	top := "\x1b[38;2;136;136;136m" + rule + " Herdr-projects 项目探索 ─\x1b[0m"
	screen := func(box string) string {
		return "✶ Batting yarn… (51s)\n\n" + top + "\n" + box + "\n" + rule + "\n  status line\n"
	}
	for name, tc := range map[string]struct {
		box  string
		want Box
	}{
		"queued hint": {"❯ \x1b[2mPress up to edit queued messages\x1b[0m", BoxEmpty},
		"empty":       {"❯ ", BoxEmpty},
		"cjk draft":   {"❯ 你好", BoxDraft},
		"draft":       {"❯ amq 的 config 里:", BoxDraft},
	} {
		if got := boxOf(t, "claude", screen(tc.box)); got != tc.want {
			t.Errorf("%s: got %v want %v", name, got, tc.want)
		}
	}
	// A transcript line that only starts with dashes is not the border.
	if got := boxOf(t, "claude", "── note\n❯ old prompt\n"+rule+"\n"); got != BoxMissing {
		t.Errorf("short dash line taken as a border: %v", got)
	}
	if got := boxOf(t, "claude", "──────────── note\n❯ old prompt\n"+rule+"\n"); got != BoxMissing {
		t.Errorf("uncapped dash line taken as a border: %v", got)
	}
}

// On a narrow phone pane (e.g. 54 cols >= TinyColumns), Claude Code's prompt
// border leaves 0..9 leading `─` before the padded session title and closes
// the right edge with ` ─`, while the bottom edge stays a plain rule.
func TestClaudeNarrowTitledBorder(t *testing.T) {
	rule54 := strings.Repeat("─", 54)
	// Exact SGR and NBSP layout emitted by `rex capture --format=vt` on a
	// 54-column phone pane when the adapter's title fills the top border (F=0).
	phoneTop := "\x1b[0m\x1b[38;2;138;138;138m orchestrator(claude-03) | [rex-amq-adapter] v0.13.… ─\x1b[0m"
	phoneBottom := "\x1b[0m\x1b[38;2;138;138;138m" + rule54 + "\x1b[0m"
	phoneStatus := "\x1b[2C\x1b[0m\x1b[38;5;14mrex-amq-adapter\x1b[0m\n"
	// Verbatim 54-col live phone capture (`rex capture --trim`) from claude-03.
	livePhoneCap := "⏺ 现在 pane 是 54 列宽，正好落在 agy 说的 40–59\n" +
		"  列区间里。再抓输入框那几行：\n" +
		"  ● Bash(eval \"$(/opt/homebrew/opt/rex-amq-adapter…)\n\n" +
		"✳ Finding a sunbeam… (16s · thought for 1s)\n" +
		"⚠ 这里值得改 · 报告里的编号和证据文件的编号对不…  [-]\n" +
		"1: 看看完整   2: 追问   3: 忽略\n" +
		"✦ 顺便懂一点 · 每个被拉起的 peer 都是一个独立的…\n" +
		"4: 看看解释   5: 我懂了   6: 追问   7: 忽略\n\n" +
		" orchestrator(claude-03) | [rex-amq-adapter] v0.13.… ─\n" +
		"❯ 握\n" +
		rule54 + "\n" +
		"  rex-amq-adapter (main*) | Opus 5.5 | eff high | w…\n" +
		"  ⏵⏵ bypass permissions on (shift+tab to cycle)\n"

	if got := boxOf(t, "claude", livePhoneCap); got != BoxDraft || !holds(t, "claude", livePhoneCap, "握") {
		t.Fatalf("live 54-col phone capture with draft: got %v, holds=%v", got, holds(t, "claude", livePhoneCap, "握"))
	}
	if got := boxOf(t, "claude", strings.Replace(livePhoneCap, "❯ 握", "❯ ", 1)); got != BoxEmpty {
		t.Fatalf("live 54-col phone capture when idle: got %v, want empty", got)
	}

	cases := []struct {
		name string
		kind string
		vt   string
		want Box
	}{
		{"54-col F=0 phone VT empty", "claude", "✶ Churned…\n\n" + phoneTop + "\n\x1b[0m\x1b[38;2;102;102;102m❯ \x1b[0m\n" + phoneBottom + "\n" + phoneStatus, BoxEmpty},
		{"54-col F=0 phone VT draft", "claude", phoneTop + "\n\x1b[0m\x1b[38;2;102;102;102m❯ \x1b[0mhalf typed on phone\n" + phoneBottom + "\n" + phoneStatus, BoxDraft},
		{"54-col F=0 unstyled CSI 1C spaces", "claude", "\x1b[1Corchestrator(claude-03)\x1b[1C|\x1b[1C[rex-amq-adapter]\x1b[1Cv0.13.…\x1b[1C─\n❯ \n" + rule54 + "\n", BoxEmpty},
		{"54-col F=1 CJK title truncation", "claude", "─ orchestrator(claude-03) | [rex-amq-adapter] 项目探索… ─\n❯ \n" + rule54 + "\n", BoxEmpty},
		{"62-col F=9 boundary", "claude", strings.Repeat("─", 9) + " orchestrator(claude-03) | [rex-amq-adapter] v0.13.0 ─\n❯ \n" + strings.Repeat("─", 62) + "\n", BoxEmpty},
		{"40-col TinyColumns floor", "claude", " orchestrator(claude-03) | [rex-amq-… ─\n❯ \n" + strings.Repeat("─", 40) + "\n", BoxEmpty},
		{"30-col narrowest titled box", "claude", " orchestrator(claude-03) | … ─\n❯ draft\n" + strings.Repeat("─", 30) + "\n", BoxDraft},
		{"Ink start-aligned borderText", "claude", "─── dim hint ─────────────────────────────────────────\n❯ \n" + rule54 + "\n", BoxEmpty},
		{"multiline draft with space-dash or leading dashes inside box", "claude", phoneTop + "\n❯ first line\n  second line ─\n──────────── not a bottom rule\n" + phoneBottom + "\n", BoxDraft},
		{"2-space indented transcript line ending in space-dash is not a border", "claude", "  assistant prose ending with ─\n❯ old prompt\n" + rule54 + "\n", BoxMissing},
		{"Claude Insight banner is not a border", "claude", "★ Insight ─────────────────────────────────────\n❯ old prompt\n" + rule54 + "\n", BoxMissing},
		{"markdown hash rule is not a border", "claude", "# ─── Write your reply below ──────────────────\n❯ old prompt\n" + rule54 + "\n", BoxMissing},
		{"agy blockquote under prose ending in space-dash is not a box", "agy", " prose ending with ─\n> quoted line\n" + rule54 + "\n", BoxMissing},
	}
	for _, c := range cases {
		if got := boxOf(t, c.kind, c.vt); got != c.want {
			t.Errorf("%s: got %v, want %v", c.name, got, c.want)
		}
	}
	if rows := rowsOf(t, "claude", phoneTop+"\n❯ first line\n  second line ─\n──────────── not a bottom rule\n"+phoneBottom+"\n"); !slices.Equal(rows, []string{"first line", "second line ─", "──────────── not a bottom rule"}) {
		t.Fatalf("multiline draft ending with ` ─` or leading `─`s truncated the box early: %q", rows)
	}
	// Default/zero CUF advances one space; private CSI sequences ending in C
	// emit no phantom space and huge counts stay bounded.
	if got := boxOf(t, "claude", "\x1b[Corchestrator(claude-03) | [rex-amq-adapter] v0.13.…\x1b[0C─\n❯ \n"+rule54+"\n"); got != BoxEmpty {
		t.Errorf("default/zero CUF titled border: got %v, want empty", got)
	}
	if got := boxOf(t, "claude", "\x1b[?25C★ Insight ────────────────────────── ─\n❯ old\n"+rule54+"\n"); got != BoxMissing {
		t.Errorf("private CSI ?C injected phantom leading space: got %v, want missing", got)
	}
	if got := boxOf(t, "claude", " orchestrator(claude-03) | [rex-amq-adapter] v0.13.… ─\n❯ \x1b[999999C\n"+rule54+"\n"); got != BoxEmpty {
		t.Errorf("clamped CUF inside empty box: got %v, want empty", got)
	}
}

// Rex's VT capture carries the same SGR styling the recognizers read.
func TestRexCapturesClassify(t *testing.T) {
	for _, c := range []struct {
		kind, file string
		want       Box
	}{
		{"claude", "rex-claude-empty", BoxEmpty},
		{"claude", "rex-claude-draft", BoxDraft},
		{"claude", "rex-claude-question", BoxMissing},
		{"codex", "rex-codex-empty", BoxEmpty},
		{"codex", "rex-codex-cleared", BoxEmpty},
	} {
		if got := boxOf(t, c.kind, fixture(t, c.file)); got != c.want {
			t.Errorf("%s %s: got %v, want %v", c.kind, c.file, got, c.want)
		}
	}
}

func TestOursInBoxComparesOnlyTheBox(t *testing.T) {
	draft := fixture(t, "rex-claude-draft")
	if !holds(t, "claude", draft, "half typed draft") {
		t.Fatal("the draft in the box must match")
	}
	if holds(t, "claude", draft, "half typed") {
		t.Fatal("a prefix is not the box's content")
	}
	// The empty capture's transcript contains earlier prompts; none is in the box.
	if holds(t, "claude", fixture(t, "rex-claude-empty"), "Reply with exactly the word PONG1 and nothing else.") {
		t.Fatal("text in the transcript must not match an empty box")
	}
	if v := judge(t, "claude", draft); v.OursInBox {
		t.Fatal("no expected doorbell matched")
	}
}

// Codex wraps long input onto indented rows; the box spans them, so a
// doorbell left in a narrow pane is still recognized as exactly ours.
func TestCodexWrappedBox(t *testing.T) {
	wrapped := fixture(t, "rex-codex-wrapped-draft")
	text := `AMQ doorbell: 2 unread message(s) for codex-2. Run eval "$(/Users/dev1/EstProjects/rex-amq-adapter/bin/rex-amq-adapter env)" && amq drain --include-body and act on them.`
	if got := boxOf(t, "codex", wrapped); got != BoxDraft {
		t.Fatalf("wrapped draft: got %v", got)
	}
	if !holds(t, "codex", wrapped, text) {
		t.Fatal("the wrapped box must hold the whole doorbell")
	}
	if holds(t, "codex", wrapped, text[:60]) {
		t.Fatal("only the first row matched: continuation rows were dropped")
	}
	// Codex paints typed text and its padding alike: a no-break space typed
	// at the end is still the user's.
	nbsp := strings.Replace(wrapped, "act on them. ", "act on them.\u00a0", 1)
	if nbsp == wrapped {
		t.Fatal("the capture no longer has a space after the doorbell")
	}
	if holds(t, "codex", nbsp, text) {
		t.Fatal("a no-break space typed after the doorbell read as padding")
	}
}

// The doorbell is ours only as the renderer lays it out. Under a renderer
// whose geometry is known, only its own layout is ours; under agy's
// profile, which has not measured how far short of the edge its renderer
// stops a row or where it starts a word too long for a row, a layout is
// ours only when every geometry the capture leaves open draws it the same.
// Spacing the user changed, or a line they broke, is never ours (S7).
func TestOnlySoftWrapsKeepTheDoorbellOurs(t *testing.T) {
	// A 30-column box: rows of text start at column 2.
	rule := strings.Repeat("─", 30)
	box := func(rows ...string) string { return rule + "\n> " + strings.Join(rows, "\n  ") + "\n" + rule + "\n" }
	wide := strings.Repeat("─", 60)
	one := func(row string) string { return wide + "\n> " + row + "\n" + wide + "\n" }
	const doorbell = "AMQ doorbell: 1 unread message(s) for agy-01"
	// Its first row fills the box to the edge.
	const exact = "AMQ doorbell: 1 unread msgs, for agy-01"
	// Its path is longer than a row (28 cells), so a renderer splits it.
	const long = "AMQ doorbell: 1 unread, do /opt/homebrew/opt/rex-amq-adapter/bin/x now"
	for _, tc := range []struct {
		name, vt, doorbell      string
		fresh, fill, unmeasured bool
		// broken: the rows are the text with line breaks only, so the box
		// may hold the doorbell under some geometry.
		broken bool
	}{
		{"one row", one(doorbell), doorbell, true, true, true, false},
		{"wrapped at a space", box("AMQ doorbell: 1 unread", "message(s) for agy-01"), doorbell, true, true, true, false},
		{"a run of spaces swallowed at a break", box("AMQ doorbell: 1 unread", "message(s) for agy-01"), "AMQ doorbell: 1 unread  message(s) for agy-01", true, true, true, false},
		{"a row filled to the edge", box("AMQ doorbell: 1 unread msgs,", "for agy-01"), exact, true, true, true, false},
		{"a newline typed where a narrower box would wrap", box("AMQ doorbell: 1 unread", "msgs, for agy-01"), exact, false, false, false, true},
		{"a long word started on a fresh row", box("AMQ doorbell: 1 unread, do", "/opt/homebrew/opt/rex-amq-ad", "apter/bin/x now"), long, true, false, false, false},
		{"a long word started where the row ends", box("AMQ doorbell: 1 unread, do /", "opt/homebrew/opt/rex-amq-ada", "pter/bin/x now"), long, false, true, false, false},
		{"a long word split short of the edge", box("AMQ doorbell: 1 unread, do", "/opt/homebrew/opt/rex-amq", "-adapter/bin/x now"), long, false, false, false, true},
		{"a short word split", box("AMQ doorbell: 1 unread messa", "ge(s) for agy-01"), doorbell, false, false, false, true},
		{"a blank row at the bottom", box("AMQ doorbell: 1 unread", "message(s) for agy-01", ""), doorbell, false, false, false, false},
		{"a space left at the break", box("AMQ doorbell: 1 unread ", "message(s) for agy-01"), doorbell, false, false, false, true},
		{"broken where the word fits", box("AMQ doorbell:", "1 unread message(s) for", "agy-01"), doorbell, false, false, false, true},
		{"a broken line", box("AMQ doorbell: 1 unread", "", "message(s) for agy-01"), doorbell, false, false, false, false},
		{"an extra indent", box("AMQ doorbell: 1 unread", " message(s) for agy-01"), doorbell, false, false, false, true},
		{"a trailing space", box("AMQ doorbell: 1 unread", "message(s) for agy-01 "), doorbell, false, false, false, false},
		{"a no-break space for a space", one("AMQ doorbell: 1 unread message(s)\u00a0for agy-01"), doorbell, false, false, false, false},
		{"a doubled space", one("AMQ doorbell:  1 unread message(s) for agy-01"), doorbell, false, false, false, false},
		{"a dropped space", one("AMQ doorbell:1 unread message(s) for agy-01"), doorbell, false, false, false, false},
		{"a word joined", one("AMQ doorbell: 1 unreadmessage(s) for agy-01"), doorbell, false, false, false, false},
		{"a trailing addition", one(doorbell + " please"), doorbell, false, false, false, false},
	} {
		if v := judge(t, "agy", tc.vt, tc.doorbell); v.Box != BoxDraft || v.OursInBox != tc.unmeasured {
			t.Errorf("%s under agy's profile: %+v, want ours=%v", tc.name, v, tc.unmeasured)
		}
		// Whatever the geometry, a box that may hold the doorbell is never
		// read as empty of it: only a typed edit of its text is.
		if v := judge(t, "agy", tc.vt, tc.doorbell); v.MayHoldDoorbell != (tc.fresh || tc.fill || tc.unmeasured || tc.broken) {
			t.Errorf("%s: MayHoldDoorbell=%v", tc.name, v.MayHoldDoorbell)
		}
		if got := oursUnder(t, "agy", tc.vt, tc.doorbell, fresh); got != tc.fresh {
			t.Errorf("%s under a fresh-row renderer: ours=%v, want %v", tc.name, got, tc.fresh)
		}
		if got := oursUnder(t, "agy", tc.vt, tc.doorbell, fill); got != tc.fill {
			t.Errorf("%s under a filling renderer: ours=%v, want %v", tc.name, got, tc.fill)
		}
	}
	wrapped := fixture(t, "rex-codex-wrapped-draft")
	text := `AMQ doorbell: 2 unread message(s) for codex-2. Run eval "$(/Users/dev1/EstProjects/rex-amq-adapter/bin/rex-amq-adapter env)" && amq drain --include-body and act on them.`
	if holds(t, "codex", wrapped, strings.Replace(text, "Run eval", "Run  eval", 1)) || holds(t, "codex", wrapped, strings.Replace(text, "act on", "acton", 1)) {
		t.Error("a capture holds the doorbell, not a respaced copy of it")
	}
}

func TestAgyBox(t *testing.T) {
	if got := boxOf(t, "agy", fixture(t, "rex-agy-empty")); got != BoxEmpty {
		t.Fatalf("empty agy box: got %v", got)
	}
	draft := fixture(t, "rex-agy-draft")
	if got := boxOf(t, "agy", draft); got != BoxDraft || !holds(t, "agy", draft, "half typed draft") {
		t.Fatalf("agy draft: got %v", got)
	}
	rule := strings.Repeat("─", 30)
	doorbell := "AMQ doorbell: 1 unread message(s) for agy-01"
	wrapped := rule + "\n> AMQ doorbell: 1 unread\n  message(s) for agy-01\n" + rule + "\n"
	if v := judge(t, "agy", wrapped, doorbell); v.Box != BoxDraft || !v.OursInBox {
		t.Fatalf("wrapped doorbell: got %+v", v)
	}
}

// An idle agy box shows its mode's hint in grey (not dim), cut to the pane's
// width with "..."; Auto mode, agy's default, held every doorbell back as a
// draft (2026-11-04). The captures are of a 54-column pane.
func TestAgyModeHintIsNoDraft(t *testing.T) {
	for _, name := range []string{"rex-agy-auto-mode", "rex-agy-plan-mode", "rex-agy-accept-edits-mode"} {
		if got := boxOf(t, "agy", fixture(t, name)); got != BoxEmpty {
			t.Errorf("%s: got %v, want empty", name, got)
		}
	}
}

// The hint is told by its grey, not its words: a reworded hint is still one,
// and a hint's words typed (default colour, or a slash command's blue) are
// still the user's, as is typed text that a grey suggestion follows.
func TestAgyHintIsToldByColour(t *testing.T) {
	box := func(text string) string {
		rule := "\x1b[0m\x1b[38;5;8m" + strings.Repeat("─", 54) + "\x1b[0m\n"
		return rule + "\x1b[0m\x1b[38;5;12m>\x1b[0m " + text + "\n" + rule
	}
	const grey = "\x1b[0m\x1b[38;5;8m"
	for _, c := range []struct {
		text string
		want Box
	}{
		{grey + "Some future mode: reworded hint (...\x1b[0m", BoxEmpty},
		// The same grey in the T.416 colon form.
		{"\x1b[0m\x1b[38:5:8mSome future mode: reworded hint (...\x1b[0m", BoxEmpty},
		{"\x1b[0mAuto mode: edits & safe commands auto-approved (...", BoxDraft},
		{"\x1b[0m\x1b[38;5;12m/agy-customizations\x1b[0m", BoxDraft},
		{"\x1b[0mhalf typed" + grey + " suggestion\x1b[0m", BoxDraft},
		{grey + "hint\x1b[0m\x1b[37m typed after an explicit colour\x1b[0m", BoxDraft},
	} {
		if got := boxOf(t, "agy", box(c.text)); got != c.want {
			t.Errorf("%q: got %v, want %v", c.text, got, c.want)
		}
	}
	// Grey means nothing for another harness.
	if got := boxOf(t, "claude", strings.ReplaceAll(box(grey+"grey text\x1b[0m"), ">", "❯")); got != BoxDraft {
		t.Errorf("claude grey text: got %v, want draft", got)
	}
}

// Real agy captures carry OSC 8 hyperlinks; their target is no typed text.
func TestAnOSCSequenceInsideTheBoxIsNoDraft(t *testing.T) {
	rule := "\x1b[0m\x1b[38;5;8m" + strings.Repeat("─", 54) + "\x1b[0m\n"
	for name, inBox := range map[string]string{
		"OSC 8 hyperlink, BEL": "\x1b]8;;file:///Users/x/project\x07\x1b]8;;\x07",
		"OSC 8 hyperlink, ST":  "\x1b]8;id=1;https://example.com/a\x1b\\\x1b]8;;\x1b\\",
		"OSC 7 cwd":            "\x1b]7;file://host/Users/x\x07",
		"DCS string":           "\x1bPq#0;2;0;0;0\x1b\\",
		"APC string":           "\x1b_Gi=31;payload\x1b\\",
	} {
		if got := boxOf(t, "agy", rule+"\x1b[0m\x1b[38;5;12m>\x1b[0m "+inBox+"\n"+rule); got != BoxEmpty {
			t.Errorf("%s: got %v, want empty", name, got)
		}
	}
	// A hyperlink's display text is drawn, so it is the user's text.
	if got := boxOf(t, "agy", rule+"\x1b[0m\x1b[38;5;12m>\x1b[0m \x1b]8;;https://x.test\x07link text\x1b]8;;\x07\n"+rule); got != BoxDraft {
		t.Errorf("hyperlink display text: got %v, want draft", got)
	}
}

// Spaces typed past the box's edge, and a word longer than every row, still
// lay out: each row ends at the edge.
func TestLayoutNeverRunsPastTheEdge(t *testing.T) {
	for _, fill := range []bool{false, true} {
		for _, text := range []string{strings.Repeat(" ", 12) + "x", "abcdefghijklmnopqrstuvwxyz", "a " + strings.Repeat("b", 30)} {
			for _, row := range layout(wrapUnits(text, ""), 1, 10, fill) {
				if 1+len([]rune(row)) > 10 {
					t.Errorf("fill=%v %q: row %q runs past the edge", fill, text, row)
				}
			}
		}
	}
}
