package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/loaful/corex/internal/store"
)

// At the CLI too git-slot has its own 2 minutes for the check of an Epic's
// worktree, whatever the close itself may take: an unforced close goes through
// after a check of 30 s (none with -short), and is refused over what git-slot
// would keep.
func TestEpicCloseWaitsForGitSlotsCheck(t *testing.T) {
	for _, c := range []struct {
		name, plan string
		takes      int
		code       int
		reason     any
	}{
		{"delivered", `{"ok":true,"v":1,"data":{"released":false,"dry_run":true}}`, 30, 0, nil},
		{"not delivered", `{"ok":false,"v":1,"exit":5,"error":{"code":"unpushed_commits","message":"slot-01 has a commit no remote has"}}`, 0, 5, "worktree_unpushed_commits"},
	} {
		t.Run(c.name, func(t *testing.T) {
			if testing.Short() {
				c.takes = 0
			}
			s, session, hub := epicAttentionWorld(t, "")
			fakeRex(t, "*) echo 'no such target' >&2; exit 3 ;;") // the agents' panes are gone
			dir := t.TempDir()
			amq := filepath.Join(dir, "amq") // has no waker of theirs to stop
			if err := os.WriteFile(amq, []byte("#!/bin/sh\necho '{\"schema\":2,\"wake\":{\"status\":\"missing\"}}'\n"), 0o700); err != nil {
				t.Fatal(err)
			}
			t.Setenv("COREX_AMQ", amq)
			now := time.Now().UTC()
			if err := s.PutSlotAcquisition(store.SlotAcquisition{ID: "acq-1", Name: "x", State: store.AcqHeld, Hub: hub, Server: "unix:///t.sock",
				Repo: t.TempDir(), Branch: "epic/x", Base: "abc123", Slot: "slot-01", Path: t.TempDir(), Lease: "l1", SessionID: session, CreatedAt: now, UpdatedAt: now}); err != nil {
				t.Fatal(err)
			}
			calls := filepath.Join(dir, "calls")
			// It waits no longer than the test lives.
			script := fmt.Sprintf("#!/bin/sh\necho \"$*\" >>'%s'\ncase \"$*\" in\n*--dry-run*) i=0; while [ $i -lt %d ] && kill -0 $PPID; do sleep 1; i=$((i+1)); done; echo '%s' ;;\n*) echo '%s' ;;\nesac\n",
				calls, c.takes, c.plan, `{"ok":true,"v":1,"changed":true,"data":{"released":true}}`)
			if err := os.WriteFile(filepath.Join(dir, "git-slot"), []byte(script), 0o700); err != nil {
				t.Fatal(err)
			}
			t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))

			r := invoke(t, "", "epic", "close", session, "--hub", hub, "--asked", "close it", "--json")
			var env envelope
			if err := json.Unmarshal([]byte(r.stdout), &env); err != nil {
				t.Fatalf("%v: %q %q", err, r.stdout, r.stderr)
			}
			var reason any
			if env.Error != nil {
				reason = env.Error.Details["reason"]
			}
			if r.code != c.code || reason != c.reason {
				t.Fatalf("exit %d, want %d: %s %+v", r.code, c.code, env.Data, env.Error)
			}
			asked, _ := os.ReadFile(calls)
			if first, _, _ := strings.Cut(string(asked), "\n"); !strings.HasSuffix(first, "park slot-01 --lease l1 --dry-run --timeout 2m0s") {
				t.Errorf("git-slot was asked %q", asked)
			}
			var closed struct {
				State string `json:"lifecycle_state"`
				Slot  struct{ State string }
			}
			if c.code == 0 && (json.Unmarshal(env.Data, &closed) != nil || closed.State != store.EpicClosed || closed.Slot.State != store.AcqReleased) {
				t.Errorf("the close: %s", env.Data)
			}
			if lc, _, err := s.EpicLifecycle(session); err != nil || (lc.State == store.EpicClosed) != (c.code == 0) {
				t.Errorf("the Epic is %s (%v)", lc.State, err)
			}
		})
	}
}
