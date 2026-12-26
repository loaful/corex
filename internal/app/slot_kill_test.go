package app

import (
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/loaful/corex/internal/amq"
)

// An `epic open` killed (SIGKILL: no defer, no cleanup) at any point of its
// slot acquisition leaves no slot unowned and unlisted, and a keyed retry
// never asks git-slot for a second slot once one may have been assigned.
// The open runs in a child process of this test binary
// (TestKilledOpenChild), killed at the point named:
//
//   - before-dispatch: as it lists Rex's sessions, before git-slot is asked;
//   - assign-unanswered: git-slot kills it as the assign starts, before
//     git-slot acted;
//   - assign-unrecorded: git-slot kills it right after attaching the slot,
//     before its answer was read;
//   - after-receipt: as it asks Rex for the session, once the slot's lease
//     is recorded.
const (
	killPointEnv = "COREX_TEST_KILL_POINT"
	killInfoEnv  = "COREX_TEST_KILL_INFO"
	killOpEnv    = "COREX_TEST_KILL_OP"
)

// killInfo is what the child tells the parent of its world before it opens.
type killInfo struct {
	Home, Stub, Root, Repo, Goal, Transcript, XDG string
}

func TestKilledOpenChild(t *testing.T) {
	point := os.Getenv(killPointEnv)
	if point == "" {
		t.Skip("run by TestAKilledOpenLeavesNoSlotUnownedOrUnlisted")
	}
	e, term, loc, goal, stub := worktreeWorld(t)
	die := func() { _ = syscall.Kill(os.Getpid(), syscall.SIGKILL); time.Sleep(time.Minute) }
	switch point {
	case "before-dispatch":
		term.listingSessions = die
	case "assign-unanswered":
		stub.set(func(s *stubState) { s.Assign = "kill-before" })
	case "assign-unrecorded":
		stub.set(func(s *stubState) { s.Assign = "kill-after" })
	case "after-receipt":
		term.creating = die
	}
	info := killInfo{Home: e.Paths.Home, Stub: stub.dir, Root: stub.state().Root, Repo: physical(t, filepath.Dir(goal)), Goal: goal, Transcript: e.TranscriptHome, XDG: os.Getenv("XDG_CONFIG_HOME")}
	b, _ := json.Marshal(info)
	if err := os.WriteFile(os.Getenv(killInfoEnv), b, 0o600); err != nil {
		t.Fatal(err)
	}
	res, err := openWithin(e, loc, EpicRequest{Name: "x", Dir: info.Repo, Goal: goal, Asked: "go", OpID: os.Getenv(killOpEnv)}, slotOpenBudget)
	t.Fatalf("the open was not killed at %s: %+v %v", point, res, err)
}

func TestAKilledOpenLeavesNoSlotUnownedOrUnlisted(t *testing.T) {
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for _, point := range []string{"before-dispatch", "assign-unanswered", "assign-unrecorded", "after-receipt"} {
		for _, opID := range []string{"", "op-killed"} {
			t.Run(point+"/op="+opID, func(t *testing.T) {
				shared := t.TempDir()
				infoPath := filepath.Join(shared, "info.json")
				cmd := exec.Command(self, "-test.run", "^TestKilledOpenChild$", "-test.count=1")
				// The killed child cleans nothing up: both the directories it can
				// take a temporary one from are this test's (t.TempDir prefers
				// GOTMPDIR, and the fixture trusts what lies under TMPDIR).
				cmd.Env = append(os.Environ(), killPointEnv+"="+point, killInfoEnv+"="+infoPath, killOpEnv+"="+opID, "TMPDIR="+shared, "GOTMPDIR="+shared, "GORACE=atexit_sleep_ms=0")
				out, err := cmd.CombinedOutput()
				var ee *exec.ExitError
				if !errors.As(err, &ee) || ee.Sys().(syscall.WaitStatus).Signal() != syscall.SIGKILL {
					t.Fatalf("the child was not killed: %v\n%s", err, out)
				}
				var info killInfo
				if b, err := os.ReadFile(infoPath); err != nil || json.Unmarshal(b, &info) != nil {
					t.Fatalf("the child's world: %v\n%s", err, out)
				}
				e, loc := killedWorld(t, info)
				stub := &gitSlotStub{t: t, dir: info.Stub, bin: filepath.Join(info.Stub, "git-slot")}
				assigns := stub.verbs("assign")
				slots := listedSlots(t, e)
				attached := stub.attached()
				switch point {
				case "before-dispatch":
					// Killed before git-slot was asked: nothing to own.
					if len(assigns) != 0 || len(attached) != 0 || len(slots) != 0 {
						t.Fatalf("assigns %q; attached %+v; listed %+v", assigns, attached, slots)
					}
					return
				case "after-receipt":
					// The slot is held under the lease its assign returned.
					if len(attached) != 1 || len(slots) != 1 || slots[0]["state"] != "held" || slots[0]["path"] != attached[0].Path || !strings.Contains(slots[0]["next_action"].(string), attached[0].Lease) {
						t.Fatalf("attached %+v; listed %+v", attached, slots)
					}
				default:
					// An assign may have run with no answer recorded: listed,
					// with no lease to prove which slot it took.
					if len(assigns) != 1 || len(slots) != 1 || slots[0]["state"] != "dispatched" || !strings.HasPrefix(slots[0]["branch"].(string), "epic/x-") {
						t.Fatalf("assigns %q; listed %+v", assigns, slots)
					}
					if point == "assign-unrecorded" && (len(attached) != 1 || attached[0].Branch != slots[0]["branch"]) {
						t.Fatalf("the slot git-slot attached %+v is not the one listed %+v", attached, slots)
					}
				}
				if opID == "" {
					return
				}
				// The keyed retry never asks for a second slot.
				res, err := openWithin(e, loc, EpicRequest{Name: "x", Dir: info.Repo, Goal: info.Goal, Asked: "go", OpID: opID}, slotOpenBudget)
				if got := stub.verbs("assign"); len(got) != 1 {
					t.Fatalf("the retry asked git-slot %q", got)
				}
				switch point {
				case "after-receipt":
					// It resumes the slot git-slot still holds under its lease.
					if res.SessionID == "" || res.Worktree == nil || res.Worktree.Dir != attached[0].Path {
						t.Fatalf("the retry: %+v %v", res, err)
					}
				default:
					if !hasReason(err, "worktree_uncertain") || res.SessionID != "" {
						t.Fatalf("the retry: %+v %v", res, err)
					}
					if slots := listedSlots(t, e); len(slots) != 1 || slots[0]["state"] != "uncertain" {
						t.Fatalf("after the retry, listed %+v", slots)
					}
				}
			})
		}
	}
}

// killedWorld is the Env of a killed child's records: its store, trust,
// and git-slot stub, with a Rex that has none of its sessions.
func killedWorld(t *testing.T, info killInfo) (Env, Location) {
	t.Helper()
	term := &fakeTerm{state: "idle", windows: map[string]string{"block:me": "window:me"}, tabs: map[string]string{"window:me": "me"}}
	e := fixture(t, term)
	e.Paths.Home = info.Home
	e.Store.P = e.Paths
	e.AMQ = &amq.Fake{}
	e.TranscriptHome = info.Transcript
	e.Slots = GitSlot{Bin: filepath.Join(info.Stub, "git-slot")}
	e.timings.awaitEpicMax = 50 * time.Millisecond
	t.Setenv("XDG_CONFIG_HOME", info.XDG)
	return e, Location{Block: "block:me"}
}
