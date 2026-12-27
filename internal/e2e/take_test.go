package e2e

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// In a private Rex server with real amq: the personal agent that opened an
// Epic leaves; the lead's hand-back shows on the desktop once and waits; a
// second personal agent of the Hub takes the Epic over and gets the report; a
// third is refused, naming the second; and the next hand-back rings the second
// and nobody else, with no notice.
func TestASecondAgentTakesOverAnEpicWhoseOwnerLeft(t *testing.T) {
	w := newDesktopWorld(t)
	hub, err := filepath.EvalSymlinks(w.dir)
	if err != nil {
		t.Fatal(err)
	}
	hub = filepath.Join(hub, "me") // the default Hub, ~/me
	if err := os.Mkdir(hub, 0o700); err != nil {
		t.Fatal(err)
	}
	app := w.project("app")
	w.cwd = hub
	blocks, handles := map[string]string{}, map[string]string{}
	for _, n := range []string{"first", "second", "third"} {
		blocks[n] = w.newTab(n, "personal").first
		w.ready(n)
		handles[n] = w.handleOf(n)
	}
	in := func(name string, want int, v any, args ...string) {
		t.Helper()
		out, code := w.adapterIn(blocks[name], args...)
		t.Logf("%s (%s) $ corex %s\nexit %d\n%s", name, handles[name], strings.Join(args, " "), code, strings.TrimSpace(out))
		if code != want {
			t.Fatalf("want exit %d\n%s", want, w.dump())
		}
		if v != nil {
			if err := json.Unmarshal([]byte(out[strings.Index(out, "{"):]), v); err != nil {
				t.Fatal(err)
			}
		}
	}
	// rung is how many rings name's mailbox holds, read or not.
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

	var opened struct {
		Data struct {
			Session string                         `json:"session_id"`
			Lead    struct{ Block, Handle string } `json:"lead"`
		} `json:"data"`
	}
	in("first", 0, &opened, "epic", "open", "e2e-take", "--cwd", app, "--asked", "fix the login", "--timeout", "40")
	epic := opened.Data.Session
	// Opening it showed one notice, which says so; the rest are what waits.
	if shown := w.desktopShown(); len(shown) != 1 || !strings.Contains(shown[0], "The Epic was opened by "+handles["first"]) {
		t.Fatalf("shown %q, want the opened Epic once", shown)
	}
	waited := func() []string { return w.desktopShown()[1:] }
	blocks["lead"], handles["lead"] = opened.Data.Lead.Block, opened.Data.Lead.Handle

	w.typeInto(blocks["first"], "quit")
	w.until("the first agent to leave", 20*time.Second, func() bool {
		_, gone := w.record("first")["departed_at"]
		return gone
	})
	t.Logf("first (%s) left", handles["first"])

	in("lead", 0, nil, "epic", "handback", "## Review queue\nPR 5 waits for the user.")
	w.until("the desktop notice", 20*time.Second, func() bool { return len(waited()) > 0 })
	for range 2 { // what a watcher and an arrival do again and again
		if out, code := w.adapterRun("__internal", "hub-sweep", w.server, hub); code != 0 {
			t.Fatalf("hub-sweep: exit %d %s", code, out)
		}
	}
	shown := waited()
	t.Logf("the desktop showed: %q", shown)
	if len(shown) != 1 || !strings.Contains(shown[0], "e2e-take") || !strings.Contains(shown[0], "Hand-back 1") || !strings.Contains(shown[0], "can take it over") {
		t.Fatalf("shown %q, want the hand-back once", shown)
	}

	var listed struct {
		Data struct {
			Items []struct {
				Session   string `json:"session_id"`
				LastOwner string `json:"last_owner"`
			} `json:"items"`
		} `json:"data"`
	}
	in("second", 0, &listed, "hub", "take")
	if l := listed.Data.Items; len(l) != 1 || l[0].Session != epic || l[0].LastOwner != handles["first"] {
		t.Fatalf("listed %+v", l)
	}
	var taken struct {
		Data struct {
			Owner    string `json:"owner"`
			Changed  bool   `json:"changed"`
			HandBack struct {
				Seq  int    `json:"seq"`
				Body string `json:"body"`
			} `json:"hand_back"`
			Contract struct {
				Words string `json:"words"`
			} `json:"contract"`
		} `json:"data"`
	}
	in("second", 0, &taken, "hub", "take", epic)
	if d := taken.Data; !d.Changed || d.Owner != handles["second"] || d.HandBack.Seq != 1 || !strings.Contains(d.HandBack.Body, "PR 5 waits") || d.Contract.Words != "fix the login" {
		t.Fatalf("taken %+v", d)
	}
	var refused struct {
		Error struct {
			Code    string         `json:"code"`
			Details map[string]any `json:"details"`
		} `json:"error"`
	}
	in("third", 5, &refused, "hub", "take", epic)
	if e := refused.Error; e.Code != "conflict" || e.Details["reason"] != "owner_live" || e.Details["owner"] != handles["second"] {
		t.Fatalf("the third: %+v", e)
	}

	// What waited rings the new owner, and so does the next report.
	w.until("the first report to ring its new owner", 20*time.Second, func() bool { return rung("second") == 1 })
	in("lead", 0, nil, "epic", "handback", "## Review queue\nPR 5 is reworked.")
	w.until("the second report to ring its owner", 20*time.Second, func() bool { return rung("second") == 2 })
	w.until("its doorbell", 20*time.Second, func() bool { return strings.Contains(w.got("second"), "AMQ: ") })
	in("second", 0, nil, "mail", "drain", "--include-body")
	t.Logf("rings: second %d, third %d; the desktop showed %d", rung("second"), rung("third"), len(waited()))
	if rung("third") != 0 || len(waited()) != 1 {
		t.Fatalf("third rang %d times; shown %q", rung("third"), waited())
	}
}
