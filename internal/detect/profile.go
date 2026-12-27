package detect

import (
	"bytes"
	"embed"
	"errors"
	"fmt"
	"io/fs"
	"path"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/pelletier/go-toml/v2"
)

// The profiles ship inside the binary: a rule change is a release, never a
// local file a bad edit could turn into a keystroke on a dialog.
//
//go:embed profiles/*.toml
var embedded embed.FS

// Harnesses whose profiles must exist, and nothing else: an extra or missing
// profile fails construction.
var supported = []string{"agy", "claude", "codex", "pi", "shell"}

// profileFile is one profiles/<harness>.toml, decoded strictly.
type profileFile struct {
	Harness         harnessSection   `toml:"harness"`
	PromptBox       promptBoxSection `toml:"prompt_box"`
	Chrome          *chromeSection   `toml:"dialog_chrome"`
	StatusOverrides []overrideRule   `toml:"status_overrides"`
	Dialogs         []dialogRule     `toml:"dialogs"`
	States          []stateDecl      `toml:"states"`
}

type harnessSection struct {
	Kind             string   `toml:"kind"`
	OSCApps          []string `toml:"osc_apps"`
	OSCWorkingIsTurn bool     `toml:"osc_working_is_turn"`
	MaxQuiet         string   `toml:"max_quiet"`
	// BackgroundWorkMsg matches the whole message of the working status the
	// harness leaves once its turn is over and only commands it started still
	// run (Verdict.BackgroundWork). It needs osc_working_is_turn: where
	// working never implies a turn, there is nothing to tell apart.
	BackgroundWorkMsg string `toml:"background_work_msg"`
}

type promptBoxSection struct {
	ID         string   `toml:"id"`
	Recognizer string   `toml:"recognizer"`
	Glyph      string   `toml:"glyph"`
	TitledTop  bool     `toml:"titled_top"`
	IgnoreDim  bool     `toml:"ignore_dim"`
	IgnoreFg   []string `toml:"ignore_fg"`
	// HintInkBelow says the harness paints hints in its box in the inks of
	// the chrome below the box (ruled only): every foreground but the
	// default drawn there is hint ink on that screen (profile.boxInk).
	HintInkBelow bool `toml:"hint_ink_below"`
	BelowGuard   bool `toml:"below_guard"`
	// BreakAfter lists the characters besides a space after which the
	// harness's renderer may wrap a line (measured from its captures).
	BreakAfter string `toml:"break_after"`
	// WrapMargin is the range of columns, [least, most], the renderer may
	// leave unused at the box's right edge when it wraps. Unmeasured, it is
	// [0, 2]; a wrapped capture narrows it.
	WrapMargin []int `toml:"wrap_margin"`
}

// chromeSection is how a harness draws the parts of a dialog that are not
// its message: what starts a line waiting for input, a numbered option, and
// the footer that closes a dialog.
type chromeSection struct {
	InteractivePrefixes []string `toml:"interactive_prefixes"`
	OptionRegex         string   `toml:"option_regex"`
	FirstOptionRegex    string   `toml:"first_option_regex"`
	Footer              string   `toml:"footer"`
}

type overrideRule struct {
	ID            string   `toml:"id"`
	State         string   `toml:"state"`
	Kind          string   `toml:"kind"`
	Msg           string   `toml:"msg"`
	Box           []string `toml:"box"`
	WithoutDialog bool     `toml:"without_dialog"`
	Effect        string   `toml:"effect"`
}

type dialogRule struct {
	ID               string        `toml:"id"`
	Kind             string        `toml:"kind"`
	Trust            string        `toml:"trust"`
	SelfDenying      bool          `toml:"self_denying"`
	SuppressEmptyBox bool          `toml:"suppress_empty_box"`
	UnlessBox        []string      `toml:"unless_box"`
	Region           string        `toml:"region"`
	Lines            int           `toml:"lines"`
	FooterDialog     *footerParams `toml:"footer_dialog"`
	Match            predicate     `toml:"match"`
}

// footerParams locate a dialog by its footer: the last footer within
// FooterReach lines of the bottom with only the pane's chrome below it, its
// first option within OptionsReach lines above, and a lead paragraph starting
// with LeadPrefix within LeadReach lines above that. The match predicates read
// that lead paragraph and the question after it, joined into one line.
type footerParams struct {
	FooterReach  int    `toml:"footer_reach"`
	OptionsReach int    `toml:"options_reach"`
	LeadPrefix   string `toml:"lead_prefix"`
	LeadReach    int    `toml:"lead_reach"`
}

// predicate is herdr-shaped: exactly one of its fields is set.
type predicate struct {
	Contains  string      `toml:"contains"`
	Regex     string      `toml:"regex"`
	LineRegex string      `toml:"line_regex"`
	Any       []predicate `toml:"any"`
	All       []predicate `toml:"all"`
	Not       *predicate  `toml:"not"`
}

// stateDecl is one state the harness can show. A state the harness cannot
// show, or that no consumer applies to, is declared with Unsupported naming
// why; every other state needs a fixture (testdata/fixtures.toml).
type stateDecl struct {
	Name        string `toml:"name"`
	Unsupported string `toml:"unsupported"`
}

// Recognizers are engine code, a closed set: box geometry and styled cells
// cannot be written as text patterns.
const (
	recRuled        = "ruled"
	recGlyphBg      = "glyph_bg_continuation"
	recBetweenRules = "between_rules"
	recShellPrompt  = "shell_prompt"
	recNone         = "none"
)

const (
	regionWhole        = "whole"
	regionBottomLines  = "bottom_non_empty_lines"
	regionFooterDialog = "footer_dialog"
)

// profile is a validated, compiled profile.
type profile struct {
	kind     string
	oscApps  []string
	tuning   Tuning
	box      promptBoxSection
	ignoreFg map[string]bool
	chrome   *chrome
	override []override
	dialogs  []dialog
	states   []stateDecl
	// background is background_work_msg compiled, nil when undeclared.
	background *regexp.Regexp
}

type chrome struct {
	prefixes    []string
	option      *regexp.Regexp
	firstOption *regexp.Regexp
	footer      string
}

type override struct {
	overrideRule
	box map[Box]bool
}

type dialog struct {
	dialogRule
	unless map[Box]bool
	match  compiled
}

// compiled is a predicate with its regular expressions compiled.
type compiled struct {
	contains string
	re       *regexp.Regexp
	lineRe   *regexp.Regexp
	any, all []compiled
	not      *compiled
}

// registry holds every harness's profile.
type registry struct {
	byKind map[string]*profile
	byApp  map[string]string
}

var loaded, loadErr = load(embedded, "profiles")

// load reads and validates every profile under dir of fsys.
func load(fsys fs.FS, dir string) (*registry, error) {
	entries, err := fs.ReadDir(fsys, dir)
	if err != nil {
		return nil, err
	}
	r := &registry{byKind: map[string]*profile{}, byApp: map[string]string{}}
	for _, e := range entries {
		if e.IsDir() || path.Ext(e.Name()) != ".toml" {
			continue
		}
		b, err := fs.ReadFile(fsys, path.Join(dir, e.Name()))
		if err != nil {
			return nil, err
		}
		p, err := parseProfile(b)
		if err != nil {
			return nil, fmt.Errorf("profile %s: %w", e.Name(), err)
		}
		if want := strings.TrimSuffix(e.Name(), ".toml"); p.kind != want {
			return nil, fmt.Errorf("profile %s: kind %q does not match its file name", e.Name(), p.kind)
		}
		if _, dup := r.byKind[p.kind]; dup {
			return nil, fmt.Errorf("profile %s: duplicate harness %q", e.Name(), p.kind)
		}
		r.byKind[p.kind] = p
		for _, app := range p.oscApps {
			if other, dup := r.byApp[app]; dup {
				return nil, fmt.Errorf("profile %s: OSC app %q already names %s: identification would be ambiguous", e.Name(), app, other)
			}
			r.byApp[app] = p.kind
		}
	}
	var have []string
	for k := range r.byKind {
		have = append(have, k)
	}
	slices.Sort(have)
	if !slices.Equal(have, supported) {
		return nil, fmt.Errorf("profiles for %v, want exactly %v", have, supported)
	}
	return r, nil
}

func parseProfile(b []byte) (*profile, error) {
	var f profileFile
	dec := toml.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&f); err != nil {
		var strict *toml.StrictMissingError
		if errors.As(err, &strict) {
			return nil, fmt.Errorf("unknown field: %s", strict.String())
		}
		return nil, err
	}
	h := f.Harness
	if h.Kind == "" {
		return nil, errors.New("[harness] kind is required")
	}
	p := &profile{kind: h.Kind, oscApps: h.OSCApps, box: f.PromptBox, states: f.States}
	p.tuning.OSCWorkingIsTurn = h.OSCWorkingIsTurn
	if h.MaxQuiet != "" {
		d, err := time.ParseDuration(h.MaxQuiet)
		if err != nil || d <= 0 {
			return nil, fmt.Errorf("[harness] max_quiet %q: want a positive duration", h.MaxQuiet)
		}
		p.tuning.MaxQuiet = d
	}
	if h.BackgroundWorkMsg != "" {
		p.tuning.TellsBackgroundWork = true
		if !h.OSCWorkingIsTurn {
			return nil, errors.New("[harness] background_work_msg needs osc_working_is_turn")
		}
		if !strings.HasPrefix(h.BackgroundWorkMsg, "^") || !strings.HasSuffix(h.BackgroundWorkMsg, "$") {
			return nil, errors.New("[harness] background_work_msg must match the whole message (^...$)")
		}
		var err error
		if p.background, err = compileRe(h.BackgroundWorkMsg, "[harness] background_work_msg"); err != nil {
			return nil, err
		}
	}
	ids := map[string]bool{}
	claim := func(id string) error {
		if id == "" {
			return errors.New("a rule has no id")
		}
		if !strings.HasPrefix(id, h.Kind+".") {
			return fmt.Errorf("rule id %q: want the prefix %q", id, h.Kind+".")
		}
		if ids[id] {
			return fmt.Errorf("duplicate rule id %q", id)
		}
		ids[id] = true
		return nil
	}
	if err := validateBox(p, claim); err != nil {
		return nil, err
	}
	if c := f.Chrome; c != nil {
		ch := &chrome{prefixes: c.InteractivePrefixes, footer: c.Footer}
		var err error
		if ch.option, err = compileRe(c.OptionRegex, "dialog_chrome option_regex"); err != nil {
			return nil, err
		}
		if ch.firstOption, err = compileRe(c.FirstOptionRegex, "dialog_chrome first_option_regex"); err != nil {
			return nil, err
		}
		if c.Footer == "" || len(c.InteractivePrefixes) == 0 {
			return nil, errors.New("[dialog_chrome] needs footer and interactive_prefixes")
		}
		p.chrome = ch
	}
	if p.box.BelowGuard && p.chrome == nil {
		return nil, errors.New("[prompt_box] below_guard needs [dialog_chrome]")
	}
	for _, d := range f.Dialogs {
		if err := claim(d.ID); err != nil {
			return nil, err
		}
		cd, err := compileDialog(d, p)
		if err != nil {
			return nil, fmt.Errorf("dialog %s: %w", d.ID, err)
		}
		p.dialogs = append(p.dialogs, cd)
	}
	for _, o := range f.StatusOverrides {
		if err := claim(o.ID); err != nil {
			return nil, err
		}
		if o.State == "" {
			return nil, fmt.Errorf("status override %s: state is required", o.ID)
		}
		if o.Effect != string(OverrideAtRest) {
			return nil, fmt.Errorf("status override %s: unknown effect %q", o.ID, o.Effect)
		}
		boxes, err := boxSet(o.Box)
		if err != nil {
			return nil, fmt.Errorf("status override %s: %w", o.ID, err)
		}
		if len(boxes) == 0 {
			return nil, fmt.Errorf("status override %s: box is required: an override with no box evidence would read the status alone", o.ID)
		}
		p.override = append(p.override, override{overrideRule: o, box: boxes})
	}
	seen := map[string]bool{}
	for _, s := range f.States {
		if s.Name == "" || seen[s.Name] {
			return nil, fmt.Errorf("state %q: empty or duplicate", s.Name)
		}
		seen[s.Name] = true
	}
	if len(f.States) == 0 {
		return nil, errors.New("no [[states]] declared")
	}
	return p, nil
}

func validateBox(p *profile, claim func(string) error) error {
	b := p.box
	if err := claim(b.ID); err != nil {
		return fmt.Errorf("[prompt_box]: %w", err)
	}
	p.ignoreFg = map[string]bool{}
	for _, fg := range b.IgnoreFg {
		p.ignoreFg[fg] = true
	}
	if b.HintInkBelow && b.Recognizer != recRuled {
		return fmt.Errorf("[prompt_box] hint_ink_below needs the %s recognizer, which draws a bottom rule", recRuled)
	}
	switch b.Recognizer {
	case recRuled, recGlyphBg:
		if len([]rune(b.Glyph)) != 1 {
			return fmt.Errorf("[prompt_box] %s needs a one-character glyph", b.Recognizer)
		}
	case recBetweenRules, recShellPrompt, recNone:
		if b.Glyph != "" {
			return fmt.Errorf("[prompt_box] %s takes no glyph", b.Recognizer)
		}
	default:
		return fmt.Errorf("[prompt_box] unknown recognizer %q", b.Recognizer)
	}
	if b.TitledTop && b.Recognizer != recRuled {
		return errors.New("[prompt_box] titled_top applies to the ruled recognizer only")
	}
	if b.BelowGuard && b.Recognizer != recRuled {
		return errors.New("[prompt_box] below_guard applies to the ruled recognizer only")
	}
	if strings.IndexFunc(b.BreakAfter, unicode.IsSpace) >= 0 {
		return errors.New("[prompt_box] break_after lists characters other than spaces")
	}
	if m := b.WrapMargin; m != nil && (len(m) != 2 || m[0] < 0 || m[0] > m[1]) {
		return errors.New("[prompt_box] wrap_margin is [least, most] with 0 <= least <= most")
	}
	return nil
}

func compileDialog(d dialogRule, p *profile) (dialog, error) {
	out := dialog{dialogRule: d}
	switch DialogKind(d.Kind) {
	case DialogTrust:
		if !slices.Contains([]string{TrustFolder, TrustSettings, TrustMCP, TrustHooks}, d.Trust) {
			return out, fmt.Errorf("trust %q: want folder, settings, mcp or hooks", d.Trust)
		}
	case DialogPermissionCountdown:
		if d.Trust != "" {
			return out, errors.New("trust applies to trust dialogs only")
		}
	default:
		return out, fmt.Errorf("unknown kind %q", d.Kind)
	}
	switch d.Region {
	case regionWhole:
		if d.Lines != 0 || d.FooterDialog != nil {
			return out, errors.New("region whole takes no lines or footer_dialog")
		}
	case regionBottomLines:
		if d.Lines <= 0 || d.FooterDialog != nil {
			return out, errors.New("region bottom_non_empty_lines needs lines > 0")
		}
	case regionFooterDialog:
		f := d.FooterDialog
		if f == nil || f.FooterReach <= 0 || f.OptionsReach <= 0 || f.LeadReach <= 0 || f.LeadPrefix == "" {
			return out, errors.New("region footer_dialog needs [footer_dialog] with every reach > 0 and lead_prefix")
		}
		if p.chrome == nil {
			return out, errors.New("region footer_dialog needs [dialog_chrome]")
		}
	default:
		return out, fmt.Errorf("unknown region %q", d.Region)
	}
	var err error
	if out.unless, err = boxSet(d.UnlessBox); err != nil {
		return out, err
	}
	out.match, err = compilePredicate(d.Match)
	return out, err
}

func compilePredicate(pr predicate) (compiled, error) {
	set := 0
	for _, on := range []bool{pr.Contains != "", pr.Regex != "", pr.LineRegex != "", pr.Any != nil, pr.All != nil, pr.Not != nil} {
		if on {
			set++
		}
	}
	if set != 1 {
		return compiled{}, fmt.Errorf("a predicate sets %d operators, want exactly one (contains, regex, line_regex, any, all, not)", set)
	}
	var c compiled
	var err error
	switch {
	case pr.Contains != "":
		c.contains = pr.Contains
	case pr.Regex != "":
		c.re, err = compileRe(pr.Regex, "regex")
	case pr.LineRegex != "":
		c.lineRe, err = compileRe(pr.LineRegex, "line_regex")
	case pr.Not != nil:
		var n compiled
		n, err = compilePredicate(*pr.Not)
		c.not = &n
	default:
		list := pr.Any
		if pr.All != nil {
			list = pr.All
		}
		if len(list) == 0 {
			return c, errors.New("any/all needs at least one predicate")
		}
		for _, sub := range list {
			s, err := compilePredicate(sub)
			if err != nil {
				return c, err
			}
			if pr.All != nil {
				c.all = append(c.all, s)
			} else {
				c.any = append(c.any, s)
			}
		}
	}
	return c, err
}

func compileRe(src, what string) (*regexp.Regexp, error) {
	if src == "" {
		return nil, fmt.Errorf("%s is required", what)
	}
	re, err := regexp.Compile(src)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", what, err)
	}
	return re, nil
}

func boxSet(names []string) (map[Box]bool, error) {
	out := map[Box]bool{}
	for _, n := range names {
		b, ok := parseBox(n)
		if !ok {
			return nil, fmt.Errorf("box %q: want missing, empty or draft", n)
		}
		out[b] = true
	}
	return out, nil
}
