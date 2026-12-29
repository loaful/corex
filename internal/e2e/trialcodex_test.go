package e2e

import (
	"encoding/json"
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

// trialCodexAuth writes the trial's own auth.json from the host's at host. A
// static API key login is copied into that file of the trial's only: it does
// not rotate. A managed OAuth login is not copied (managed is true): its
// refresh token rotates on every refresh, and a trial refreshing a copy
// would consume the host's shared grant and strand the host's own login.
func trialCodexAuth(host, dest string) (managed bool, err error) {
	b, err := os.ReadFile(host)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	var auth map[string]any
	if json.Unmarshal(b, &auth) != nil {
		return false, nil
	}
	if _, ok := auth["tokens"]; ok {
		return true, nil
	}
	if _, ok := auth["last_refresh"]; ok {
		return true, nil
	}
	if key, _ := auth["OPENAI_API_KEY"].(string); key == "" {
		return false, nil
	}
	return false, os.WriteFile(dest, b, 0o600)
}

// trialCodexDirectAuth reports whether the trial's sanitized config reaches
// its model without a login file: the model provider it selects carries its
// own bearer token, names an env_key that is set, or asks for no OpenAI auth.
func trialCodexDirectAuth(cfg string) bool {
	doc := map[string]any{}
	if toml.Unmarshal([]byte(cfg), &doc) != nil {
		return false
	}
	id, _ := doc["model_provider"].(string)
	providers, _ := doc["model_providers"].(map[string]any)
	p, _ := providers[id].(map[string]any)
	if p == nil {
		return false
	}
	if s, _ := p["experimental_bearer_token"].(string); s != "" {
		return true
	}
	if k, _ := p["env_key"].(string); k != "" {
		return os.Getenv(k) != ""
	}
	need, _ := p["requires_openai_auth"].(bool)
	return !need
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

func TestTrialCodexAuthCopiesAStaticAPIKey(t *testing.T) {
	dir := t.TempDir()
	host := filepath.Join(dir, "host", "auth.json")
	dest := filepath.Join(dir, "trial", "auth.json")
	for _, d := range []string{filepath.Dir(host), filepath.Dir(dest)} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	const login = "{\"OPENAI_API_KEY\":\"sk-test\"}\n"
	if err := os.WriteFile(host, []byte(login), 0o600); err != nil {
		t.Fatal(err)
	}
	managed, err := trialCodexAuth(host, dest)
	if err != nil || managed {
		t.Fatalf("managed %v, %v, want a copied static key", managed, err)
	}
	st, err := os.Lstat(dest)
	if err != nil {
		t.Fatal(err)
	}
	if !st.Mode().IsRegular() || st.Mode().Perm() != 0o600 {
		t.Fatalf("trial auth.json is %v, want a regular file only the trial can read", st.Mode())
	}
	if b, err := os.ReadFile(dest); err != nil || string(b) != login {
		t.Fatalf("trial auth.json = %q, %v, want the host's login", b, err)
	}
	if err := os.WriteFile(dest, []byte("{\"OPENAI_API_KEY\":\"sk-renewed\"}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(host); err != nil || string(b) != login {
		t.Fatalf("host auth.json = %q, %v after the trial's copy changed, want it untouched", b, err)
	}
}

func TestTrialCodexAuthLeavesAManagedLoginBehind(t *testing.T) {
	dir := t.TempDir()
	host := filepath.Join(dir, "host", "auth.json")
	dest := filepath.Join(dir, "trial", "auth.json")
	for _, d := range []string{filepath.Dir(host), filepath.Dir(dest)} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	for _, login := range []string{
		"{\"tokens\":{\"access_token\":\"a\",\"refresh_token\":\"r\"},\"last_refresh\":\"2026-01-01T00:00:00Z\"}\n",
		"{\"last_refresh\":\"2026-01-01T00:00:00Z\"}\n",
	} {
		if err := os.WriteFile(host, []byte(login), 0o600); err != nil {
			t.Fatal(err)
		}
		managed, err := trialCodexAuth(host, dest)
		if err != nil || !managed {
			t.Fatalf("managed %v, %v for %s, want a managed login left behind", managed, err, login)
		}
		if _, err := os.Lstat(dest); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("trial auth.json: %v, want no file", err)
		}
	}
}

func TestTrialCodexAuthWithoutHostLoginWritesNothing(t *testing.T) {
	dest := filepath.Join(t.TempDir(), "trial", "auth.json")
	if err := os.MkdirAll(filepath.Dir(dest), 0o700); err != nil {
		t.Fatal(err)
	}
	managed, err := trialCodexAuth(filepath.Join(t.TempDir(), "missing", "auth.json"), dest)
	if err != nil || managed {
		t.Fatalf("managed %v, %v, want nothing on a host without a login", managed, err)
	}
	if _, err := os.Lstat(dest); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("trial auth.json: %v, want no file", err)
	}
}

func TestTrialCodexDirectAuth(t *testing.T) {
	t.Setenv("TRIAL_ENV_KEY", "set")
	t.Setenv("TRIAL_ENV_KEY_UNSET", "")
	for name, c := range map[string]struct {
		cfg  string
		want bool
	}{
		"bearer token": {`model_provider = "proxy"
[model_providers.proxy]
base_url = "https://example.invalid/v1"
experimental_bearer_token = "token"
`, true},
		"env key set": {`model_provider = "proxy"
[model_providers.proxy]
base_url = "https://example.invalid/v1"
env_key = "TRIAL_ENV_KEY"
`, true},
		"env key unset": {`model_provider = "proxy"
[model_providers.proxy]
base_url = "https://example.invalid/v1"
env_key = "TRIAL_ENV_KEY_UNSET"
`, false},
		"no openai auth": {`model_provider = "local"
[model_providers.local]
base_url = "https://example.invalid/v1"
requires_openai_auth = false
`, true},
		"openai auth": {`model_provider = "proxy"
[model_providers.proxy]
base_url = "https://example.invalid/v1"
requires_openai_auth = true
`, false},
		"default provider": {`model = "gpt-test"
`, false},
		"missing provider": {`model_provider = "gone"
`, false},
	} {
		if got := trialCodexDirectAuth(c.cfg); got != c.want {
			t.Errorf("%s: direct auth = %v, want %v", name, got, c.want)
		}
	}
}
