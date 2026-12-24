package app

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/loaful/corex/internal/install"
)

// The same cases against the real git-slot of goal 07 (642fa86 or later),
// the first git-slot on PATH. A git-slot lacking 07's capabilities, or none,
// skips them, saying so: run them with goal 07's build first on PATH.

// realGitSlot is the git-slot on PATH, when it publishes every capability
// an Epic's worktree needs.
func realGitSlot(t *testing.T) string {
	t.Helper()
	bin, err := exec.LookPath("git-slot")
	if err != nil {
		t.Skip("git-slot is not on PATH: put goal 07's build (642fa86) first on PATH to run the real cases")
	}
	out, _ := exec.Command(bin, "--json", "version").Output()
	var env struct {
		Data struct {
			Version      string   `json:"version"`
			Commit       string   `json:"commit"`
			Capabilities []string `json:"capabilities"`
		} `json:"data"`
	}
	_ = json.Unmarshal(out, &env)
	for _, c := range allCapabilities {
		if !slices.Contains(env.Data.Capabilities, c) {
			t.Skipf("git-slot at %s (%s %s) lacks %s: put goal 07's build (642fa86) first on PATH to run the real cases", bin, env.Data.Version, env.Data.Commit, c)
		}
	}
	t.Logf("the real git-slot: %s, version %s, commit %s", bin, env.Data.Version, env.Data.Commit)
	return bin
}

// realSlotRow is one row of the real `git-slot ls`.
type realSlotRow struct {
	Slot, State, Branch, Path, Lease string
}

func realSlots(t *testing.T, bin, repo string) []realSlotRow {
	t.Helper()
	out, err := exec.Command(bin, "-C", repo, "--json", "--no-input", "ls", "--fields", "slot,state,branch,path,lease").Output()
	if err != nil {
		t.Fatalf("git-slot ls: %v %s", err, out)
	}
	var env struct {
		Data struct {
			Items []realSlotRow `json:"items"`
		} `json:"data"`
	}
	if err := json.Unmarshal(out, &env); err != nil {
		t.Fatal(err)
	}
	return env.Data.Items
}

// realWorld is openEpicWorld whose goal directory is a git repository
// (with a bare origin when origin is set) and whose git-slot is the real
// one, with its state and hooks of its own; the lead's harnesses trust the
// repository and its first slots.
func realWorld(t *testing.T, origin bool) (Env, *fakeTerm, Location, string, string) {
	t.Helper()
	bin := realGitSlot(t)
	e, term, loc, goal := openEpicWorld(t)
	repo := physical(t, filepath.Dir(goal))
	gitCommitted(t, repo)
	if origin {
		bare := filepath.Join(physical(t, t.TempDir()), "origin.git")
		for _, args := range [][]string{{"init", "-q", "--bare", bare}, {"-C", repo, "remote", "add", "origin", bare}, {"-C", repo, "push", "-q", "-u", "origin", "main"}, {"-C", repo, "remote", "set-head", "origin", "main"}} {
			if out, err := exec.Command("git", args...).CombinedOutput(); err != nil {
				t.Fatalf("git %v: %v\n%s", args, err, out)
			}
		}
	}
	t.Setenv("GIT_SLOT_STATE_DIR", t.TempDir())
	e.Slots = GitSlot{Bin: bin}
	e.timings.awaitEpicMax = 50 * time.Millisecond
	trustAgy(t, e, repo, repo+".slots/slot-01", repo+".slots/slot-02")
	if _, err := install.TrustClaudeProject(context.Background(), filepath.Join(e.TranscriptHome, ".claude.json"), repo); err != nil {
		t.Fatal(err)
	}
	return e, term, loc, goal, bin
}

// The real git-slot gives an Epic's lead a slot on a new branch of the
// Epic's, under a lease the acquisition holds, with and without an origin
// and --op-id; an open that then fails before its session started
// releases exactly that slot.
func TestTheRealGitSlotOwnsAndReleasesAnOpensSlot(t *testing.T) {
	for _, origin := range []bool{false, true} {
		for _, opID := range []string{"", "op-real"} {
			t.Run(map[bool]string{false: "no origin", true: "origin"}[origin]+"/op="+opID, func(t *testing.T) {
				e, term, loc, goal, bin := realWorld(t, origin)
				repo := physical(t, filepath.Dir(goal))
				req := EpicRequest{Name: "real", Dir: repo, Goal: goal, Asked: "go", OpID: opID}
				res, err := openWithin(e, loc, req, slotOpenBudget)
				if res.SessionID == "" || res.Worktree == nil || res.Worktree.Dir != repo+".slots/slot-01" {
					t.Fatalf("the open: %+v %v", res, err)
				}
				rows := realSlots(t, bin, repo)
				slots := listedSlots(t, e)
				if len(rows) != 1 || rows[0].State != "attached" || rows[0].Branch != res.Worktree.Branch || rows[0].Lease == "" ||
					len(slots) != 1 || slots[0]["state"] != "held" || slots[0]["session_id"] != res.SessionID || slots[0]["slot"] != rows[0].Slot {
					t.Fatalf("git-slot holds %+v; listed %+v", rows, slots)
				}

				// A second open fails once its slot is attached: that slot,
				// and only it, is released.
				term.newSessionErr = errors.New("rex: session.create refused")
				req.Name, req.OpID = "real two", opID+"-2"
				if opID == "" {
					req.OpID = ""
				}
				if _, err := openWithin(e, loc, req, slotOpenBudget); err == nil {
					t.Fatal("the failing open succeeded")
				}
				rows = realSlots(t, bin, repo)
				if len(rows) != 2 || rows[0].State != "attached" || rows[0].Branch != res.Worktree.Branch || rows[1].State != "free" {
					t.Fatalf("after the failed open git-slot holds %+v", rows)
				}
				if slots := listedSlots(t, e); len(slots) != 1 || slots[0]["session_id"] != res.SessionID {
					t.Fatalf("after the failed open, listed %+v", slots)
				}
			})
		}
	}
}

// The real git-slot's assign that attaches the slot and then fails (a
// post-assign hook, exit 7) is released, not launched.
func TestTheRealGitSlotsExit7AssignIsReleased(t *testing.T) {
	e, term, loc, goal, bin := realWorld(t, false)
	repo := physical(t, filepath.Dir(goal))
	if err := os.WriteFile(filepath.Join(os.Getenv("GIT_SLOT_STATE_DIR"), "config.toml"), []byte("post-assign = \"exit 42\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := openWithin(e, loc, EpicRequest{Name: "hook", Dir: repo, Goal: goal, Asked: "go"}, slotOpenBudget)
	if !hasReason(err, "worktree_hook_failed") || len(term.sessions_) != 0 {
		t.Fatalf("the open: %v; sessions %d", err, len(term.sessions_))
	}
	if rows := realSlots(t, bin, repo); len(rows) != 1 || rows[0].State != "free" {
		t.Fatalf("git-slot holds %+v", rows)
	}
	if slots := listedSlots(t, e); len(slots) != 0 || !strings.Contains(err.Error(), "released") {
		t.Fatalf("listed %+v; %v", slots, err)
	}
}

// realClose closes session as the user and returns its `slot`.
func realClose(t *testing.T, e Env, session string) map[string]any {
	t.Helper()
	return realCloseWith(t, e, CloseRequest{Session: session, Asked: "close it"})
}

// realForcedClose is realClose over what the Epic's worktree holds, which
// refuses the close, previewed or not, until it is forced: reason.
func realForcedClose(t *testing.T, e Env, session, reason string) map[string]any {
	t.Helper()
	for _, dry := range []bool{true, false} {
		if _, _, err := closeWith(t, e, CloseRequest{Session: session, Asked: "close it", DryRun: dry}); !hasReason(err, reason) {
			t.Fatalf("the close (dry run %v): %v, want %s", dry, err, reason)
		}
	}
	if killed := e.Rex.(*fakeTerm).killed; len(killed) != 0 {
		t.Fatalf("a refused close ended %v", killed)
	}
	return realCloseWith(t, e, CloseRequest{Session: session, Asked: "close it", Force: true})
}

func realCloseWith(t *testing.T, e Env, r CloseRequest) map[string]any {
	t.Helper()
	res, slot, err := closeWith(t, e, r)
	if err != nil || res["lifecycle_state"] != "closed" {
		t.Fatalf("the close: %v %v", res, err)
	}
	return slot
}

func gitIn(t *testing.T, dir string, args ...string) {
	t.Helper()
	if out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
}

// The real git-slot, with and without an origin: a close releases the
// Epic's slot after its lead switched branches in it, or once its work was
// squash-merged; refuses over a dirty or undelivered one, and forced, keeps
// it attached with its work, listed, until a close once it is clean; and
// never parks a successor the slot was given to since.
func TestTheRealGitSlotReleasesAClosedEpicsSlot(t *testing.T) {
	for _, origin := range []bool{false, true} {
		name := map[bool]string{false: "no origin", true: "origin"}[origin]
		open := func(t *testing.T) (Env, string, string, string) {
			e, _, loc, goal, bin := realWorld(t, origin)
			repo := physical(t, filepath.Dir(goal))
			res, err := openWithin(e, loc, EpicRequest{Name: "real", Dir: repo, Goal: goal, Asked: "go"}, slotOpenBudget)
			if res.SessionID == "" || res.Worktree == nil {
				t.Fatalf("the open: %+v %v", res, err)
			}
			return e, bin, repo, res.SessionID
		}
		t.Run(name+"/lead switched branches", func(t *testing.T) {
			e, bin, repo, session := open(t)
			gitIn(t, repo+".slots/slot-01", "switch", "-q", "-c", "lead/elsewhere")
			if slot := realClose(t, e, session); slot == nil || slot["state"] != "released" {
				t.Fatalf("the close's slot: %v", slot)
			}
			if rows := realSlots(t, bin, repo); len(rows) != 1 || rows[0].State != "free" {
				t.Fatalf("git-slot holds %+v", rows)
			}
		})
		t.Run(name+"/dirty", func(t *testing.T) {
			e, bin, repo, session := open(t)
			work := filepath.Join(repo+".slots/slot-01", "work.txt")
			if err := os.WriteFile(work, []byte("unsaved\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			slot := realForcedClose(t, e, session, "worktree_dirty")
			if slot == nil || slot["state"] != "kept" {
				t.Fatalf("the close's slot: %v", slot)
			}
			if b, err := os.ReadFile(work); err != nil || string(b) != "unsaved\n" {
				t.Fatalf("the work: %q %v", b, err)
			}
			if rows := realSlots(t, bin, repo); len(rows) != 1 || rows[0].State != "attached" {
				t.Fatalf("git-slot holds %+v", rows)
			}
			if listed := listedSlots(t, e); len(listed) != 1 || listed[0]["state"] != "kept" {
				t.Fatalf("listed %+v", listed)
			}
			if err := os.Remove(work); err != nil {
				t.Fatal(err)
			}
			if slot := realClose(t, e, session); slot == nil || slot["state"] != "released" || len(listedSlots(t, e)) != 0 {
				t.Fatalf("the close once clean: %v", slot)
			}
			if rows := realSlots(t, bin, repo); len(rows) != 1 || rows[0].State != "free" {
				t.Fatalf("git-slot holds %+v", rows)
			}
		})
		t.Run(name+"/undelivered", func(t *testing.T) {
			e, bin, repo, session := open(t)
			slotDir := repo + ".slots/slot-01"
			if err := os.WriteFile(filepath.Join(slotDir, "done.txt"), []byte("done\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			gitIn(t, slotDir, "add", "done.txt")
			gitIn(t, slotDir, "-c", "user.name=t", "-c", "user.email=t@example.com", "commit", "-q", "-m", "work")
			slot := realForcedClose(t, e, session, "worktree_unpushed_commits")
			t.Logf("the close's slot: %v", slot)
			if slot == nil || slot["state"] != "kept" {
				t.Fatalf("the close's slot: %v", slot)
			}
			if rows := realSlots(t, bin, repo); len(rows) != 1 || rows[0].State != "attached" {
				t.Fatalf("git-slot holds %+v", rows)
			}
			if _, err := os.Stat(filepath.Join(slotDir, "done.txt")); err != nil {
				t.Fatalf("the work: %v", err)
			}
			if listed := listedSlots(t, e); len(listed) != 1 || listed[0]["state"] != "kept" {
				t.Fatalf("listed %+v", listed)
			}
		})
		if origin {
			// The Hub squash-merges a Slice and deletes its branch, then
			// closes: no ref reaches the commits, yet nothing is undelivered.
			t.Run(name+"/squash-merged", func(t *testing.T) {
				e, bin, repo, session := open(t)
				slotDir := repo + ".slots/slot-01"
				if err := os.WriteFile(filepath.Join(slotDir, "done.txt"), []byte("done\n"), 0o600); err != nil {
					t.Fatal(err)
				}
				id := []string{"-c", "user.name=t", "-c", "user.email=t@example.com"}
				gitIn(t, slotDir, "add", "done.txt")
				gitIn(t, slotDir, append(id, "commit", "-q", "-m", "work")...)
				gitIn(t, slotDir, "push", "-q", "origin", "HEAD:refs/heads/work")
				merger := filepath.Join(t.TempDir(), "merger")
				gitIn(t, repo, "worktree", "add", "-q", "--detach", merger, "origin/main")
				gitIn(t, merger, "merge", "-q", "--squash", "origin/work")
				gitIn(t, merger, append(id, "commit", "-q", "-m", "work (#1)")...)
				gitIn(t, merger, "push", "-q", "origin", "HEAD:main", ":work")
				gitIn(t, repo, "worktree", "remove", merger)
				gitIn(t, repo, "fetch", "-q", "--prune", "origin")
				if st := WorktreeStatusOf(context.Background(), slotDir, "origin/main"); st.Unpushed != 1 {
					t.Fatalf("the case is not one no ref reaches: %+v", st)
				}
				if slot := realClose(t, e, session); slot == nil || slot["state"] != "released" {
					t.Fatalf("the close's slot: %v", slot)
				}
				if rows := realSlots(t, bin, repo); len(rows) != 1 || rows[0].State != "free" {
					t.Fatalf("git-slot holds %+v", rows)
				}
			})
		}
		t.Run(name+"/successor", func(t *testing.T) {
			e, bin, repo, session := open(t)
			for _, args := range [][]string{{"park", "slot-01"}, {"assign", "someone/else", "--new-branch", "--from", "main", "--no-cd"}} {
				if out, err := exec.Command(bin, append([]string{"-C", repo, "--json", "--no-input"}, args...)...).CombinedOutput(); err != nil {
					t.Fatalf("git-slot %v: %v\n%s", args, err, out)
				}
			}
			if slot := realClose(t, e, session); slot == nil || slot["state"] != "ended" {
				t.Fatalf("the close's slot: %v", slot)
			}
			if rows := realSlots(t, bin, repo); len(rows) != 1 || rows[0].State != "attached" || rows[0].Branch != "someone/else" {
				t.Fatalf("the successor's slot: %+v", rows)
			}
		})
	}
}
