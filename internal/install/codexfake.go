package install

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// FakeCodex is a test double for the Codex a CodexHookProbe asks: an
// executable in Dir that answers `codex app-server` over stdio the way
// Codex does, replying to initialize and then to hooks/list with an answer,
// a whole JSON-RPC response line: its k-th run gives the k-th answer, and
// every run after the last gives the last one. An empty answer is a Codex
// that ends without answering; @CWD@ in an answer stands for the directory
// hooks/list asked about. It records the directory it last ran in
// (Cwd) and every line it read (Requests). It judges no hook itself; a test
// that needs Codex's own judgment runs Codex.
type FakeCodex struct {
	Dir string
}

// NewFakeCodex writes a fake Codex into dir that answers hooks/list with
// answers in turn.
func NewFakeCodex(dir string, answers ...string) (FakeCodex, error) {
	f := FakeCodex{Dir: dir}
	script := `#!/bin/sh
here=$(dirname "$0")
[ "$1" = app-server ] || { echo "fake codex: only app-server" >&2; exit 64; }
pwd -P >"$here/cwd"
n=$(($(cat "$here/runs" 2>/dev/null || echo 0) + 1))
echo "$n" >"$here/runs"
answer="$here/answer.$n.json"
[ -e "$answer" ] || answer="$here/answer.last.json"
IFS= read -r line || exit 1
printf '%s\n' "$line" >>"$here/requests"
printf '%s\n' '{"id":1,"result":{"userAgent":"fake"}}'
IFS= read -r line || exit 1
printf '%s\n' "$line" >>"$here/requests"
IFS= read -r line || exit 1
printf '%s\n' "$line" >>"$here/requests"
asked=$(printf '%s\n' "$line" | sed -n 's/.*"cwds":\["\([^"]*\)"\].*/\1/p')
printf '%s\n' '{"method":"configWarning","params":{}}'
[ -s "$answer" ] || exit 3
sed "s#@CWD@#$asked#g" "$answer"
cat >/dev/null
`
	for i, a := range answers {
		if a != "" {
			a += "\n"
		}
		name := fmt.Sprintf("answer.%d.json", i+1)
		if i == len(answers)-1 {
			name = "answer.last.json"
		}
		if err := os.WriteFile(filepath.Join(dir, name), []byte(a), 0o600); err != nil {
			return f, err
		}
	}
	return f, os.WriteFile(f.Bin(), []byte(script), 0o700)
}

// Bin is the fake's executable.
func (f FakeCodex) Bin() string { return filepath.Join(f.Dir, "codex") }

// Probe asks the fake.
func (f FakeCodex) Probe() CodexHookProbe {
	return CodexHookProbe{Bin: f.Bin(), Env: []string{"PATH=/usr/bin:/bin"}}
}

// Cwd is the directory the fake last ran in; "" before it ran.
func (f FakeCodex) Cwd() string {
	b, _ := os.ReadFile(filepath.Join(f.Dir, "cwd"))
	return strings.TrimRight(string(b), "\n")
}

// Runs is how many times the fake has run.
func (f FakeCodex) Runs() int {
	b, _ := os.ReadFile(filepath.Join(f.Dir, "runs"))
	n, _ := strconv.Atoi(strings.TrimSpace(string(b)))
	return n
}

// Requests are the lines the fake has read.
func (f FakeCodex) Requests() string {
	b, _ := os.ReadFile(filepath.Join(f.Dir, "requests"))
	return string(b)
}

// FakeHook is one hook a FakeCodexAnswer lists.
type FakeHook struct {
	Key, Status, Source, Plugin, File string
}

// FakeCodexAnswer is a hooks/list response line listing hooks for the
// directory asked about, in the shape Codex answers it.
func FakeCodexAnswer(hooks ...FakeHook) string {
	list := []map[string]any{}
	for i, h := range hooks {
		m := map[string]any{"key": h.Key, "trustStatus": h.Status, "source": h.Source, "sourcePath": h.File,
			"eventName": "preToolUse", "handlerType": "command", "command": "true", "timeoutSec": 600,
			"displayOrder": i, "enabled": true, "isManaged": h.Status == "managed", "currentHash": "sha256:0"}
		if h.Plugin != "" {
			m["pluginId"] = h.Plugin
		} else {
			m["pluginId"] = nil
		}
		list = append(list, m)
	}
	b, _ := json.Marshal(map[string]any{"id": 2, "result": map[string]any{"data": []any{
		map[string]any{"cwd": "@CWD@", "hooks": list, "warnings": []string{}, "errors": []any{}},
	}}})
	return string(b)
}
