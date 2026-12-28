package e2e

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// In a private Rex server with real amq: an agent opened in a project's folder
// holds the project and opens an Epic for it, then leaves. The lead's hand-back
// shows on the desktop once and waits. The next agent opened in the folder is
// told of it at its start and rung with it, with nothing taken over; a second
// one there is told who sits, and is refused an Epic. A message from the
// terminal rings the holder, and its answer shows on the desktop.
func TestAProjectsWorkWaitsForWhoeverSitsThereNext(t *testing.T) {
	w := newDesktopWorld(t)
	hub, err := filepath.EvalSymlinks(w.dir)
	if err != nil {
		t.Fatal(err)
	}
	hub = filepath.Join(hub, "me") // the default Hub, ~/me
	project := filepath.Join(hub, "projects", "alpha")
	if err := os.MkdirAll(project, 0o700); err != nil {
		t.Fatal(err)
	}
	app := w.project("app")
	w.cwd = project
	blocks, handles := map[string]string{}, map[string]string{}
	sit := func(name string) string {
		t.Helper()
		blocks[name] = w.newTab(name, "personal").first
		w.ready(name)
		handles[name] = w.handleOf(name)
		notice, _ := os.ReadFile(filepath.Join(w.dir, name+".hook"))
		_, said, _ := strings.Cut(string(notice), "Project: ")
		t.Logf("%s (%s) starts in %s and is told:\nProject: %s", name, handles[name], project, said)
		return said
	}
	run := func(who string, want int, v any, out string, code int, args []string) {
		t.Helper()
		t.Logf("%s $ corex %s\nexit %d\n%s", who, strings.Join(args, " "), code, strings.TrimSpace(out))
		if code != want {
			t.Fatalf("want exit %d\n%s", want, w.dump())
		}
		if v != nil {
			if err := json.Unmarshal([]byte(out[strings.Index(out, "{"):]), v); err != nil {
				t.Fatal(err)
			}
		}
	}
	in := func(name string, want int, v any, args ...string) {
		t.Helper()
		out, code := w.adapterIn(blocks[name], args...)
		run(name+" ("+handles[name]+")", want, v, out, code, args)
	}
	rung := func(name string) (n int) {
		for _, box := range []string{"new", "cur"} {
			files, _ := filepath.Glob(filepath.Join(w.root(), "agents", handles[name], "inbox", box, "*"))
			for _, f := range files {
				if b, _ := os.ReadFile(f); strings.Contains(string(b), `"subject": "notify hub:`) {
					n++
				}
			}
		}
		return n
	}
	sweep := func() {
		t.Helper()
		for range 2 { // what a watcher and an arrival do again and again
			if out, code := w.adapterRun("__internal", "hub-sweep", w.server, hub); code != 0 {
				t.Fatalf("hub-sweep: exit %d %s", code, out)
			}
		}
	}

	if said := sit("first"); !strings.Contains(said, "you hold the project `alpha`") || !strings.Contains(said, filepath.Join(project, "CLAUDE.md")) || !strings.Contains(said, "no open Epic") {
		t.Fatalf("first is told %q", said)
	}
	type seat struct {
		Name   string  `json:"name"`
		Folder string  `json:"folder"`
		Holder *string `json:"holder"`
	}
	var opened struct {
		Data struct {
			Session string                         `json:"session_id"`
			Project *seat                          `json:"project"`
			Lead    struct{ Block, Handle string } `json:"lead"`
		} `json:"data"`
	}
	in("first", 0, &opened, "epic", "open", "e2e-project", "--cwd", app, "--asked", "fix the login", "--timeout", "40")
	if d := opened.Data.Project; d == nil || d.Name != "alpha" || d.Holder == nil || *d.Holder != handles["first"] {
		t.Fatalf("epic open names the project %+v", d)
	}
	blocks["lead"], handles["lead"] = opened.Data.Lead.Block, opened.Data.Lead.Handle
	if shown := w.desktopShown(); len(shown) != 1 || !strings.Contains(shown[0], "opened by "+handles["first"]+" for the project alpha") {
		t.Fatalf("shown %q, want the opened Epic once", shown)
	}

	w.typeInto(blocks["first"], "quit")
	w.until("the first agent to leave", 20*time.Second, func() bool {
		_, gone := w.record("first")["departed_at"]
		return gone
	})
	t.Logf("first (%s) left", handles["first"])
	in("lead", 0, nil, "epic", "handback", "## Review queue\nPR 5 waits for the user.")
	w.until("the desktop notice", 20*time.Second, func() bool { return len(w.desktopShown()) > 1 })
	sweep()
	shown := w.desktopShown()
	t.Logf("the desktop showed: %q", shown)
	if len(shown) != 2 || !strings.Contains(shown[1], "Hand-back 1") || !strings.Contains(shown[1], "Nobody holds the project alpha") || !strings.Contains(shown[1], project) {
		t.Fatalf("shown %q, want the hand-back once, with the project and its folder", shown)
	}

	if said := sit("second"); !strings.Contains(said, "you hold the project `alpha`") || !strings.Contains(said, opened.Data.Session) || !strings.Contains(said, "hub:1 Hand-back 1") {
		t.Fatalf("second is told %q", said)
	}
	w.until("the hand-back to ring the new holder", 20*time.Second, func() bool { return rung("second") == 1 })
	var mail struct {
		Data struct {
			Items []struct{ From, Subject, Body string } `json:"items"`
		} `json:"data"`
	}
	in("second", 0, &mail, "mail", "drain", "--include-body")
	if m := mail.Data.Items; len(m) != 1 || m[0].Subject != "notify hub:1" || !strings.Contains(m[0].Body, opened.Data.Session) {
		t.Fatalf("second's mail: %+v", m)
	}
	if said := sit("third"); !strings.Contains(said, handles["second"]+" holds the project `alpha`") {
		t.Fatalf("third is told %q", said)
	}
	var refused struct {
		Error struct {
			Code    string         `json:"code"`
			Details map[string]any `json:"details"`
		} `json:"error"`
	}
	in("third", 5, &refused, "epic", "open", "mine", "--cwd", app, "--asked", "x")
	if e := refused.Error; e.Details["reason"] != "project_not_held" || e.Details["holder"] != handles["second"] {
		t.Fatalf("the third: %+v", e)
	}
	in("lead", 0, nil, "epic", "handback", "## Review queue\nPR 5 is reworked.")
	w.until("the next hand-back to ring the holder", 20*time.Second, func() bool { return rung("second") == 2 })

	var sent struct {
		Data struct {
			Seq     int  `json:"seq"`
			Project seat `json:"project"`
		} `json:"data"`
	}
	args := []string{"project", "send", "alpha", "--body", "the API moved", "--asked", "tell alpha"}
	out, code := w.adapterRun(args...)
	run("the terminal", 0, &sent, out, code, args)
	if d := sent.Data; d.Seq != 3 || d.Project.Holder == nil || *d.Project.Holder != handles["second"] {
		t.Fatalf("project send: %+v", d)
	}
	w.until("the message to ring the holder", 20*time.Second, func() bool { return rung("second") == 3 })
	in("second", 0, nil, "hub", "reply", "3", "--body", "seen")
	w.until("the answer to show", 20*time.Second, func() bool { return len(w.desktopShown()) == 3 })
	in("second", 0, nil, "project", "list")
	sweep()
	t.Logf("rings: second %d, third %d; the desktop showed %q", rung("second"), rung("third"), w.desktopShown())
	if rung("second") != 3 || rung("third") != 0 || len(w.desktopShown()) != 3 {
		t.Fatalf("second rang %d times, third %d; shown %q", rung("second"), rung("third"), w.desktopShown())
	}
}
