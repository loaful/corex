package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeFile(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

type configShowData struct {
	Config struct {
		File    string
		Exists  bool
		HubDirs []struct {
			Entry, Path, Why string
			OK               bool
		} `json:"hub_dirs"`
	}
	Hub     []struct{ Path, Source string }
	Layers  []struct{ Layer, Routing string }
	Routing []struct {
		Role, Table, Layer, File string
		Harnesses, Explicit      []struct{ Harness, Model, Effort string }
	}
}

// config show merges every crews layer's routing.toml role by role, names
// where each role's table comes from, and lists config.toml's Hub
// directories as they resolve, a missing one included.
func TestConfigShowMergesRoutingAndResolvesHubDirs(t *testing.T) {
	home := isolate(t)
	hubDir := filepath.Join(home, "hub")
	if err := os.MkdirAll(hubDir, 0o700); err != nil {
		t.Fatal(err)
	}
	gone := filepath.Join(home, "gone")
	writeFile(t, filepath.Join(home, ".config", "corex", "config.toml"), "hub_dirs = [\""+hubDir+"\", \""+gone+"\"]\n")
	userRouting := filepath.Join(home, ".config", "corex", "crews", "routing.toml")
	writeFile(t, userRouting, "[role.reviewer]\nharness = [\"agy\"]\nagy = { model = \"gemini-4-carbon-high\", effort = \"high\" }\n\n[role.qa]\nharness = [\"pi\"]\ncodex = { model = \"gpt-6.1-sol\", effort = \"low\" }\n")
	project := filepath.Join(home, "proj")
	projectRouting := filepath.Join(project, ".agents", "crews", "routing.toml")
	writeFile(t, projectRouting, "[role.implementer]\nharness = [\"codex\"]\ncodex = { model = \"gpt-6.1-sol\", effort = \"low\" }\n")

	code, env := machine(t, "config", "show", "--cwd", project)
	if code != 0 {
		t.Fatalf("config show: exit %d %+v", code, env.Error)
	}
	var got configShowData
	if err := json.Unmarshal(env.Data, &got); err != nil {
		t.Fatal(err)
	}
	if !got.Config.Exists || len(got.Config.HubDirs) != 2 || !got.Config.HubDirs[0].OK || got.Config.HubDirs[0].Path != hubDir ||
		got.Config.HubDirs[1].OK || !strings.Contains(got.Config.HubDirs[1].Why, "skipped") {
		t.Errorf("hub_dirs: %+v", got.Config.HubDirs)
	}
	if len(got.Hub) != 1 || got.Hub[0].Path != hubDir || got.Hub[0].Source != "config" {
		t.Errorf("hub: %+v", got.Hub)
	}
	if len(got.Layers) != 3 || got.Layers[0].Layer != "project" || got.Layers[1].Layer != "user" || got.Layers[2].Layer != "built-in" {
		t.Errorf("layers: %+v", got.Layers)
	}
	routes := map[string]int{}
	var order []string
	for i, r := range got.Routing {
		routes[r.Role] = i
		order = append(order, r.Role)
	}
	if strings.Join(order, ",") != "architect,consultant,implementer,personal,qa,reviewer,*" {
		t.Errorf("roles: %v", order)
	}
	impl := got.Routing[routes["implementer"]]
	if impl.Layer != "project" || impl.File != projectRouting || len(impl.Harnesses) != 1 || impl.Harnesses[0].Harness != "codex" || impl.Harnesses[0].Effort != "low" {
		t.Errorf("implementer: %+v", impl)
	}
	rev := got.Routing[routes["reviewer"]]
	if rev.Layer != "user" || rev.File != userRouting || len(rev.Harnesses) != 1 || rev.Harnesses[0].Model != "gemini-4-carbon-high" {
		t.Errorf("reviewer: %+v", rev)
	}
	qa := got.Routing[routes["qa"]]
	if qa.Table != "qa" || len(qa.Harnesses) != 1 || qa.Harnesses[0].Harness != "pi" || qa.Harnesses[0].Model != "" ||
		len(qa.Explicit) != 1 || qa.Explicit[0].Harness != "codex" || qa.Explicit[0].Effort != "low" {
		t.Errorf("qa: %+v", qa)
	}
	personal := got.Routing[routes["personal"]]
	if personal.Table != "*" || personal.Layer != "built-in" || personal.File != "built-in routing.toml" {
		t.Errorf("personal: %+v", personal)
	}

	r := invoke(t, "", "config", "show", "--cwd", project, "--text")
	if r.code != 0 || !strings.Contains(r.stdout, "implementer  codex") || !strings.Contains(r.stdout, "project "+projectRouting) || !strings.Contains(r.stdout, "(default)") ||
		!strings.Contains(r.stdout, "codex (--harness only)") {
		t.Errorf("config show --text:\n%s", r.stdout)
	}

	// A routing.toml that does not read fails show as it fails validate.
	writeFile(t, projectRouting, "[role.implementer]\nharnes = [\"codex\"]\n")
	code, env = machine(t, "config", "show", "--cwd", project)
	if code != 5 || env.Error == nil || env.Error.Code != "failed_precondition" || env.Error.Details["reason"] != "invalid_config" || env.Error.Details["file"] != projectRouting {
		t.Errorf("config show over a bad routing.toml: exit %d %+v", code, env.Error)
	}
}

// config validate reads every file strictly: a config.toml with an unknown
// key or a wrong type, or a routing.toml with a misspelt key, fails it with
// exit 5 invalid_config and every file's verdict; a Hub directory that is
// gone only warns.
func TestConfigValidateReportsEveryFile(t *testing.T) {
	home := isolate(t)
	cfg := filepath.Join(home, ".config", "corex", "config.toml")
	project := filepath.Join(home, "proj")
	if err := os.MkdirAll(project, 0o700); err != nil {
		t.Fatal(err)
	}

	type file struct{ File, Kind, Layer, Status, Error string }
	validate := func(wantCode int) []file {
		t.Helper()
		code, env := machine(t, "config", "validate", "--cwd", project)
		if code != wantCode {
			t.Fatalf("config validate: exit %d, want %d (%+v)", code, wantCode, env.Error)
		}
		if wantCode != 0 && (env.Error == nil || env.Error.Code != "failed_precondition" || env.Error.Details["reason"] != "invalid_config") {
			t.Errorf("error: %+v", env.Error)
		}
		var got struct {
			OK    bool
			Files []file
		}
		if err := json.Unmarshal(env.Data, &got); err != nil {
			t.Fatal(err)
		}
		if got.OK != (wantCode == 0) {
			t.Errorf("ok = %v with exit %d", got.OK, code)
		}
		return got.Files
	}

	files := validate(0)
	if len(files) != 2 || files[0].Kind != "config" || files[0].Status != "absent" || files[1].Layer != "built-in" || files[1].Status != "ok" {
		t.Errorf("no config: %+v", files)
	}

	writeFile(t, cfg, "hub_dirs = [\""+filepath.Join(home, "gone")+"\"]\n")
	if files = validate(0); files[0].Status != "warn" {
		t.Errorf("gone hub: %+v", files)
	}
	r := invoke(t, "", "config", "validate", "--cwd", project, "--text")
	if r.code != 0 || !strings.Contains(r.stdout, "so it is skipped") {
		t.Errorf("validate --text:\n%s", r.stdout)
	}

	// HUB_DIRS is not a second spelling of hub_dirs (go-toml alone would
	// match it case-insensitively, and the last one would win).
	for _, bad := range []string{"hub_dirs = []\nhubdirs = [\"/x\"]\n", "hub_dirs = []\nHUB_DIRS = [\"" + home + "\"]\n", "Hub_Dirs = [\"" + home + "\"]\n", "hub_dirs = \"" + home + "\"\n", "hub_dirs = [\"\"]\n", "hub_dirs = [\n"} {
		writeFile(t, cfg, bad)
		if files = validate(5); files[0].Status != "invalid" || !strings.Contains(files[0].Error, cfg) {
			t.Errorf("%q: %+v", bad, files)
		}
		// Every command that reads config.toml fails the same way.
		check(t, []want{{[]string{"hub", "list"}, 5, "failed_precondition"}})
	}

	writeFile(t, cfg, "hub_dirs = []\n")
	writeFile(t, filepath.Join(project, ".agents", "crews", "routing.toml"), "[role.reviewer]\nharnes = [\"codex\"]\n")
	files = validate(5)
	if len(files) != 3 || files[0].Status != "ok" || files[1].Layer != "project" || files[1].Status != "invalid" || !strings.Contains(files[1].Error, "harnes") {
		t.Errorf("bad routing: %+v", files)
	}
	writeFile(t, filepath.Join(project, ".agents", "crews", "routing.toml"), "[role.reviewer]\nharness = [\"codex\"]\nHarness = [\"agy\"]\ncodex = { MODEL = \"gpt-6.1-sol\" }\n")
	if files = validate(5); !strings.Contains(files[1].Error, "role.reviewer.Harness") || !strings.Contains(files[1].Error, "role.reviewer.codex.MODEL") {
		t.Errorf("case-variant routing keys: %+v", files)
	}
}

// install status carries a config check: fail while a file does not read,
// warn for a Hub directory that resolves to nothing, else ok.
func TestInstallStatusChecksConfig(t *testing.T) {
	home := isolate(t)
	asTheUser(t)
	stubTools(t)
	t.Chdir(home)
	prev := selfPath
	selfPath = func() (string, error) { return filepath.Join(home, "bin", "corex"), nil }
	t.Cleanup(func() { selfPath = prev })
	cfg := filepath.Join(home, ".config", "corex", "config.toml")
	status := func() (string, string) {
		t.Helper()
		code, env := machine(t, "install", "status", "--agent", "pi")
		var got struct {
			Checks []struct{ Name, Status, Summary string }
		}
		if err := json.Unmarshal(env.Data, &got); code != 0 || err != nil {
			t.Fatalf("install status: exit %d %v %+v", code, err, env.Error)
		}
		for _, c := range got.Checks {
			if c.Name == "config" {
				return c.Status, c.Summary
			}
		}
		t.Fatalf("no config check: %+v", got.Checks)
		return "", ""
	}
	if st, sum := status(); st != "ok" {
		t.Errorf("no config: %s %s", st, sum)
	}
	writeFile(t, cfg, "hub_dirs = [\"relative/hub\"]\n")
	if st, sum := status(); st != "warn" || !strings.Contains(sum, "is relative and resolves to nothing") {
		t.Errorf("relative hub: %s %s", st, sum)
	}
	writeFile(t, cfg, "hub_dir = [\"/x\"]\n")
	if st, sum := status(); st != "fail" || !strings.Contains(sum, "unknown key hub_dir") {
		t.Errorf("unknown key: %s %s", st, sum)
	}
}

// crew show takes a role with routing of its own and no prompt: the
// briefing says it has none and shows the routing. A role with neither is
// not_found.
func TestCrewShowRoutedRoleWithoutPrompt(t *testing.T) {
	home := isolate(t)
	writeFile(t, filepath.Join(home, ".config", "corex", "crews", "routing.toml"), "[role.qa]\nharness = [\"codex\"]\ncodex = { model = \"gpt-6.1-sol\", effort = \"low\" }\n")
	code, env := machine(t, "crew", "show", "--role", "qa")
	if code != 0 {
		t.Fatalf("crew show --role qa: exit %d %+v", code, env.Error)
	}
	var got struct {
		Role     string
		Markdown string
		Routing  []map[string]string
	}
	if err := json.Unmarshal(env.Data, &got); err != nil {
		t.Fatal(err)
	}
	if got.Role != "qa" || !strings.Contains(got.Markdown, "no prompt") || len(got.Routing) != 1 || got.Routing[0]["harness"] != "codex" || got.Routing[0]["effort"] != "low" {
		t.Errorf("crew show --role qa: %+v", got)
	}
	check(t, []want{{[]string{"crew", "show", "--role", "qb"}, 4, "not_found"}})
}
