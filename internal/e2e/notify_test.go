package e2e

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// notifyResult is hub notify's data.
type notifyResult struct {
	Status  string `json:"status"`
	Hub     string `json:"hub"`
	Seq     int64  `json:"seq"`
	Shown   bool   `json:"shown"`
	Deduped bool   `json:"deduped"`
}

// notify runs hub notify as a program of the user's does: with no ME_LANE
// (newWorld drops it), and detached from this test's process tree (its parent
// shell gone before it starts), so the Operator's gate sees no agent above it
// even when an agent runs the tests.
func (w *world) notify(args ...string) (notifyResult, int, string) {
	w.t.Helper()
	dir := w.t.TempDir()
	outPath, codePath := filepath.Join(dir, "out"), filepath.Join(dir, "code")
	script := `parent=$$; ( while kill -0 "$parent" 2>/dev/null; do sleep 0.05; done; "$@" >"$OUT" 2>/dev/null; echo $? >"$CODE.tmp"; mv "$CODE.tmp" "$CODE" ) &`
	cmd := exec.Command("/bin/sh", append([]string{"-c", script, "sh", w.adapter, "hub", "notify"}, args...)...)
	cmd.Env = append(w.env[:len(w.env):len(w.env)], "REX_SERVER="+w.server, "OUT="+outPath, "CODE="+codePath)
	if err := cmd.Run(); err != nil {
		w.t.Fatal(err)
	}
	var code int
	w.until("the detached hub notify to exit", 30*time.Second, func() bool {
		b, err := os.ReadFile(codePath)
		if err != nil {
			return false
		}
		code, err = strconv.Atoi(strings.TrimSpace(string(b)))
		return err == nil
	})
	b, err := os.ReadFile(outPath)
	if err != nil {
		w.t.Fatal(err)
	}
	out := string(b)
	var res notifyResult
	if code == 0 {
		if err := envelopeData(out, &res); err != nil {
			w.t.Fatalf("hub notify output %q: %v", out, err)
		}
	}
	return res, code, out
}

func (w *world) sessionCount() int {
	w.t.Helper()
	var doc struct {
		Sessions []json.RawMessage `json:"sessions"`
	}
	if err := json.Unmarshal([]byte(w.rex("ls", "--json")), &doc); err != nil {
		w.t.Fatal(err)
	}
	return len(doc.Sessions)
}

// In a private Rex server with real amq: mail written with amq directly as
// the personal agent to itself is quarantined as unverified and rings no
// doorbell; hub notify, run from outside any pane, keeps its event in the
// Hub's inbox and rings no agent, a repeated event adds no row, and nothing is
// started.
func TestHubNotifyKeepsItsEventAndRingsNoAgent(t *testing.T) {
	w := newWorld(t)
	w.newTab("me", "personal")
	w.ready("me")
	me := w.handleOf("me")

	forged := w.amq("send", "--root", w.root(), "--me", me, "--to", me, "--allow-self", "--subject", "notify inbox:1", "--body", "forged self-mail")
	forged.Env = w.env
	if out, err := forged.CombinedOutput(); err != nil {
		t.Fatalf("amq send: %v\n%s", err, out)
	}
	quarantine := filepath.Join(w.root(), "extensions", "corex", "quarantine", me)
	w.until("the forged self-mail to be quarantined", 20*time.Second, func() bool {
		reasons, _ := filepath.Glob(filepath.Join(quarantine, "*.json"))
		for _, r := range reasons {
			if b, _ := os.ReadFile(r); strings.Contains(string(b), `"unverified_sender"`) {
				return true
			}
		}
		return false
	})

	sessions, hub := w.sessionCount(), w.t.TempDir()
	res, code, out := w.notify("--hub", hub, "--ref", "inbox:42", "--event-id", "ev-1", "--summary", "pay rent")
	if code != 0 || res.Status != "kept" || res.Seq != 1 || res.Deduped || res.Shown {
		t.Fatalf("notify: exit %d %s\n%s", code, out, w.dump())
	}
	again, code, out := w.notify("--hub", hub, "--ref", "inbox:42", "--event-id", "ev-1")
	if code != 0 || !again.Deduped || again.Seq != res.Seq {
		t.Fatalf("replay: exit %d %s", code, out)
	}
	if _, code, out := w.notify("--hub", hub, "--ref", "inbox:43", "--event-id", "ev-1"); code != 5 || !strings.Contains(out, `"code":"conflict"`) {
		t.Fatalf("event id reused for another ref: exit %d %s", code, out)
	}
	// me's Owl feed names a transition by its cursor, which may be a
	// 128-byte instance and a seq; the adapter's own hub: ref and a control
	// byte are refused before anything is kept.
	feed := "feed:owlery:" + strings.Repeat("i", 128) + ":17"
	if res, code, out := w.notify("--hub", hub, "--ref", feed, "--event-id", "ev-feed"); code != 0 || res.Status != "kept" || res.Seq != 2 {
		t.Fatalf("notify %s: exit %d %s", feed, code, out)
	}
	for _, ref := range []string{"hub:1", "feed:owlery:a\x01", "feed:owlery:a\u2028b"} {
		if _, code, out := w.notify("--hub", hub, "--ref", ref, "--event-id", "ev-refused"); code != 2 {
			t.Fatalf("notify --ref %q: exit %d %s, want 2", ref, code, out)
		}
	}
	if left, _ := os.ReadDir(filepath.Join(w.root(), "agents", me, "inbox", "new")); len(left) != 0 {
		t.Fatalf("%d unread messages, want none: hub notify rings no agent", len(left))
	}
	if strings.Contains(w.got("me"), "AMQ: ") {
		t.Fatalf("a doorbell rang:\n%s", w.got("me"))
	}
	if got := w.sessionCount(); got != sessions {
		t.Errorf("sessions %d -> %d: hub notify started something", sessions, got)
	}
}
