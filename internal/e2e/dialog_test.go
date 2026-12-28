package e2e

import (
	"encoding/base64"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// A permission dialog of an agent in an Epic reaches the user's desktop within
// a few seconds and no agent, by the session's own watcher: a peer's, the next
// one in the same pane, and the lead's, but not one that goes away by itself.
func TestAPermissionDialogReachesTheDesktopAtOnce(t *testing.T) {
	const within = 5 * time.Second // the contract's "a few seconds"
	w := newDesktopWorld(t)
	tb, reviewer := goalTab(w)
	w.until("the watcher to follow the statuses", 20*time.Second, func() bool { return len(followers(w)) == 1 })
	msg := base64.StdEncoding.EncodeToString([]byte("approve Bash: rm -rf /srv/hunter2"))
	shown := len(w.desktopShown())
	// ask has an agent stand at a dialog for a time; its file is as old as the
	// dialog.
	ask := func(name, block string, stands float64) time.Time {
		t.Helper()
		asked := filepath.Join(w.dir, name+".asked")
		_ = os.Remove(asked)
		w.typeInto(block, fmt.Sprintf("ask %g permission %s", stands, msg))
		var st os.FileInfo
		w.until("the dialog of "+name, 10*time.Second, func() (ok bool) {
			var err error
			st, err = os.Stat(asked)
			return err == nil
		})
		return st.ModTime()
	}
	gone := func(name string) {
		t.Helper()
		w.until("the dialog of "+name+" to go", 20*time.Second, func() bool {
			_, err := os.Stat(filepath.Join(w.dir, name+".asked"))
			return os.IsNotExist(err)
		})
	}
	told := func(what, name, block string) {
		t.Helper()
		at := ask(name, block, 7)
		w.until("the notice of "+what, 20*time.Second, func() bool { return len(w.desktopShown()) > shown })
		took := time.Since(at)
		t.Logf("%s: told %.2f s after it came: %q", what, took.Seconds(), w.desktopShown()[shown])
		if took > within {
			t.Errorf("%s was told %s after it came, want within %s", what, took, within)
		}
		if n := w.desktopShown()[shown]; !strings.Contains(n, w.handleOf(name)) || !strings.HasSuffix(n, "asks for permission: Bash rm") {
			t.Errorf("%s: the notice says %q", what, n)
		}
		gone(name)
		if shown++; len(w.desktopShown()) != shown {
			t.Fatalf("%s: more than one notice: %q", what, w.desktopShown())
		}
	}
	told("a peer's dialog", "rev", reviewer)
	told("the next one in its pane", "rev", reviewer)
	ask("rev", reviewer, 0.7)
	gone("rev")
	time.Sleep(4 * time.Second)
	if n := len(w.desktopShown()); n != shown {
		t.Fatalf("a dialog that went away by itself was told: %q", w.desktopShown())
	}
	told("the lead's dialog", "lead", tb.first)
	if n := w.unread(w.handleOf("lead")) + w.unread(w.handleOf("rev")); n != 0 || w.doorbell("lead") || w.doorbell("rev") {
		t.Errorf("an agent heard of a dialog: %d mails unread, doorbells %v %v", n, w.doorbell("lead"), w.doorbell("rev"))
	}

	// A watcher that is killed leaves no follower.
	pids := followers(w)
	if len(pids) != 1 {
		t.Fatalf("followers %v, want one", pids)
	}
	out, err := exec.Command("pkill", "-KILL", "-f", w.watcherPattern()).CombinedOutput()
	if err != nil {
		t.Fatalf("kill the watcher: %v %s", err, out)
	}
	w.until("the killed watcher's follower to end", 15*time.Second, func() bool { return syscall.Kill(pids[0], 0) != nil })
}

// followers are the processes that follow the statuses of a session in this
// world's server (rex.Client.FollowStatus).
func followers(w *world) (pids []int) {
	out, _ := exec.Command("pgrep", "-f", w.server+` do -s .*"beat"`).Output()
	for _, f := range strings.Fields(string(out)) {
		if pid, err := strconv.Atoi(f); err == nil {
			pids = append(pids, pid)
		}
	}
	return pids
}
