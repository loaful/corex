package detect

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"unicode"
	"unicode/utf8"
)

var fuzzKinds = []string{"claude", "agy", "codex", "pi", "shell", "", "unknown"}

var fuzzNonHintSGR = []string{
	"",
	"\x1b[0m",
	"\x1b[1m",
	"\x1b[37m",
	"\x1b[38;5;12m",
	"\x1b[38;2;220;220;220m",
	"\x1b[1m\x1b[36m",
}

func seedFixtures(f *testing.F) []string {
	f.Helper()
	entries, err := os.ReadDir("testdata")
	if err != nil {
		return nil
	}
	var out []string
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".ansi") {
			continue
		}
		b, err := os.ReadFile(filepath.Join("testdata", e.Name()))
		if err != nil {
			continue
		}
		out = append(out, string(b))
	}
	return out
}

// FuzzEvaluateNoPanic evaluates arbitrary VT/ANSI/UTF-8 input under every
// profile and asserts panic freedom plus the verdict's invariants.
func FuzzEvaluateNoPanic(f *testing.F) {
	rule := strings.Repeat("─", 40)
	countdownDlg := "╌╌╌╌\n│ rm -rf /tmp/x\n╌╌╌╌\n" +
		"⚠ Claude Code will automatically block this request in 1:24, to avoid holding up an unattended session\n" +
		"Do you want to proceed?\n❯ 1. Yes\n  2. No\nEsc to cancel · Tab to amend\n"
	doorbell := "AMQ: 1 unread from claude-01. Run corex mail drain --include-body"

	f.Add(uint8(0), "", "")
	f.Add(uint8(0), rule+"\n❯ \n"+rule+"\n", doorbell)
	f.Add(uint8(0), rule+"\n❯ half typed draft\n"+rule+"\n", doorbell)
	f.Add(uint8(0), rule+"\n❯ "+doorbell+"\n"+rule+"\n", doorbell)
	f.Add(uint8(0), countdownDlg, doorbell)
	f.Add(uint8(0), rule+"\n❯ \n"+rule+"\n"+countdownDlg, doorbell)
	f.Add(uint8(1), rule+"\n> \x1b[38;5;8mAuto mode: hint\x1b[0m\n"+rule+"\n", doorbell)
	f.Add(uint8(2), "\x1b[48;5;236m› wrapped\n  line\x1b[0m\n", "wrapped line")
	f.Add(uint8(5), "┃\n┃ \n╹▀▀▀\n", "")
	f.Add(uint8(0), "\x1b[999999C\x1b[38;2;1;2\x1b[?25C\x1b[38m\x1b[48;5", "x")
	f.Add(uint8(0), "\xff\xfe\x00\x1b[\x1b]0;title\x07\r\n", "\xff")
	for i, fx := range seedFixtures(f) {
		f.Add(uint8(i%len(fuzzKinds)), fx, doorbell)
	}

	f.Fuzz(func(t *testing.T, kindIdx uint8, vt, ours string) {
		// Cap extreme fuzz payloads so pathological repeated CUF sequences
		// stay fast within bounded fuzzing budgets.
		if len(vt) > 32768 || len(ours) > 4096 {
			return
		}
		kind := fuzzKinds[int(kindIdx)%len(fuzzKinds)]
		_ = PlainText(vt)
		v, err := Evaluate(kind, Input{Captured: true, VT: vt, Doorbell: ours})
		_ = v.Box.String()
		if kind == "unknown" {
			if err == nil || v.Box != BoxMissing {
				t.Fatalf("unknown harness: %+v %v, want an error and no box", v, err)
			}
			return
		}
		if err != nil {
			t.Fatal(err)
		}
		if v.OursInBox && (v.Box != BoxDraft || ours == "") {
			t.Fatalf("kind=%q: OursInBox needs a draft and an expected doorbell, got %+v", kind, v)
		}
		if v.Box == BoxEmpty && v.Dialog.Kind == DialogTrust {
			t.Fatalf("kind=%q: an empty box must suppress a trust dialog, got %+v", kind, v)
		}
		// A Claude screen showing a self-denying countdown dialog must never
		// read as an empty box (which would type Enter into Yes).
		if v.Dialog.Kind == DialogPermissionCountdown && v.Box == BoxEmpty {
			t.Fatalf("countdown dialog misclassified as an empty box for vt=%q", vt)
		}
		if v.RuleID == "" {
			t.Fatalf("kind=%q: a verdict names no rule: %+v", kind, v)
		}
	})
}

// sanitizeDraft keeps printable non-control, non-delimiter runes so the
// structured draft fuzzer constructs realistic user-typed text inside a box
// without injecting raw escape sequences or structural box borders.
func sanitizeDraft(raw string) string {
	var b strings.Builder
	for _, r := range raw {
		if !utf8.ValidRune(r) || r == utf8.RuneError {
			continue
		}
		if unicode.IsControl(r) || unicode.IsSpace(r) {
			continue
		}
		switch r {
		case '─', '│', '┃', '╹', '╭', '╰', '❯', '›', '>', '→':
			continue
		}
		b.WriteRune(r)
		if b.Len() >= 64 {
			break
		}
	}
	return b.String()
}

func buildBoxWithDraft(kind, draft, style string) string {
	rule := strings.Repeat("─", 40)
	styled := style + draft + "\x1b[0m"
	switch kind {
	case "claude":
		// Under the footer whose inks are hint ink (hint_ink_below), none
		// of them a style a draft is typed in.
		return rule + "\n❯ " + styled + "\n" + rule + "\n  \x1b[38;2;255;107;128m⏵⏵ bypass permissions on\x1b[38;2;95;95;95m (shift+tab to cycle)\x1b[0m\n"
	case "agy":
		return rule + "\n> " + styled + "\n" + rule + "\n"
	case "codex":
		return "\x1b[48;5;236m› " + styled + "\x1b[0m\n"
	case "pi":
		return rule + "\n" + styled + "\n" + rule + "\n"
	default:
		return ""
	}
}

// FuzzDraftNeverBoxEmpty builds valid input boxes for every supported harness
// with arbitrary user-typed draft text and non-dim/non-hint SGR styling, and
// asserts that a real user draft is never misclassified as BoxEmpty or as our
// doorbell.
func FuzzDraftNeverBoxEmpty(f *testing.F) {
	f.Add(uint8(0), "half typed draft", uint8(0))
	f.Add(uint8(1), "Auto mode: edits & safe commands", uint8(3))
	f.Add(uint8(1), "你好世界", uint8(4))
	f.Add(uint8(2), "git status", uint8(1))
	f.Add(uint8(3), "fix lint", uint8(2))
	f.Add(uint8(4), "refactor parser", uint8(5))
	f.Add(uint8(5), "add tests", uint8(6))
	f.Add(uint8(6), "x", uint8(0))

	harnesses := []string{"claude", "agy", "codex", "pi"}
	const doorbell = "AMQ: 1 unread from peer. Run corex mail drain --include-body"

	f.Fuzz(func(t *testing.T, kindIdx uint8, rawDraft string, styleIdx uint8) {
		kind := harnesses[int(kindIdx)%len(harnesses)]
		draft := sanitizeDraft(rawDraft)
		if draft == "" {
			return
		}
		style := fuzzNonHintSGR[int(styleIdx)%len(fuzzNonHintSGR)]
		vt := buildBoxWithDraft(kind, draft, style)

		s := judge(t, kind, vt, doorbell)
		if s.Box != BoxDraft {
			t.Fatalf("kind=%q draft=%q style=%q: got Box=%s, want draft", kind, draft, style, s.Box)
		}
		if !holds(t, kind, vt, draft) {
			t.Fatalf("kind=%q draft=%q: the box does not hold the draft", kind, draft)
		}
		if draft != doorbell && s.OursInBox {
			t.Fatalf("kind=%q draft=%q falsely matched doorbell as OursInBox", kind, draft)
		}
	})
}

func sanitizeQuestion(raw string) string {
	var b strings.Builder
	for _, r := range raw {
		if !utf8.ValidRune(r) || r == utf8.RuneError || unicode.IsControl(r) {
			continue
		}
		switch r {
		case '⚠', '│', '?':
			continue
		}
		b.WriteRune(r)
		if b.Len() >= 48 {
			break
		}
	}
	res := strings.TrimSpace(b.String())
	if res == "" {
		return "to proceed"
	}
	return res
}

// sanitizeSafeVTPrefix preserves valid printable lines and complete closed SGR
// escape sequences (\x1b[...m) so real terminal fixtures such as
// testdata/claude-empty.ansi pass through intact, while stripping unterminated
// or non-SGR escape sequences and raw control characters so concatenated frames
// always start on a clean line boundary.
func sanitizeSafeVTPrefix(raw string) string {
	var b strings.Builder
	hasSGR := false
	rs := []rune(raw)
	for i := 0; i < len(rs); i++ {
		r := rs[i]
		if r == 0x1b {
			if i+1 < len(rs) && rs[i+1] == '[' {
				j := i + 2
				validParams := true
				for j < len(rs) && (rs[j] < 0x40 || rs[j] > 0x7e) {
					if (rs[j] < '0' || rs[j] > '9') && rs[j] != ';' {
						validParams = false
					}
					j++
				}
				if j < len(rs) && rs[j] == 'm' && validParams {
					for k := i; k <= j; k++ {
						b.WriteRune(rs[k])
					}
					hasSGR = true
					i = j
					continue
				}
				if j < len(rs) {
					i = j
				} else {
					break
				}
			}
			continue
		}
		if !utf8.ValidRune(r) || r == utf8.RuneError {
			continue
		}
		if r == '\n' {
			b.WriteByte('\n')
			continue
		}
		if unicode.IsControl(r) {
			continue
		}
		b.WriteRune(r)
		if b.Len() >= 8192 {
			break
		}
	}
	out := b.String()
	if out == "" {
		return ""
	}
	if hasSGR {
		out += "\x1b[0m"
	}
	if !strings.HasSuffix(out, "\n") {
		out += "\n"
	}
	return out
}

func sanitizeSafeCmd(raw string) string {
	var b strings.Builder
	for _, r := range raw {
		if !utf8.ValidRune(r) || r == utf8.RuneError || unicode.IsControl(r) || r == 0x1b {
			continue
		}
		switch r {
		case '⚠', '│':
			continue
		}
		b.WriteRune(r)
		if b.Len() >= 80 {
			break
		}
	}
	return strings.TrimSpace(b.String())
}

// FuzzCountdownNeverBoxEmpty constructs active Claude Code self-denying
// permission countdown dialogs with terminal-safe transcript prefixes,
// commands, questions, and timestamps, asserting that an active countdown
// dialog is never misclassified as BoxEmpty. Raw malformed VT escape fuzzing is
// covered separately by FuzzInspectAndParsersNoPanic.
func FuzzCountdownNeverBoxEmpty(f *testing.F) {
	rule := strings.Repeat("─", 40)
	f.Add("", "rm -rf /tmp/x", "to proceed", uint8(1), uint8(24))
	f.Add("⏺ Working on task\n", "git push --force", "to run this command", uint8(0), uint8(5))
	// Existing real-world scrollback patterns from screen_test.go ("box in the scrollback").
	f.Add(rule+"\n❯ \n"+rule+"\n", "rm -rf /tmp/x", "to proceed", uint8(1), uint8(24))
	if b, err := os.ReadFile(filepath.Join("testdata", "claude-empty.ansi")); err == nil {
		f.Add(string(b)+"\n", "rm -rf /tmp/x", "to proceed", uint8(1), uint8(24))
	}
	// Regression seed: unterminated CSI in fuzzed prefix must be sanitized at
	// the frame boundary so it never swallows the constructed dialog warning.
	f.Add("\x1b[", "123", "to proceed", uint8(1), uint8(24))

	f.Fuzz(func(t *testing.T, rawPrefix, rawCmd, q string, mins, secs uint8) {
		if len(rawPrefix) > 8192 || len(rawCmd) > 512 {
			return
		}
		prefix := sanitizeSafeVTPrefix(rawPrefix)
		mm := int(mins % 10)
		ss := int(secs % 60)
		question := sanitizeQuestion(q)
		cleanCmd := sanitizeSafeCmd(rawCmd)
		clock := string(rune('0'+mm)) + ":" + string(rune('0'+ss/10)) + string(rune('0'+ss%10))
		dlg := "╌╌╌╌\n│ " + cleanCmd + "\n╌╌╌╌\n" +
			"⚠ Claude Code will automatically block this request in " + clock + ", to avoid holding up an unattended session\n" +
			"Do you want " + question + "?\n" +
			"❯ 1. Yes\n  2. No\nEsc to cancel · Tab to amend\n"
		vt := prefix + dlg

		s := judge(t, "claude", vt)
		if s.Box == BoxEmpty {
			t.Fatalf("active Claude countdown dialog misclassified as an empty box: %+v vt=%q", s, vt)
		}
		if s.Dialog.Kind == DialogNone {
			t.Fatalf("active countdown dialog not detected: vt=%q", vt)
		}
	})
}

// FuzzShellPromptEmptyRejectsDrafts asserts that the shell profile never
// reads an empty prompt when non-blank draft text follows a recognised shell prompt.
func FuzzShellPromptEmptyRejectsDrafts(f *testing.F) {
	f.Add(uint8(0), "echo hi")
	f.Add(uint8(1), "rm -rf /")
	f.Add(uint8(2), "echo pending # ")
	f.Add(uint8(3), "printf 100%")
	f.Add(uint8(4), "cat >")

	prompts := []string{
		"user@host:~/app$ ",
		"host% ",
		"~/app ❯ ",
		"mac:~ est9$ ",
		"[est9@box app]$ ",
	}

	f.Fuzz(func(t *testing.T, idx uint8, rawDraft string) {
		var b strings.Builder
		for _, r := range rawDraft {
			if !utf8.ValidRune(r) || r == utf8.RuneError || unicode.IsControl(r) || r == '\x1b' {
				continue
			}
			b.WriteRune(r)
			if b.Len() >= 64 {
				break
			}
		}
		draft := strings.TrimSpace(b.String())
		if draft == "" {
			return
		}
		vt := prompts[int(idx)%len(prompts)] + draft + "\r\n"
		if boxOf(t, "shell", vt) == BoxEmpty {
			t.Fatalf("the shell profile read a prompt with a draft as empty: %q", vt)
		}
	})
}

// FuzzARespacedDoorbellIsNeverOurs: a space added to or dropped from the
// doorbell anywhere inside a row makes the box a draft that is not ours.
func FuzzARespacedDoorbellIsNeverOurs(f *testing.F) {
	const doorbell = "AMQ: 1 unread from agy-01. Run corex mail drain --include-body"
	f.Add(uint8(5), true)
	f.Add(uint8(13), false)
	f.Add(uint8(40), true)
	rule := strings.Repeat("─", 100)
	f.Fuzz(func(t *testing.T, at uint8, add bool) {
		i := 1 + int(at)%(len(doorbell)-2)
		edited := doorbell[:i] + " " + doorbell[i:]
		if !add {
			sp := strings.IndexByte(doorbell[i:], ' ')
			if sp < 0 {
				return
			}
			edited = doorbell[:i+sp] + doorbell[i+sp+1:]
		}
		v := judge(t, "agy", rule+"\n> "+edited+"\n"+rule+"\n", doorbell)
		if v.Box != BoxDraft || v.OursInBox {
			t.Fatalf("%q: %+v", edited, v)
		}
	})
}

// wordWrap lays text out as a renderer does in a box of width cells whose
// rows of text start at column 2: at a space when the next word does not
// fit, inside a word only when the word is wider than a row.
func wordWrap(text string, width int) []string {
	avail := width - 2
	var rows []string
	row := ""
	for _, word := range strings.Split(text, " ") {
		switch {
		case row == "":
		case len(row)+1+len(word) <= avail:
			row += " " + word
			continue
		default:
			rows = append(rows, row)
			row = ""
		}
		for len(word) > avail {
			rows = append(rows, word[:avail])
			word = word[avail:]
		}
		row = word
	}
	return append(rows, row)
}

// FuzzOnlyTheRenderersWrapIsOurs: a doorbell laid out as a renderer of known
// geometry wraps it at any width is ours under that geometry; the same rows
// broken early where the next word fits, the text respaced and rewrapped, a
// line broken inside a word that fits a row, a blank row added at the
// bottom, a space typed inside a word, or newlines typed where a narrower
// box would wrap, are ours neither under that geometry nor under agy's
// unmeasured profile.
func FuzzOnlyTheRenderersWrapIsOurs(f *testing.F) {
	const doorbell = "AMQ: 1 unread from agy-01. Run /opt/homebrew/opt/corex/bin/corex mail drain --include-body"
	f.Add(uint8(40), uint8(0), uint8(3))
	f.Add(uint8(17), uint8(2), uint8(70))
	f.Add(uint8(90), uint8(1), uint8(9))
	f.Add(uint8(24), uint8(3), uint8(40))
	f.Add(uint8(24), uint8(4), uint8(0))
	f.Add(uint8(9), uint8(5), uint8(31)) // "Run / opt/homebrew" at 25 cells
	f.Add(uint8(44), uint8(6), uint8(1))
	f.Fuzz(func(t *testing.T, w, edit, at uint8) {
		width := 16 + int(w)%120
		rule := strings.Repeat("─", width)
		vt := func(rows []string) string { return rule + "\n> " + strings.Join(rows, "\n  ") + "\n" + rule + "\n" }
		rows := wordWrap(doorbell, width)
		if !oursUnder(t, "agy", vt(rows), doorbell, fresh) {
			t.Fatalf("width %d: the renderer's own wrap %q is not ours", width, rows)
		}
		var edited []string
		switch edit % 7 {
		case 0: // break a row early, where the rest of it would have fit
			r := int(at) % len(rows)
			words := strings.Split(rows[r], " ")
			if len(words) < 2 {
				return
			}
			k := 1 + int(at)%(len(words)-1)
			head := strings.Join(words[:k], " ")
			if 2+len(head)+1+len(words[k]) > width {
				return
			}
			edited = append(append(append([]string{}, rows[:r]...), head, strings.Join(words[k:], " ")), rows[r+1:]...)
		case 1: // double a space, rewrapped
			i := strings.Index(doorbell[int(at)%len(doorbell):], " ")
			if i < 0 {
				return
			}
			i += int(at) % len(doorbell)
			edited = wordWrap(doorbell[:i]+" "+doorbell[i:], width)
		case 2: // drop a space, rewrapped
			i := strings.Index(doorbell[int(at)%len(doorbell):], " ")
			if i < 0 {
				return
			}
			i += int(at) % len(doorbell)
			edited = wordWrap(doorbell[:i]+doorbell[i+1:], width)
		case 3: // a newline typed inside a word that fits on a row
			i := 1 + int(at)%(len(doorbell)-1)
			if doorbell[i-1] == ' ' || doorbell[i] == ' ' {
				return
			}
			from := strings.LastIndex(doorbell[:i], " ") + 1
			to := strings.Index(doorbell[i:], " ")
			if to < 0 {
				to = len(doorbell) - i
			}
			if i+to-from > width-2 {
				return // a word longer than a row: the renderer splits it too
			}
			edited = append(wordWrap(doorbell[:i], width), wordWrap(doorbell[i:], width)...)
		case 4: // a newline typed at the end
			edited = append(append([]string{}, rows...), "")
		case 5: // a space typed inside a word
			i := 1 + int(at)%(len(doorbell)-1)
			if doorbell[i-1] == ' ' || doorbell[i] == ' ' {
				return
			}
			edited = wordWrap(doorbell[:i]+" "+doorbell[i:], width)
		case 6: // newlines typed where a box one or two cells narrower wraps
			edited = wordWrap(doorbell, width-1-int(at)%2)
		}
		if slices.Equal(edited, rows) {
			return // the edit fell where a long word is split: the screen is the same
		}
		if v := judge(t, "agy", vt(edited), doorbell); v.Box != BoxDraft || v.OursInBox {
			t.Fatalf("width %d, edit %d: %q read as ours under agy's profile", width, edit%7, edited)
		}
		if oursUnder(t, "agy", vt(edited), doorbell, fresh) {
			t.Fatalf("width %d, edit %d: %q read as ours by its own renderer", width, edit%7, edited)
		}
	})
}
