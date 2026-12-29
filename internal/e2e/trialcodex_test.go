package e2e

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	toml "github.com/pelletier/go-toml/v2"
)

// trialCodexConfigKeys are the host config.toml settings a trial's codex
// needs to reach and run the model; trialCodexConfigTables are the tables
// among them that hold more than a value.
var (
	trialCodexConfigKeys = []string{
		"model", "model_provider", "model_catalog_json", "openai_base_url",
		"chatgpt_base_url",
		"experimental_realtime_ws_base_url", "model_reasoning_effort",
		"plan_mode_reasoning_effort", "service_tier", "approval_policy",
		"approvals_reviewer", "sandbox_mode",
	}
	trialCodexConfigTables = []string{"model_providers", "tools"}
	// trialCodexOffFeatures are the features a trial always turns off, so
	// codex never clones or fetches a remote marketplace or plugin catalog.
	trialCodexOffFeatures = []string{"plugins", "remote_plugin", "plugin_sharing"}
)

// trialCodexConfig is the user.config.toml the trial's codex reads with
// `-p user` in its own empty CODEX_HOME, made from the host's config.toml at
// host. It carries only the settings that reach and run the model, never the
// host's marketplaces, plugins, MCP servers, skills, or trusted projects: a
// copy of those would have codex clone remote marketplaces on every cold
// start. A missing host config leaves only the features turned off; one that
// does not parse is an error, as codex could not read it either.
func trialCodexConfig(host string) (string, error) {
	doc := map[string]any{}
	b, err := os.ReadFile(host)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return "", err
	}
	if err == nil {
		if err := toml.Unmarshal(b, &doc); err != nil {
			return "", fmt.Errorf("%s: %w", host, err)
		}
	}
	out := map[string]any{}
	for _, k := range trialCodexConfigKeys {
		if v, ok := doc[k]; ok {
			out[k] = v
		}
	}
	for _, k := range trialCodexConfigTables {
		if v, ok := doc[k].(map[string]any); ok {
			out[k] = v
		}
	}
	features := map[string]any{}
	for _, k := range trialCodexOffFeatures {
		features[k] = false
	}
	out["features"] = features
	text, err := toml.Marshal(out)
	if err != nil {
		return "", err
	}
	return string(text), nil
}

// trialCodexAuth copies the host's auth.json into a trial's CODEX_HOME as a
// file of its own, or writes nothing when the host has none. Codex saves a
// refreshed login by replacing that file: a link would have a refresh
// replace the user's own, so it is a copy, never a link.
func trialCodexAuth(host, dest string) error {
	b, err := os.ReadFile(host)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	return os.WriteFile(dest, b, 0o600)
}

// parseTrialCodexConfig is trialCodexConfig's text as codex would read it.
func parseTrialCodexConfig(t *testing.T, text string) map[string]any {
	t.Helper()
	doc := map[string]any{}
	if err := toml.Unmarshal([]byte(text), &doc); err != nil {
		t.Fatalf("the trial config does not parse: %v\n%s", err, text)
	}
	return doc
}

func TestTrialCodexConfigKeepsModelSettingsAndDropsRemoteContent(t *testing.T) {
	host := filepath.Join(t.TempDir(), "config.toml")
	if err := os.WriteFile(host, []byte(`model = "gpt-test"
model_provider = "proxy"
model_catalog_json = "/catalog.json"
openai_base_url = "https://example.invalid/v1"
chatgpt_base_url = "https://chatgpt.example.invalid/backend-api"
experimental_realtime_ws_base_url = "wss://example.invalid/ws"
model_reasoning_effort = "high"
plan_mode_reasoning_effort = "medium"
service_tier = "fast"
approval_policy = "never"
approvals_reviewer = "user"
sandbox_mode = "workspace-write"
personality = "terse"
notify = ["/bin/true"]

[model_providers.proxy]
name = "proxy"
base_url = "https://example.invalid/v1"
env_key = "TEST_KEY"

[tools.update_plan]
enabled = true

[features]
plugins = true
remote_plugin = true
plugin_sharing = true
plugin_discovery_prefetch = true

[marketplaces.public]
source_type = "git"
source = "https://example.invalid/plugins.git"

[plugins."greeter@public"]
enabled = true

[mcp_servers.sample]
command = "/bin/true"

[skills]
catalog_layout = "flat"

[projects."/tmp/elsewhere"]
trust_level = "trusted"

[memories]
use_memories = true
`), 0o600); err != nil {
		t.Fatal(err)
	}
	text, err := trialCodexConfig(host)
	if err != nil {
		t.Fatal(err)
	}
	doc := parseTrialCodexConfig(t, text)
	want := map[string]any{
		"model":                             "gpt-test",
		"model_provider":                    "proxy",
		"model_catalog_json":                "/catalog.json",
		"openai_base_url":                   "https://example.invalid/v1",
		"chatgpt_base_url":                  "https://chatgpt.example.invalid/backend-api",
		"experimental_realtime_ws_base_url": "wss://example.invalid/ws",
		"model_reasoning_effort":            "high",
		"plan_mode_reasoning_effort":        "medium",
		"service_tier":                      "fast",
		"approval_policy":                   "never",
		"approvals_reviewer":                "user",
		"sandbox_mode":                      "workspace-write",
	}
	for k, v := range want {
		if got := doc[k]; got != v {
			t.Errorf("%s = %v, want %v", k, got, v)
		}
	}
	if got := doc["model_providers"]; fmt.Sprint(got) != "map[proxy:map[base_url:https://example.invalid/v1 env_key:TEST_KEY name:proxy]]" {
		t.Errorf("model_providers = %v", got)
	}
	if got := doc["tools"]; fmt.Sprint(got) != "map[update_plan:map[enabled:true]]" {
		t.Errorf("tools = %v", got)
	}
	for _, k := range []string{"marketplaces", "plugins", "mcp_servers", "skills", "projects", "memories", "personality", "notify"} {
		if v, ok := doc[k]; ok {
			t.Errorf("%s = %v, want it dropped", k, v)
		}
	}
	features, ok := doc["features"].(map[string]any)
	if !ok {
		t.Fatalf("features = %v, want a table", doc["features"])
	}
	wantFeatures := map[string]any{"plugins": false, "remote_plugin": false, "plugin_sharing": false}
	if !reflect.DeepEqual(features, wantFeatures) {
		t.Errorf("features = %v, want %v", features, wantFeatures)
	}
}

func TestTrialCodexConfigWithoutHostConfigTurnsOffPlugins(t *testing.T) {
	text, err := trialCodexConfig(filepath.Join(t.TempDir(), "missing", "config.toml"))
	if err != nil {
		t.Fatal(err)
	}
	doc := parseTrialCodexConfig(t, text)
	for _, k := range []string{"model", "model_provider", "model_providers", "tools"} {
		if v, ok := doc[k]; ok {
			t.Errorf("%s = %v, want it left out", k, v)
		}
	}
	features, ok := doc["features"].(map[string]any)
	if !ok {
		t.Fatalf("features = %v, want a table", doc["features"])
	}
	for _, k := range []string{"plugins", "remote_plugin"} {
		if v, ok := features[k]; !ok || v != false {
			t.Errorf("features.%s = %v, want false", k, v)
		}
	}
}

func TestTrialCodexConfigRejectsWhatCodexCannotRead(t *testing.T) {
	host := filepath.Join(t.TempDir(), "config.toml")
	if err := os.WriteFile(host, []byte("model = \n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := trialCodexConfig(host); err == nil {
		t.Fatal("an unparseable host config was accepted")
	}
}

func TestTrialCodexAuthIsTheTrialsOwnFile(t *testing.T) {
	dir := t.TempDir()
	host := filepath.Join(dir, "host", "auth.json")
	dest := filepath.Join(dir, "trial", "auth.json")
	if err := os.MkdirAll(filepath.Dir(host), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(dest), 0o700); err != nil {
		t.Fatal(err)
	}
	const login = "{\"tokens\":{\"refresh_token\":\"host-login\"}}\n"
	if err := os.WriteFile(host, []byte(login), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := trialCodexAuth(host, dest); err != nil {
		t.Fatal(err)
	}
	st, err := os.Lstat(dest)
	if err != nil {
		t.Fatal(err)
	}
	if !st.Mode().IsRegular() || st.Mode().Perm() != 0o600 {
		t.Fatalf("trial auth.json is %v, want a regular file only the trial can read", st.Mode())
	}
	b, err := os.ReadFile(dest)
	if err != nil || string(b) != login {
		t.Fatalf("trial auth.json = %q, %v, want the host's login", b, err)
	}
	// A refresh replaces the trial's copy and leaves the host's file alone.
	const renewed = "{\"tokens\":{\"refresh_token\":\"trial-renewed\"}}\n"
	if err := os.WriteFile(dest, []byte(renewed), 0o600); err != nil {
		t.Fatal(err)
	}
	b, err = os.ReadFile(host)
	if err != nil || string(b) != login {
		t.Fatalf("host auth.json = %q, %v after the trial's copy changed, want it untouched", b, err)
	}
}

func TestTrialCodexAuthWithoutHostLoginWritesNothing(t *testing.T) {
	dest := filepath.Join(t.TempDir(), "trial", "auth.json")
	if err := os.MkdirAll(filepath.Dir(dest), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := trialCodexAuth(filepath.Join(t.TempDir(), "missing", "auth.json"), dest); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(dest); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("trial auth.json: %v, want no file", err)
	}
}
