package detect

import (
	"maps"
	"regexp"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"
)

// look is one capture decoded once and read by every rule.
type look struct {
	lines []line
	plain []string // plainLines(lines)
}

func (p *profile) evaluate(in Input) Verdict {
	v := Verdict{Kind: p.kind, Screen: in.Captured, BackgroundWork: p.backgroundWork(in.Status)}
	var l look
	if in.Captured && in.VT != "" {
		l.lines = decode(in.VT)
		l.plain = plainLines(l.lines)
		box, ok := p.inputBox(l)
		if ok {
			v.Box = BoxEmpty
			if p.drafted(box) {
				v.Box = BoxDraft
			}
		}
		// Every dialog is read, in order; a dialog that hides an empty box
		// (a countdown under its own prompt) does so whichever wins.
		var matched []int
		found := map[int]string{}
		for i, d := range p.dialogs {
			if t, ok := d.matches(p, l); ok {
				matched = append(matched, i)
				found[i] = t
				if d.SuppressEmptyBox && v.Box == BoxEmpty {
					v.Box = BoxMissing
				}
			}
		}
		for _, i := range matched {
			d := p.dialogs[i]
			if d.unless[v.Box] {
				continue
			}
			v.Dialog = Dialog{Kind: DialogKind(d.Kind), Trust: d.Trust, SelfDenying: d.SelfDenying, Text: found[i], Rule: d.ID}
			break
		}
		if v.Box == BoxDraft && in.Doorbell != "" {
			rows := p.textRows(box)
			v.OursInBox = softWrapped(rows, box.width, in.Doorbell, p.wrap())
			v.MayHoldDoorbell = v.OursInBox || brokenCopy(rows, in.Doorbell)
		}
	}
	for _, o := range p.override {
		if o.statusMatches(in.Status) && o.box[v.Box] && in.Captured && (!o.WithoutDialog || v.Dialog.Kind == DialogNone) {
			v.Override = OverrideAtRest
			v.RuleID = o.ID
			return v
		}
	}
	blocked := in.Status.State == statusBlocked
	switch {
	case blocked:
		v.Blocker = blockerOf(in.Status.Kind)
	case v.Dialog.Kind == DialogPermissionCountdown:
		v.Blocker = BlockerPermission
	}
	switch {
	case v.Dialog.Kind != DialogNone:
		v.RuleID = v.Dialog.Rule
	case blocked:
		v.RuleID = RuleUnmatchedOSCBlocked
	case v.Box != BoxMissing:
		v.RuleID = p.box.ID
	case !in.Captured:
		v.RuleID = RuleNoScreen
	default:
		v.RuleID = RuleNoBox
	}
	return v
}

// statusBlocked is the OSC state of an agent waiting on the user.
const statusBlocked = "blocked"

// statusWorking is the OSC state of an agent running a turn or, after one,
// commands it started (Verdict.BackgroundWork).
const statusWorking = "working"

// backgroundWork reports whether st is the working status the harness leaves
// after a turn while only commands it started still run.
func (p *profile) backgroundWork(st Status) bool {
	return p.background != nil && st.State == statusWorking && p.background.MatchString(st.Msg)
}

func (o override) statusMatches(st Status) bool {
	return st.State == o.State &&
		(o.Kind == "" || st.Kind == o.Kind) &&
		(o.Msg == "" || st.Msg == o.Msg)
}

// drawnBox is an input box as the capture drew it.
type drawnBox struct {
	// rows are its rows; the first starts right after the prompt glyph.
	rows []line
	// start is the column of rows[0][0]; later rows start at column 0.
	start int
	// width is the box's drawn width in cells, 0 when the capture shows
	// none (then no break between rows can be told to be a wrap).
	width int
	// below is the chrome under the box's bottom rule, for a recognizer
	// that draws one (nil otherwise).
	below []line
	// ink is what the harness draws its own text in on this screen.
	ink ink
}

// drafted reports whether any row holds typed text.
func (p *profile) drafted(b drawnBox) bool {
	for _, row := range b.rows {
		if strings.TrimSpace(b.ink.typed(row)) != "" {
			return true
		}
	}
	return false
}

// textRow is the text on one row of a box, with the columns it spans.
type textRow struct {
	text       string
	start, end int
}

// textRows strips from each row only what the harness draws: the one space
// after the prompt glyph, the continuation rows' indent (as deep as the
// first row's text), and trailing cells of padding (painted background),
// cursor (reverse video) or hint ink. A space the capture carries beyond
// those is typed. A blank row at the bottom is the box's padding only when
// the harness painted it (every cell presentation); an unpainted one is a
// line the user typed.
func (p *profile) textRows(b drawnBox) []textRow {
	var out []textRow
	indent := 0
	for i, row := range b.rows {
		t := []rune(b.ink.authored(row))
		col, from := 0, 0
		if i == 0 {
			col = b.start
			if len(t) > 0 && unicode.IsSpace(t[0]) { // Claude draws an NBSP
				from = 1
			}
			indent = col + from
		} else {
			for from < indent && from < len(t) && t[from] == ' ' {
				from++
			}
		}
		to := len(t)
		for to > from && t[to-1] == ' ' && b.ink.presentation(row[to-1]) {
			to--
		}
		out = append(out, textRow{text: string(t[from:to]), start: col + from, end: col + to})
	}
	for len(out) > 1 && out[len(out)-1].text == "" && b.ink.painted(b.rows[len(out)-1]) {
		out = out[:len(out)-1]
	}
	return out
}

// ink is what a harness draws its own text in inside its input box on one
// screen: dim text (a placeholder, a queued-message hint) when the profile
// says so, and the foregrounds it paints hints in. Typed text is in neither.
type ink struct {
	dim bool
	fg  map[string]bool
}

// boxInk is the ink of box b on its screen: the profile's own, and with
// hint_ink_below every foreground the chrome under the box is drawn in.
// Claude Code paints a prompt suggestion (an undimmed ghost such as "继续")
// in its theme's secondary text color, the color of its footer's hints, so
// the footer names that color under any theme. Typed text keeps the default
// foreground, which is never sampled, and a screen with no footer samples
// nothing: what it cannot place reads as typed, never as empty.
func (p *profile) boxInk(b drawnBox) ink {
	k := ink{dim: p.box.IgnoreDim, fg: p.ignoreFg}
	if !p.box.HintInkBelow || len(b.below) == 0 {
		return k
	}
	k.fg = maps.Clone(p.ignoreFg)
	for _, row := range b.below {
		for _, c := range row {
			if c.fg != "" && !unicode.IsSpace(c.ch) {
				k.fg[c.fg] = true
			}
		}
	}
	return k
}

// hint reports a cell in the harness's hint ink.
func (k ink) hint(c cell) bool { return (k.dim && c.dim) || k.fg[c.fg] }

// painted reports a row with cells that are all the harness's presentation.
func (k ink) painted(row line) bool {
	for _, c := range row {
		if !k.presentation(c) {
			return false
		}
	}
	return len(row) > 0
}

// presentation reports a cell the harness paints around typed text.
func (k ink) presentation(c cell) bool {
	return c.bg != "" || c.reverse || k.hint(c)
}

// wrapModel is what a profile knows about how its renderer wraps typed
// text: where it may break besides a space, and how far short of the box's
// right edge it may stop a row.
type wrapModel struct {
	breakAfter string
	margin     [2]int
	// fills lists whether a word too long for a row starts on the row it
	// reaches (true) or on a fresh one (false); nil is both, since no
	// profile has measured it yet.
	fills []bool
}

func (p *profile) wrap() wrapModel {
	w := wrapModel{breakAfter: p.box.BreakAfter, margin: [2]int{0, 2}}
	if m := p.box.WrapMargin; m != nil {
		w.margin = [2]int{m[0], m[1]}
	}
	return w
}

// softWrapped reports whether rows are exactly text as the renderer lays it
// out in a box width cells wide. It lays text out under every geometry the
// model leaves open and the capture does not rule out (a right edge left of
// a drawn row cannot be the renderer's; a word too long for a row may start
// on the row it reaches or on a fresh one), and holds only when every such
// layout is rows. When two plausible layouts differ, rows that match one of
// them could be the user's edit of the doorbell laid out under the other,
// so nothing is ours. A single row needs no geometry: it is ours when it is
// text verbatim, since a typed newline adds a row and a typed space changes
// the text. Rows with no drawn width show no geometry, so are never ours.
func softWrapped(rows []textRow, width int, text string, w wrapModel) bool {
	if len(rows) == 1 {
		return rows[0].text == text
	}
	if len(rows) == 0 || width == 0 {
		return false
	}
	got := make([]string, len(rows))
	widest := 0
	for i, r := range rows {
		if i > 0 && r.start != rows[0].start {
			return false
		}
		got[i] = r.text
		widest = max(widest, r.end)
	}
	units := wrapUnits(text, w.breakAfter)
	fills := w.fills
	if fills == nil {
		fills = []bool{false, true}
	}
	plausible := 0
	for m := w.margin[0]; m <= w.margin[1]; m++ {
		edge := width - m
		if edge < widest || edge <= rows[0].start {
			continue
		}
		for _, fill := range fills {
			if !slices.Equal(layout(units, rows[0].start, edge, fill), got) {
				return false
			}
			plausible++
		}
	}
	return plausible > 0
}

// brokenCopy reports whether rows are text with only line breaks added, a
// break swallowing any part of the run of spaces it falls in: what any
// renderer could draw for text, whatever its geometry.
func brokenCopy(rows []textRow, text string) bool {
	var from func(i int, rest string) bool
	from = func(i int, rest string) bool {
		if i == len(rows) {
			return rest == ""
		}
		if rows[i].text == "" || !strings.HasPrefix(rest, rows[i].text) {
			return false
		}
		rest = rest[len(rows[i].text):]
		if i+1 == len(rows) {
			return rest == ""
		}
		run := len(rest) - len(strings.TrimLeft(rest, " "))
		for k := run; k >= 0; k-- {
			if from(i+1, rest[k:]) {
				return true
			}
		}
		return false
	}
	return len(rows) > 0 && from(0, text)
}

// wrapUnit is a run of spaces and the segment after it, up to the next
// break opportunity: a space (excluded) or a break-after character
// (included).
type wrapUnit struct {
	spaces int
	seg    []rune
}

func wrapUnits(text, breakAfter string) []wrapUnit {
	var out []wrapUnit
	cur := wrapUnit{}
	for _, r := range text {
		switch {
		case r == ' ':
			if len(cur.seg) > 0 {
				out = append(out, cur)
				cur = wrapUnit{}
			}
			cur.spaces++
		case strings.ContainsRune(breakAfter, r):
			cur.seg = append(cur.seg, r)
			out = append(out, cur)
			cur = wrapUnit{}
		default:
			cur.seg = append(cur.seg, r)
		}
	}
	if cur.spaces > 0 || len(cur.seg) > 0 {
		out = append(out, cur)
	}
	return out
}

// layout greedily wraps units into rows that start at column start and end
// at or before edge, swallowing the spaces at a break. A segment too long
// for a row of its own is split at the edge: with fill it starts on the row
// it reaches, else on a fresh row.
func layout(units []wrapUnit, start, edge int, fill bool) []string {
	var rows []string
	var cur []rune
	col := start
	next := func() {
		rows = append(rows, string(cur))
		cur, col = nil, start
	}
	for i, u := range units {
		seg := u.seg
		atStart := i == 0
		if !atStart {
			switch n := len(seg); {
			case col+u.spaces+n <= edge:
				cur = append(append(cur, []rune(strings.Repeat(" ", u.spaces))...), seg...)
				col += u.spaces + n
				continue
			case fill && n > edge-start && col+u.spaces < edge:
				cur = append(cur, []rune(strings.Repeat(" ", u.spaces))...)
				col += u.spaces
			default:
				next()
			}
		} else {
			seg = append([]rune(strings.Repeat(" ", u.spaces)), seg...) // leading spaces are typed
		}
		for len(seg) > edge-col {
			if col >= edge {
				next()
				continue
			}
			cur = append(cur, seg[:edge-col]...)
			seg = seg[edge-col:]
			next()
		}
		cur = append(cur, seg...)
		col += len(seg)
	}
	return append(rows, string(cur))
}

// authored is the text in a box's cells as typed, for comparing with the
// doorbell: hint ink and a harness-drawn cursor on it read as spaces, and
// every other rune, any whitespace included, is kept as drawn.
func (k ink) authored(cells line) string {
	var b strings.Builder
	for i, c := range cells {
		if k.hint(c) || (c.reverse && i+1 < len(cells) && k.hint(cells[i+1])) {
			b.WriteByte(' ')
			continue
		}
		b.WriteRune(c.ch)
	}
	return b.String()
}

// typed is the text in a box's cells: not blank, not in ink the harness
// paints its own hints in, and not a harness-drawn cursor on such a hint.
func (k ink) typed(cells line) string {
	var b strings.Builder
	for i, c := range cells {
		if k.hint(c) || unicode.IsSpace(c.ch) || (c.reverse && i+1 < len(cells) && k.hint(cells[i+1])) {
			b.WriteByte(' ')
			continue
		}
		b.WriteRune(c.ch)
	}
	return b.String()
}

// inputBox is the box on l as its recognizer finds it, with its ink.
func (p *profile) inputBox(l look) (drawnBox, bool) {
	b, ok := p.findBox(l)
	b.ink = p.boxInk(b)
	return b, ok
}

func (p *profile) findBox(l look) (drawnBox, bool) {
	lines := l.lines
	switch p.box.Recognizer {
	case recRuled:
		return p.ruledBox(l, []rune(p.box.Glyph)[0])
	case recGlyphBg:
		// The glyph's row, continued over the rows that share its background:
		// a long input wraps onto indented rows painted like the first, and
		// the status line below is unpainted. Without a background only the
		// glyph's row counts, and the box shows no width.
		glyph := []rune(p.box.Glyph)[0]
		at := lastIndex(lines, func(_ int, l line) bool { return trimmedStarts(l, p.box.Glyph) })
		if at < 0 {
			return drawnBox{}, false
		}
		first, start, ok := after(lines[at], glyph)
		if !ok {
			return drawnBox{}, false
		}
		b := drawnBox{rows: []line{first}, start: start}
		if bg := lines[at][0].bg; bg != "" {
			b.width = len(lines[at])
			for i := at + 1; i < len(lines) && len(lines[i]) > 0 && lines[i][0].bg == bg; i++ {
				b.rows = append(b.rows, lines[i])
			}
		}
		return b, true
	case recBetweenRules:
		// The editor between the last two rules.
		bottom := lastIndex(lines, func(_ int, l line) bool { return isRule(l) })
		if bottom < 0 {
			return drawnBox{}, false
		}
		top := lastIndex(lines[:bottom], func(_ int, l line) bool { return isRule(l) })
		if top < 0 {
			return drawnBox{}, false
		}
		return drawnBox{rows: lines[top+1 : bottom], width: len(lines[bottom])}, true
	case recShellPrompt:
		if shellPromptEmpty(l.plain) {
			return drawnBox{}, true
		}
	}
	return drawnBox{}, false
}

// ruledBox is an input box whose first row starts with glyph right under a
// top border, continued until the closing rule. With below_guard, an
// interactive prompt, dialog, menu or trust phrase below the closing rule
// means the matched box sits in scrollback, not at the live bottom.
func (p *profile) ruledBox(l look, glyph rune) (drawnBox, bool) {
	lines := l.lines
	at := lastIndex(lines, func(i int, ln line) bool {
		return trimmedStarts(ln, string(glyph)) && i > 0 && isTopBorder(lines[i-1], p.box.TitledTop)
	})
	if at < 0 {
		return drawnBox{}, false
	}
	end := -1
	for i := at + 1; i < len(lines); i++ {
		if isRule(lines[i]) {
			end = i
			break
		}
	}
	if end < 0 {
		return drawnBox{}, false
	}
	if p.box.BelowGuard && p.dialogBelow(look{lines: lines[end+1:], plain: l.plain[end+1:]}) {
		return drawnBox{}, false
	}
	first, start, ok := after(lines[at], glyph)
	if !ok {
		return drawnBox{}, false
	}
	return drawnBox{rows: append([]line{first}, lines[at+1:end]...), start: start, width: len(lines[end]), below: lines[end+1:]}, true
}

// dialogBelow reports whether the rows below a ruled box hold something
// waiting for input instead of the pane's status chrome: an interactive
// line, a dialog footer, or one of the profile's trust dialogs.
func (p *profile) dialogBelow(below look) bool {
	var parts []string
	for _, t := range below.plain {
		t = strings.TrimSpace(t)
		if t == "" {
			continue
		}
		if p.chrome.interactive(t) || strings.Contains(t, p.chrome.footer) {
			return true
		}
		parts = append(parts, t)
	}
	if len(parts) == 0 {
		return false
	}
	region := strings.Join(parts, "\n")
	for _, d := range p.dialogs {
		if DialogKind(d.Kind) == DialogTrust && d.Region == regionWhole {
			if _, ok := d.match.eval(region); ok {
				return true
			}
		}
	}
	return false
}

// interactive reports whether l belongs to something waiting for input (an
// input box, a dialog, a menu) rather than the pane's chrome.
func (c *chrome) interactive(l string) bool {
	for _, p := range c.prefixes {
		if strings.HasPrefix(l, p) {
			return true
		}
	}
	return c.option.MatchString(l) || strings.HasSuffix(l, "?")
}

// matches evaluates d over its region of l, returning the matched text.
func (d dialog) matches(p *profile, l look) (string, bool) {
	switch d.Region {
	case regionWhole:
		return d.match.eval(strings.Join(l.plain, "\n"))
	case regionBottomLines:
		ne := nonEmpty(l.plain)
		return d.match.eval(strings.Join(ne[max(0, len(ne)-d.Lines):], "\n"))
	case regionFooterDialog:
		lead, ok := footerLead(p.chrome, *d.FooterDialog, nonEmpty(l.plain))
		if !ok {
			return "", false
		}
		return d.match.eval(lead)
	}
	return "", false
}

func nonEmpty(plain []string) []string {
	var out []string
	for _, l := range plain {
		if l = strings.TrimSpace(l); l != "" {
			out = append(out, l)
		}
	}
	return out
}

// footerLead finds the bottom dialog by its footer and returns its lead
// paragraph and question as one line: the last footer near the bottom with
// only chrome below it, its first option above it, and right above those a
// line starting with the lead prefix. A footer of an earlier dialog between
// them means the bottom one has no options.
func footerLead(c *chrome, f footerParams, lines []string) (string, bool) {
	foot := -1
	for i := len(lines) - 1; i >= 0 && i >= len(lines)-f.FooterReach; i-- {
		if strings.Contains(lines[i], c.footer) {
			foot = i
			break
		}
	}
	if foot < 0 || slices.ContainsFunc(lines[foot+1:], c.interactive) {
		return "", false
	}
	first := -1
	for i := foot - 1; i >= 0 && i >= foot-f.OptionsReach; i-- {
		if strings.Contains(lines[i], c.footer) {
			break
		}
		if c.firstOption.MatchString(lines[i]) {
			first = i
			break
		}
	}
	for w := first - 1; w >= 0 && w >= first-f.LeadReach; w-- {
		if strings.HasPrefix(lines[w], f.LeadPrefix) {
			return strings.Join(strings.Fields(strings.Join(lines[w:first], " ")), " "), true
		}
	}
	return "", false
}

// eval reports whether c matches region, and the text that matched.
func (c compiled) eval(region string) (string, bool) {
	switch {
	case c.contains != "":
		return c.contains, strings.Contains(region, c.contains)
	case c.re != nil:
		m := c.re.FindString(region)
		return m, c.re.MatchString(region)
	case c.lineRe != nil:
		for _, l := range strings.Split(region, "\n") {
			if m := c.lineRe.FindString(l); c.lineRe.MatchString(l) {
				return strings.TrimSpace(m), true
			}
		}
		return "", false
	case c.not != nil:
		_, ok := c.not.eval(region)
		return "", !ok
	case c.all != nil:
		text := ""
		for _, s := range c.all {
			t, ok := s.eval(region)
			if !ok {
				return "", false
			}
			if text == "" {
				text = t
			}
		}
		return text, true
	default:
		for _, s := range c.any {
			if t, ok := s.eval(region); ok {
				return t, true
			}
		}
		return "", false
	}
}

// after returns the cells after the first glyph on l, the anchor dropped.
// after is l's cells after its first glyph, and the column they start at.
func after(l line, glyph rune) (line, int, bool) {
	for i, c := range l {
		if c.ch == glyph {
			return append(line(nil), l[i+1:]...), i + 1, true
		}
	}
	return nil, 0, false
}

func trimmedStarts(l line, prefix string) bool {
	return strings.HasPrefix(strings.TrimLeftFunc(l.text(), unicode.IsSpace), prefix)
}

// isRule reports a horizontal rule: a line of box-drawing `─` only.
func isRule(l line) bool {
	t := strings.TrimSpace(l.text())
	return utf8.RuneCountInString(t) >= 10 && strings.Trim(t, "─") == ""
}

// isTopBorder reports an input box's top border: a plain rule, or, when
// titled borders are allowed (Claude Code draws a session title or Ink
// borderText in its top edge), a line starting with `─` or the title's
// single-space left pad and capped at the right with ` ─` (or Ink's
// start-aligned `─── <label> ───`).
func isTopBorder(l line, allowTitle bool) bool {
	if isRule(l) {
		return true
	}
	if !allowTitle || len(l) < 2 {
		return false
	}
	if l[0].ch != '─' && (l[0].ch != ' ' || unicode.IsSpace(l[1].ch)) {
		return false
	}
	t := strings.TrimSpace(l.text())
	if utf8.RuneCountInString(t) < 10 {
		return false
	}
	if strings.HasSuffix(t, " ─") {
		return true
	}
	return strings.HasPrefix(t, "─── ") && strings.HasSuffix(t, "─")
}

// lastIndex is the last line index matching pred, or -1.
func lastIndex(lines []line, pred func(int, line) bool) int {
	for i := len(lines) - 1; i >= 0; i-- {
		if pred(i, lines[i]) {
			return i
		}
	}
	return -1
}

// promptGlyphs end a shell's prompt: sh and bash ($, # for root), zsh (%),
// fish and csh (>), and the glyphs common prompt themes draw.
var promptGlyphs = []string{"$", "%", "#", ">", "❯", "➜", "λ", "»", "›", "➤", "▶", "∴"}

// promptShapes are the prompts the shell recognizer knows, each the text
// before its glyph and the glyphs that shell draws after it: a theme's glyph
// alone; user@host and a path (bash's Linux default, fish's); a bracketed one
// (Fedora's bash); macOS bash's host:dir user; a bare hostname (zsh's
// default); and a bare path (fish's and themes').
var promptShapes = []struct {
	before *regexp.Regexp
	glyphs string
}{
	{regexp.MustCompile(`^$`), "$%#>❯➜λ»›➤▶∴"},
	{regexp.MustCompile(`^[\w.-]+@[\w.-]+:[~/]\S*$`), "$#"},
	{regexp.MustCompile(`^[\w.-]+@[\w.-]+ [~/]\S*$`), ">$#"},
	{regexp.MustCompile(`^\[[\w.-]+@[\w.-]+ [^\]\s]+\]$`), "$#"},
	{regexp.MustCompile(`^[\w.-]+:\S+ [\w.-]+$`), "$#"},
	{regexp.MustCompile(`^[\w.-]+$`), "%#"},
	{regexp.MustCompile(`^[~/]\S*$`), ">$%❯➜"},
}

// shellPromptEmpty reports a freshly started shell waiting at an empty prompt
// it positively recognizes: the whole screen holds exactly one prompt glyph,
// it ends the last line with text on it, and what precedes it on that line
// is a known prompt shape.
//
// The screen alone cannot tell a prompt from a draft typed after one, so it
// accepts only what it can tell: a second glyph means a draft that ends in
// one, a multi-line draft or continuation prompt, or a command run before;
// an unknown line may hold a draft. Anything else is not empty, and nothing
// should be typed into it.
func shellPromptEmpty(plain []string) bool {
	last := -1
	for i := len(plain) - 1; i >= 0; i-- {
		if strings.TrimSpace(plain[i]) != "" {
			last = i
			break
		}
	}
	if last < 0 {
		return false
	}
	glyphs := 0
	for _, l := range plain[:last+1] {
		for _, g := range promptGlyphs {
			glyphs += strings.Count(l, g)
		}
	}
	if glyphs != 1 {
		return false
	}
	end := strings.TrimSpace(plain[last])
	for _, g := range promptGlyphs {
		if before, ok := strings.CutSuffix(end, g); ok {
			before = strings.TrimSpace(before)
			for _, shape := range promptShapes {
				if strings.Contains(shape.glyphs, g) && shape.before.MatchString(before) {
					return true
				}
			}
			return false
		}
	}
	return false
}
