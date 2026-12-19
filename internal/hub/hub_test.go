package hub

import (
	"os"
	"path/filepath"
	"testing"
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
