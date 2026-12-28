package crew

import (
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"testing"
	"testing/fstest"
	"time"
)

func writePrompt(t *testing.T, path, text string) string {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// localLibrary is a library of a project and a user layer on disk, above the
// built-in one, as Load builds it.
func localLibrary(t *testing.T) (lib Library, project, user string) {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	project, user = filepath.Join(root, "project"), filepath.Join(root, "user")
	for _, d := range []string{project, user} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	lib = append(Library{{Name: "project", FS: os.DirFS(project), Dir: project}, {Name: "user", FS: os.DirFS(user), Dir: user}}, Builtin()...)
	return lib, project, user
}

// Local prompts layer over the built-in ones: a crew or role no built-in one
// names is read whole from the first local layer that has it, and a local
// file for a built-in crew or role adds to it, the built-in text first and
// whole, the built-in crew's lead and members its own.
func TestLocalPromptsLayerOverTheBuiltInOnes(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	l, project, user := localLibrary(t)
	designConv := writePrompt(t, filepath.Join(project, "design", Conventions), "PROJECT-DESIGN-CONVENTIONS")
	designArch := writePrompt(t, filepath.Join(project, "design", "architect.md"), "PROJECT-DESIGN-ARCHITECT")
	projectQA := writePrompt(t, filepath.Join(project, "roles", "qa.md"), "PROJECT-QA")
	writePrompt(t, filepath.Join(user, "roles", "qa.md"), "USER-QA")
	userReviewer := writePrompt(t, filepath.Join(user, "roles", "reviewer.md"), "USER-REVIEWER")
	soloConv := writePrompt(t, filepath.Join(user, "solo", Conventions), "---\nlead: implementer\nmembers: implementer, qa\n---\nUSER-SOLO")
	writePrompt(t, filepath.Join(user, "duo", Conventions), "DUO, led by the default")

	for _, tc := range []struct{ crew, role, base, local, additions string }{
		{"design", "architect", "You are an architect.", "PROJECT-DESIGN-ARCHITECT", designArch},
		{"", "reviewer", "You are the reviewer.", "USER-REVIEWER", userReviewer},
		{"solo", "reviewer", "You are the reviewer.", "USER-REVIEWER", userReviewer},
		{"design", "implementer", "You are the implementer.", "", ""},
	} {
		p, ok, err := l.Role(tc.crew, tc.role)
		if err != nil || !ok || !strings.HasPrefix(p.Text, tc.base) || p.Path != "" || p.Additions != tc.additions || p.Local != tc.local {
			t.Errorf("Role(%q, %q) = %+v %v %v, want the built-in %q apart from additions %q", tc.crew, tc.role, p, ok, err, tc.base, tc.additions)
			continue
		}
		if strings.Contains(p.Text, "PROJECT-") || strings.Contains(p.Text, "USER-") {
			t.Errorf("Role(%q, %q) mixes its additions into the built-in text:\n%s", tc.crew, tc.role, p.Text)
		}
		if full := p.Full(); tc.local != "" && (!strings.HasPrefix(full, p.Text) || !strings.HasSuffix(full, "## Local additions ("+tc.additions+"; the built-in text above wins where they differ)\n\n"+tc.local)) {
			t.Errorf("Role(%q, %q).Full() does not end with its additions:\n%s", tc.crew, tc.role, full)
		}
	}
	if p, ok, err := l.Role("", "qa"); err != nil || !ok || p.Text != "PROJECT-QA" || p.Path != projectQA || p.Additions != "" {
		t.Errorf("custom role qa: %+v %v %v, want the project's whole", p, ok, err)
	}
	if p, ok, err := l.Role("solo", "qa"); err != nil || !ok || p.Text != "PROJECT-QA" {
		t.Errorf("qa in solo: %+v %v %v", p, ok, err)
	}
	c, ok, err := l.Crew("design")
	if err != nil || !ok || c.Lead != "architect" || !strings.HasPrefix(c.Conventions.Text, "This crew argues") ||
		c.Conventions.Local != "PROJECT-DESIGN-CONVENTIONS" || c.Conventions.Additions != designConv {
		t.Errorf("design: %+v %v %v", c, ok, err)
	}
	c, ok, err = l.Crew("solo")
	if err != nil || !ok || c.Lead != "implementer" || strings.Join(c.Members, ",") != "implementer,qa" || c.Conventions.Text != "USER-SOLO" || c.Conventions.Path != soloConv {
		t.Errorf("solo: %+v %v %v", c, ok, err)
	}
	if c, ok, err := l.Crew("duo"); err != nil || !ok || c.Lead != CustomLead {
		t.Errorf("a custom crew naming no lead: %+v %v %v, want lead %s", c, ok, err, CustomLead)
	}
	if _, ok, _ := l.Crew("nosuch"); ok {
		t.Error("crew nosuch found")
	}
	for _, role := range []string{"", "team-conventions", "nosuch"} {
		if _, ok, _ := l.Role("design", role); ok {
			t.Errorf("%q must not resolve to a role prompt", role)
		}
	}
	entries, err := l.List()
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]Entry{}
	for _, e := range entries {
		got[e.Crew] = e
	}
	if e := got["design"]; e.Layer != "built-in" || e.Lead != "architect" || !slices.Contains(e.Roles, "architect") {
		t.Errorf("design: %+v", e)
	}
	if e := got["solo"]; e.Layer != "user" || !e.Conventions || e.Lead != "implementer" {
		t.Errorf("solo: %+v", e)
	}
	if e := got[""]; e.Layer != "built-in" || strings.Join(e.Roles, ",") != "architect,consultant,coordinator,implementer,personal,qa,reviewer" {
		t.Errorf("shared roles: %+v", e)
	}
	if ig, err := l.Ignored(); err != nil || len(ig) != 0 {
		t.Errorf("ignored: %+v %v", ig, err)
	}
}

// A protected role's prompt is built in only; a local crew may not name
// one, nor redeclare a built-in crew's lead or members; a name that is not
// a crew or role name, a symbolic link out of its layer, a file another
// user could write, and an oversize file are never read; each is listed by
// Ignored, and none is reached by a name with a path in it.
func TestLocalPromptsCannotWeakenTheBuiltInGuards(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	l, project, user := localLibrary(t)
	writePrompt(t, filepath.Join(project, "roles", "personal.md"), "SHADOW-PERSONAL")
	writePrompt(t, filepath.Join(user, "hub", "consultant.md"), "SHADOW-CONSULTANT")
	for _, role := range []string{"personal", "consultant"} {
		builtin, _, _ := Builtin().Role("", role)
		for _, crew := range []string{"", "hub"} {
			p, ok, err := l.Role(crew, role)
			if err != nil || !ok || p.Text != builtin.Text || p.Path != "" || p.Additions != "" {
				t.Errorf("Role(%q, %s) = %+v %v %v, want the built-in prompt alone", crew, role, p, ok, err)
			}
		}
	}
	writePrompt(t, filepath.Join(project, "evil", Conventions), "---\nlead: personal\n---\nEVIL")
	evilTester := writePrompt(t, filepath.Join(project, "evil", "tester.md"), "EVIL-TESTER")
	if _, _, err := l.Crew("evil"); err == nil || !strings.Contains(err.Error(), "never joins a crew") {
		t.Errorf("a crew led by personal: %v", err)
	}
	writePrompt(t, filepath.Join(project, "mixed", Conventions), "---\nlead: implementer\nmembers: implementer, consultant\n---\nMIXED")
	if _, _, err := l.Crew("mixed"); err == nil {
		t.Error("a crew with a consultant member loaded")
	}
	writePrompt(t, filepath.Join(project, "arch", Conventions), "---\nlead: architect\n---\nARCH")
	if _, _, err := l.Crew("arch"); err == nil || !strings.Contains(err.Error(), "led by implementer") {
		t.Errorf("a custom crew led by an architect: %v", err)
	}
	// A rejected header on a built-in crew leaves the built-in crew whole,
	// and a malformed custom crew is left out of the list, not failing it.
	writePrompt(t, filepath.Join(user, "design", Conventions), "---\nlead: architect\nmembers: architect, architect\n---\nTAKEOVER")
	builtinDesign, _, _ := Builtin().Crew("design")
	if c, ok, err := l.Crew("design"); err != nil || !ok || c.Lead != "architect" || c.Conventions.Text != builtinDesign.Conventions.Text || c.Conventions.Additions != "" {
		t.Errorf("design under a local header: %+v %v %v, want the built-in crew alone", c, ok, err)
	}
	listed, err := l.List()
	if err != nil {
		t.Fatalf("crew list over malformed local crews: %v", err)
	}
	for _, e := range listed {
		if slices.Contains([]string{"evil", "mixed", "arch"}, e.Crew) {
			t.Errorf("listed malformed crew %+v", e)
		}
		if e.Crew == "design" && (e.Lead != "architect" || e.Layer != "built-in") {
			t.Errorf("design listed as %+v", e)
		}
	}
	if scoped, err := l.IgnoredFor("design", "architect"); err != nil || len(scoped) != 1 || !strings.Contains(scoped[0].Reason, "built in") {
		t.Errorf("IgnoredFor design: %+v %v", scoped, err)
	}
	for _, f := range []string{evilTester, filepath.Join(user, "design", Conventions), filepath.Join(project, "evil", Conventions), filepath.Join(project, "mixed", Conventions), filepath.Join(project, "arch", Conventions)} {
		if err := os.Remove(f); err != nil {
			t.Fatal(err)
		}
	}

	secret := writePrompt(t, filepath.Join(filepath.Dir(project), "secret.txt"), "SECRET-TOKEN")
	if err := os.Symlink(secret, filepath.Join(project, "roles", "qa.md")); err != nil {
		t.Fatal(err)
	}
	shared := writePrompt(t, filepath.Join(project, "roles", "writer.md"), "SHARED-WRITER")
	if err := os.Chmod(shared, 0o620); err != nil {
		t.Fatal(err)
	}
	writePrompt(t, filepath.Join(project, "roles", "big.md"), strings.Repeat("x", MaxPrompt+1))
	writePrompt(t, filepath.Join(project, "roles", "Bad_Name.md"), "BAD")
	for _, role := range []string{"qa", "writer", "big", "Bad_Name"} {
		if p, ok, err := l.Role("", role); ok || err != nil {
			t.Errorf("Role(%s) = %+v %v %v, want not read", role, p, ok, err)
		}
	}
	for _, tc := range [][2]string{{"../" + filepath.Base(project), "qa"}, {"", "../roles/qa"}, {"..", "reviewer"}} {
		if p, ok, _ := l.Role(tc[0], tc[1]); ok && p.Text != "" && p.Additions != "" {
			t.Errorf("Role(%q, %q) read %+v", tc[0], tc[1], p)
		}
	}
	if _, ok, _ := l.Crew("../project/evil"); ok {
		t.Error("a crew name with a path was read")
	}

	ignored, err := l.Ignored()
	if err != nil {
		t.Fatal(err)
	}
	reasons := map[string]string{}
	for _, ig := range ignored {
		reasons[filepath.Base(filepath.Dir(ig.Path))+"/"+filepath.Base(ig.Path)] = ig.Reason
	}
	for file, want := range map[string]string{
		"roles/personal.md": "protected",
		"hub/consultant.md": "protected",
		"roles/qa.md":       "does not resolve to a file inside",
		"roles/writer.md":   "writable by others",
		"roles/big.md":      "over",
		"roles/Bad_Name.md": "not a crew or role name",
	} {
		if !strings.Contains(reasons[file], want) {
			t.Errorf("ignored %s: %q, want %q (all: %v)", file, reasons[file], want, reasons)
		}
	}
	entries, err := l.List()
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		for _, r := range e.Roles {
			if slices.Contains([]string{"qa", "writer", "big", "Bad_Name", "bad_name"}, r) {
				t.Errorf("listed unreadable role %s in %+v", r, e)
			}
		}
	}
	scoped, err := l.IgnoredFor("", "qa")
	if err != nil || len(scoped) != 1 || !strings.HasSuffix(scoped[0].Path, "roles/qa.md") {
		t.Errorf("IgnoredFor qa: %+v %v", scoped, err)
	}
}

// The built-in prompts are the five roles and the design crew, each small,
// and none names a harness: a harness's quirks come from the adapter, for
// that harness only (core.HarnessNote).
func TestBuiltinCrewsAreCompleteAndSmall(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	l := Load("")
	entries, err := l.List()
	if err != nil {
		t.Fatal(err)
	}
	var crews []string
	got := map[string]Entry{}
	for _, e := range entries {
		got[e.Crew] = e
		if e.Crew != "" {
			crews = append(crews, e.Crew)
		}
	}
	if strings.Join(crews, ",") != "design" || !got["design"].Conventions {
		t.Errorf("crews %v: %+v", crews, got["design"])
	}
	if roles := strings.Join(got[""].Roles, ","); roles != "architect,consultant,coordinator,implementer,personal,reviewer" {
		t.Errorf("shared roles: %s", roles)
	}
	harness := regexp.MustCompile(`(?i)\b(claude|codex|agy|antigravity|gemini|pi)\b`)
	for _, e := range entries {
		for _, r := range e.Roles {
			p, ok, err := l.Role(e.Crew, r)
			if err != nil || !ok || len(p.Text) > 3000 {
				t.Errorf("role %s/%s: %d bytes, ok %v, %v", e.Crew, r, len(p.Text), ok, err)
			}
			if m := harness.FindString(p.Text); m != "" {
				t.Errorf("role %s/%s names harness %q", e.Crew, r, m)
			}
		}
		if e.Conventions {
			p, _, _ := l.Conventions(e.Crew)
			if len(p.Text) > 3000 {
				t.Errorf("conventions of %s: %d bytes", e.Crew, len(p.Text))
			}
			if m := harness.FindString(p.Text); m != "" {
				t.Errorf("conventions of %s name harness %q", e.Crew, m)
			}
		}
	}
}

// A project's routing.toml is found from any directory below it, while
// its prompt files are not read.
func TestProjectCrewsAreFoundAboveTheAgentsDirectory(t *testing.T) {
	root := t.TempDir()
	crews := filepath.Join(root, ".agents", "crews")
	deep := filepath.Join(root, "app", "src")
	for _, d := range []string{filepath.Join(crews, "roles"), deep} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(crews, "roles", "reviewer.md"), []byte("project reviewer"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(crews, RoutingFile), []byte("[role.reviewer]\nharness = [\"pi\"]\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	if r, err := Load(deep).Routing("reviewer"); err != nil || r.Layer != "project" {
		t.Fatalf("project routing from a subdirectory: %+v %v", r, err)
	}
	if p, ok, err := Load(deep).Role("", "reviewer"); err != nil || !ok || p.Text == "project reviewer" {
		t.Fatalf("a project role prompt was read: %+v %v %v", p, ok, err)
	}
}

func TestNameFoldsTabLabels(t *testing.T) {
	for in, want := range map[string]string{"Pair": "pair", "ship it!": "ship-it", "../etc": "etc", "Window 82b616eb": "window-82b616eb", "": ""} {
		if got := Name(in); got != want {
			t.Errorf("Name(%q) = %q, want %q", in, got, want)
		}
	}
}

// A crew's header declares who leads and who it is made of; the briefing an
// agent reads never shows it.
func TestCrewHeaderDeclaresItsShape(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	l := Load("")
	for name, want := range map[string]struct {
		lead    string
		members []string
	}{
		"design": {"architect", []string{"architect", "architect"}},
	} {
		c, ok, err := l.Crew(name)
		if err != nil || !ok || c.Lead != want.lead || !slices.Equal(c.Members, want.members) {
			t.Errorf("%s: %+v %v %v, want %v", name, c, ok, err, want)
		}
		if strings.Contains(c.Conventions.Text, "lead:") || strings.HasPrefix(c.Conventions.Text, "---") || !strings.HasPrefix(c.Conventions.Text, "This crew") {
			t.Errorf("%s: the header reached the conventions: %q", name, c.Conventions.Text[:40])
		}
		if p, _, _ := l.Conventions(name); p.Text != c.Conventions.Text {
			t.Errorf("%s: Conventions and Crew disagree", name)
		}
	}
	entries, err := l.List()
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if e.Crew == "design" && (e.Lead != "architect" || !slices.Equal(e.Members, []string{"architect", "architect"})) {
			t.Errorf("listed design: %+v", e)
		}
	}
}

func TestCrewHeaders(t *testing.T) {
	for text, want := range map[string]struct {
		lead, body string
		members    []string
		bad        bool
	}{
		"no header": {body: "no header"},
		"---\nlead: Lead\nmembers: a, B ,\n---\nbody": {lead: "lead", members: []string{"a", "b"}, body: "body"},
		"---\n\nlead: x\n---\n":                       {lead: "x"},
		"---\nlead: x\nbody":                          {bad: true},
		"---\nleader: x\n---\nbody":                   {bad: true},
		"---\njust words\n---\nbody":                  {bad: true},
	} {
		lead, members, body, err := parseHeader(text)
		if (err != nil) != want.bad {
			t.Errorf("%q: err %v", text, err)
			continue
		}
		if !want.bad && (lead != want.lead || !slices.Equal(members, want.members) || body != want.body) {
			t.Errorf("%q: %q %v %q", text, lead, members, body)
		}
	}
	bad := Library{{Name: "built-in", FS: fstest.MapFS{"x/team-conventions.md": {Data: []byte("---\nleader: y\n---\n")}}}}
	if _, _, err := bad.Crew("x"); err == nil || !strings.Contains(err.Error(), "x/team-conventions.md") {
		t.Errorf("a broken header is not reported with its file: %v", err)
	}
}

// A crew name is read whole, a hyphenated one included, and other
// characters fold to "-".
func TestCrewName(t *testing.T) {
	if Name("ship-topic") != "ship-topic" || Name("Pair") != "pair" {
		t.Errorf("Name: %q, %q", Name("ship-topic"), Name("Pair"))
	}
	if Name("ship | login") != "ship-login" {
		t.Errorf("Name changed: %q", Name("ship | login"))
	}
}

func TestPurposeSaysMoreThanWhoItIs(t *testing.T) {
	for text, want := range map[string]string{
		"You are QA. You run the candidate the way a user would. Then report.": "You are QA. You run the candidate the way a user would.",
		"This tab is a two-agent loop: the implementer builds. More.\n\n1. x":  "This tab is a two-agent loop: the implementer builds.",
		"One line\nwrapped here.\n\nSecond paragraph.":                         "One line wrapped here.",
		"": "",
	} {
		if got := Purpose(text); got != want {
			t.Errorf("Purpose(%q) = %q, want %q", text, got, want)
		}
	}
}

// A special file is refused without being opened, so it cannot stall a
// briefing; IgnoredFor looks only at the files of the role it is asked
// about; and a name is read only as spelt on disk, so on a case-insensitive
// volume roles/QA.md is not roles/qa.md: it is ignored for its name.
func TestLocalPromptsAreReadOnlyAsSpeltAndNeverBlock(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	l, project, _ := localLibrary(t)
	writePrompt(t, filepath.Join(project, "roles", "Tester.md"), "TESTER")
	if err := syscall.Mkfifo(filepath.Join(project, "roles", "qa.md"), 0o600); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		if p, ok, err := l.Role("", "qa"); ok || err != nil {
			t.Errorf("Role(qa) over a FIFO: %+v %v %v", p, ok, err)
		}
		if ig, err := l.IgnoredFor("", "qa"); err != nil || len(ig) != 1 || !strings.Contains(ig[0].Reason, "not a regular file") {
			t.Errorf("IgnoredFor(qa) over a FIFO: %+v %v", ig, err)
		}
		if ig, err := l.IgnoredFor("", "reviewer"); err != nil || len(ig) != 0 {
			t.Errorf("IgnoredFor(reviewer) looked at other roles' files: %+v %v", ig, err)
		}
		if _, err := l.List(); err != nil {
			t.Errorf("List over a FIFO: %v", err)
		}
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("reading the local prompts blocked on a FIFO")
	}
	if p, ok, err := l.Role("", "tester"); ok || err != nil {
		t.Errorf("roles/Tester.md read as tester: %+v %v %v", p, ok, err)
	}
	entries, err := l.List()
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if slices.Contains(e.Roles, "tester") || slices.Contains(e.Roles, "Tester") {
			t.Errorf("listed %+v", e)
		}
	}
	if ig, err := l.IgnoredFor("", "tester"); err != nil || len(ig) != 1 || !strings.Contains(ig[0].Reason, "not a crew or role name") {
		t.Errorf("IgnoredFor(tester): %+v %v", ig, err)
	}
}

// A defect next to the task is fixed on the spot when it is small: the
// implementer is told so, and the reviewer does not flag it as unasked for.
func TestTheRolesAgreeOnASmallFixNextToTheTask(t *testing.T) {
	l := Load("")
	for role, want := range map[string]string{
		"implementer": "Fix a trivial defect nearby in its own change",
		"reviewer":    "but not a small checked fix in its own commit",
	} {
		if p, ok, err := l.Role("", role); err != nil || !ok || !strings.Contains(p.Text, want) {
			t.Errorf("the %s's prompt does not say %q (%v)", role, want, err)
		}
	}
}
