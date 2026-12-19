package hub

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/loaful/corex/internal/fault"
)

func TestConfigPathUsesCorexAndIgnoresLegacyConfigDir(t *testing.T) {
	home := t.TempDir()
	xdg := filepath.Join(home, "xdg")
	legacyHub := filepath.Join(home, "legacy-hub")
	if err := os.MkdirAll(legacyHub, 0o700); err != nil {
		t.Fatal(err)
	}
	legacyCfg := filepath.Join(xdg, "rex-amq-adapter", "config.toml")
	if err := os.MkdirAll(filepath.Dir(legacyCfg), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(legacyCfg, []byte("hub_dirs = [\""+legacyHub+"\"]\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	env := map[string]string{
		"HOME":            home,
		"XDG_CONFIG_HOME": xdg,
	}
	getenv := func(k string) string { return env[k] }

	gotPath, err := ConfigPath(getenv)
	if err != nil {
		t.Fatalf("ConfigPath: %v", err)
	}
	wantPath := filepath.Join(xdg, "corex", "config.toml")
	if gotPath != wantPath {
		t.Fatalf("ConfigPath = %q, want %q", gotPath, wantPath)
	}
	// Clean-slate: legacy rex-amq-adapter/config.toml must NOT be read.
	dirs, err := Dirs(getenv)
	if err != nil {
		t.Fatalf("Dirs: %v", err)
	}
	if len(dirs) != 0 {
		t.Fatalf("Dirs read legacy config: got %+v, want empty", dirs)
	}

	// Default without XDG_CONFIG_HOME resolves to ~/.config/corex/config.toml.
	delete(env, "XDG_CONFIG_HOME")
	gotDefault, err := ConfigPath(getenv)
	if err != nil {
		t.Fatalf("ConfigPath default: %v", err)
	}
	if wantDefault := filepath.Join(home, ".config", "corex", "config.toml"); gotDefault != wantDefault {
		t.Fatalf("ConfigPath default = %q, want %q", gotDefault, wantDefault)
	}
}

func TestConfiguredDirsIgnoresMEHubEnv(t *testing.T) {
	home, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	xdg := filepath.Join(home, "xdg")
	realHub, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	fakeHub, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	env := map[string]string{
		"HOME":            home,
		"XDG_CONFIG_HOME": xdg,
		"ME_HUB":          fakeHub,
	}
	getenv := func(k string) string { return env[k] }

	// Without config.toml or $HOME/me, ConfiguredDirs ignores ME_HUB and returns empty.
	dirs, err := ConfiguredDirs(getenv)
	if err != nil {
		t.Fatalf("ConfiguredDirs empty: %v", err)
	}
	if len(dirs) != 0 {
		t.Fatalf("ConfiguredDirs returned %+v with only ME_HUB set, want empty", dirs)
	}

	// With config.toml hub_dirs, ConfiguredDirs returns only the configured Hub.
	if _, err := Add(getenv, realHub, false); err != nil {
		t.Fatalf("Add: %v", err)
	}
	dirs, err = ConfiguredDirs(getenv)
	if err != nil {
		t.Fatalf("ConfiguredDirs configured: %v", err)
	}
	if len(dirs) != 1 || dirs[0].Path != realHub || dirs[0].Source != SourceConfig {
		t.Fatalf("ConfiguredDirs = %+v, want [%s (%s)]", dirs, realHub, SourceConfig)
	}
	// Dirs still honors ME_HUB for explicit CLI overrides.
	allDirs, err := Dirs(getenv)
	if err != nil {
		t.Fatalf("Dirs: %v", err)
	}
	if len(allDirs) != 1 || allDirs[0].Path != fakeHub || allDirs[0].Source != SourceEnv {
		t.Fatalf("Dirs = %+v, want [%s (%s)]", allDirs, fakeHub, SourceEnv)
	}
}

// config.toml is read strictly: a key corex does not know, a value of the
// wrong type, or an empty entry fails with failed_precondition naming the
// file, where it was dropped silently before; Add and Remove refuse such a
// file and leave it as it is. A valid file loads unchanged.
func TestReadConfigIsStrict(t *testing.T) {
	home, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	env := map[string]string{"HOME": home, "XDG_CONFIG_HOME": filepath.Join(home, "xdg")}
	getenv := func(k string) string { return env[k] }
	path, err := ConfigPath(getenv)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	hubDir := filepath.Join(home, "hub")
	if err := os.MkdirAll(hubDir, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []struct{ body, want string }{
		{"hub_dirs = [\"" + hubDir + "\"]\nhubdirs = [\"/x\"]\n", "unknown key hubdirs"},
		{"[hub]\ndirs = 1\n", "unknown key hub"},
		{"hub_dirs = \"" + hubDir + "\"\n", "hub_dirs must be a list of directory paths"},
		{"hub_dirs = [\"" + hubDir + "\", 3]\n", "hub_dirs must be a list of directory paths"},
		{"hub_dirs = [\"\"]\n", "hub_dirs[0] is empty"},
		{"hub_dirs = []\nHUB_DIRS = [\"" + hubDir + "\"]\n", "unknown key HUB_DIRS"},
		{"hub_dirs = [\n", path + ":"},
	} {
		if err := os.WriteFile(path, []byte(bad.body), 0o600); err != nil {
			t.Fatal(err)
		}
		_, err := Dirs(getenv)
		fe, ok := fault.As(err)
		if !ok || fe.Code != fault.FailedPrecondition || !strings.Contains(err.Error(), path) || !strings.Contains(err.Error(), bad.want) {
			t.Errorf("%q: Dirs err = %v, want failed_precondition naming %s and %q", bad.body, err, path, bad.want)
		}
		if _, err := Add(getenv, hubDir, false); err == nil {
			t.Errorf("%q: Add wrote over a config that does not read", bad.body)
		}
		if got, _ := os.ReadFile(path); string(got) != bad.body {
			t.Errorf("%q: the file changed to %q", bad.body, got)
		}
	}
	valid := "hub_dirs = [\"" + hubDir + "\"]\n"
	if err := os.WriteFile(path, []byte(valid), 0o600); err != nil {
		t.Fatal(err)
	}
	dirs, err := Dirs(getenv)
	if err != nil || len(dirs) != 1 || dirs[0].Path != hubDir {
		t.Fatalf("valid config: %+v %v", dirs, err)
	}
	other := filepath.Join(home, "other")
	if err := os.MkdirAll(other, 0o700); err != nil {
		t.Fatal(err)
	}
	if ch, err := Add(getenv, other, false); err != nil || !ch.Changed || len(ch.HubDirs) != 2 {
		t.Fatalf("Add: %+v %v", ch, err)
	}
	if c, err := ReadConfig(path); err != nil || len(c.HubDirs) != 2 || c.HubDirs[1] != other {
		t.Errorf("after Add: %+v %v", c, err)
	}
}

// Check judges each hub_dirs entry by the runtime's own rule: one that
// resolves to nothing is skipped, which it says; a relative one resolves
// against the working directory, and one that is not a directory is still
// used, which it says without claiming either is skipped.
func TestCheckJudgesHubDirsAsTheRuntimeResolvesThem(t *testing.T) {
	home, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Chdir(home)
	hubDir := filepath.Join(home, "hub")
	if err := os.MkdirAll(hubDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, "regular-file"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(home, " "), 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(home, "config.toml")
	gone := filepath.Join(home, "gone")
	if err := os.WriteFile(path, []byte("hub_dirs = [\""+hubDir+"\", \"~/me\", \""+gone+"\", \"hub\", \"regular-file\", \" \"]\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	c, problems, err := Check(path)
	if err != nil || len(c.HubDirs) != 6 {
		t.Fatalf("Check: %+v %v", c, err)
	}
	got := map[string]Problem{}
	for _, p := range problems {
		got[p.Entry] = p
	}
	if len(problems) != 5 {
		t.Errorf("problems: %+v", problems)
	}
	for entry, want := range map[string]struct {
		skipped bool
		says    string
	}{
		EntryName(1, "~/me"):         {true, "is relative and resolves to nothing"},
		EntryName(2, gone):           {true, "so it is skipped"},
		EntryName(3, "hub"):          {false, "is relative"},
		EntryName(4, "regular-file"): {false, "is not a directory, yet it is listed"},
		EntryName(5, " "):            {false, "is relative"},
	} {
		if p := got[entry]; p.Skipped != want.skipped || !strings.Contains(p.Message, want.says) {
			t.Errorf("%s: %+v, want skipped=%v and %q", entry, p, want.skipped, want.says)
		}
	}
	dirs, err := ConfiguredDirsFrom(path, home)
	var paths []string
	for _, d := range dirs {
		paths = append(paths, d.Path)
	}
	if err != nil || strings.Join(paths, ",") != strings.Join([]string{hubDir, hubDir, filepath.Join(home, "regular-file"), filepath.Join(home, " ")}, ",") {
		t.Errorf("runtime dirs: %v %v", paths, err)
	}
	if _, problems, err := Check(filepath.Join(home, "absent.toml")); err != nil || len(problems) != 0 {
		t.Errorf("absent file: %+v %v", problems, err)
	}
}
