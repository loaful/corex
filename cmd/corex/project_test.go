package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/loaful/corex/internal/app"
)

// From a terminal, with no Rex and nobody holding the project: project send keeps the
// message and names the folder to open an agent in, project list and hub inbox
// show it to a person and a program, and hub reply answers it.
// A body with control characters is refused. (The sender is not asserted: it is the
// harness this test runs under, or the user.)
func TestProjectCommandsFromATerminal(t *testing.T) {
	isolate(t)
	stubTools(t)
	hub, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	folder := filepath.Join(hub, "projects", "site")
	if err := os.MkdirAll(folder, 0o700); err != nil {
		t.Fatal(err)
	}
	args := []string{"project", "send", "site", "--hub", hub, "--body", "the API moved", "--asked", "tell site", "--op-id", "op-1"}
	code, env := machine(t, args...)
	var sent app.ProjectSendResult
	if err := json.Unmarshal(env.Data, &sent); code != 0 || err != nil || sent.Seq != 1 || sent.Project.Holder != nil || sent.Project.Folder != folder || !strings.Contains(string(env.Data), `"holder":null`) {
		t.Fatalf("project send: exit %d %s", code, env.Data)
	}
	if r := invoke(t, "", append(args, "--text")...); r.code != 0 || !strings.Contains(r.stdout, "where nobody is: it waits for the next agent opened in "+folder) {
		t.Errorf("project send --text again: %d %q", r.code, r.stdout)
	}
	if r := invoke(t, "", "project", "list", "--hub", hub, "--text"); r.code != 0 || !strings.Contains(r.stdout, "site  held by nobody") || !strings.Contains(r.stdout, "#1  ") || !strings.Contains(r.stdout, "  message from ") || !strings.Contains(r.stdout, ": the API moved\n") {
		t.Errorf("project list --text: %d %q", r.code, r.stdout)
	}
	if r := invoke(t, "", "hub", "inbox", "--hub", hub, "--kind", "message", "--text"); r.code != 0 || !strings.Contains(r.stdout, "message  to the project site  by ") || !strings.Contains(r.stdout, "  the user's words:\n  tell site\n") {
		t.Errorf("hub inbox --text: %d %q", r.code, r.stdout)
	}
	if code, env := machine(t, "hub", "reply", "1", "--hub", hub, "--body", "seen"); code != 0 || !strings.Contains(string(env.Data), `"in_reply_to":1`) {
		t.Errorf("hub reply: exit %d %s", code, env.Data)
	}
	if code, env := machine(t, "project", "list", "--hub", hub, "--project", "site"); code != 0 || !strings.Contains(string(env.Data), `"messages":[]`) {
		t.Errorf("project list after the answer: exit %d %s", code, env.Data)
	}
	if code, _ := machine(t, "project", "send", "site", "--hub", hub, "--body", "x\x1b[2J"); code != 2 {
		t.Errorf("a body with control characters: exit %d", code)
	}
	if code, env := machine(t, "project", "send", "nosuch", "--hub", hub, "--body", "x"); code != 4 || env.Error == nil || env.Error.Code != "not_found" {
		t.Errorf("no such project: exit %d %+v", code, env.Error)
	}
}
