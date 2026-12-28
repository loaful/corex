package app

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// A git-slot stub speaking the envelopes of git-slot goal 07 (642fa86):
// `version`, `assign <branch> --new-branch`, `ls`, and `park <slot>
// --lease`. It is this test binary, run through a wrapper script that sets
// gitSlotStubEnv to its state directory (TestMain dispatches to it). Its
// state (stubState) is a JSON file there, and every call is appended to
// calls.log, so a test sees exactly what the adapter asked.

const gitSlotStubEnv = "COREX_TEST_GIT_SLOT_STUB"

// slotOpenBudget bounds an open over a git-slot (the stub, a race-built
// re-exec of this binary, or the real one) and Git: a loaded machine runs
// several of their calls in it, so give subprocesses generous headroom while
// worktree/slot test worlds bound the fake lead's unadopted await separately.
const slotOpenBudget = 15 * time.Second

// allCapabilities are those 642fa86 publishes.
var allCapabilities = []string{"lease_fence", "exclusive_assign", "committed_phase", "exact_delivery", "local_release"}

type stubSlot struct {
	N      int    `json:"n"`
	Path   string `json:"path"`
	State  string `json:"state"` // free, attached, broken
	Branch string `json:"branch"`
	Lease  string `json:"lease"`
}

type stubState struct {
	Root         string     `json:"root"` // where slot-NN are made
	Capabilities []string   `json:"capabilities"`
	Branches     []string   `json:"branches"` // branches that exist
	Slots        []stubSlot `json:"slots"`
	// Assign: "" assigns; "fail:<code>" refuses with nothing attached;
	// "partial:<code>" attaches, then fails (exit 7); "unleased:<code>"
	// switches the slot's checkout, then fails to write its lease mark
	// (changed, not attached, no lease); "kill-before" kills the caller
	// before acting, "kill-after" right after attaching; "die" exits with
	// no envelope after attaching; "timeout" sleeps for --timeout and emits
	// a cancelled envelope; "hang" ignores --timeout and sleeps a minute.
	Assign string `json:"assign"`
	// Park: "" releases; "refuse:<code>" refuses, changing nothing;
	// "partial:<code>" releases, then fails (exit 7); "die" exits with no
	// envelope, changing nothing; "hold:<code>" writes the file "held" in
	// the stub's directory, then refuses like "refuse:" once the file "go"
	// exists there (a late answer).
	Park string `json:"park"`
	// Plan is what a park's --dry-run says, apart from Park, so a test can
	// change the slot between a close's check and its release: "" would
	// release; "refuse:<code>" refuses; "die" exits with no envelope;
	// "slow:<duration>" takes that long first, or as long as --timeout gives
	// it and answers cancelled then, and goes on as ":<plan>" after it says.
	Plan string `json:"plan"`
	// Version: "" answers; "die" exits with no envelope.
	Version string `json:"version"`
}

func (s *stubState) slot(id string) *stubSlot {
	for i := range s.Slots {
		if fmt.Sprintf("slot-%02d", s.Slots[i].N) == id {
			return &s.Slots[i]
		}
	}
	return nil
}

func stubEnvelope(ok bool, exit int, changed bool, data any, code, msg string, details map[string]any) []byte {
	env := map[string]any{"ok": ok, "v": 1, "changed": changed, "exit": exit, "meta": map[string]any{"complete": exit == 0}, "warnings": []string{}}
	if data != nil {
		env["data"] = data
	}
	if !ok {
		e := map[string]any{"code": code, "message": msg, "retryable": false, "details": details}
		if code == "hook_unapproved" {
			e["hint"] = "git-slot hook approve --confirm abc"
		}
		env["error"] = e
	}
	b, _ := json.Marshal(env)
	return b
}

// runGitSlotStub is the stub's main: its exit status.
func runGitSlotStub(dir string, args []string) int {
	parent := os.Getppid()
	// pause sleeps for d, but no longer than the caller lives: a killed test
	// leaves no stub behind.
	pause := func(d time.Duration) {
		for end := time.Now().Add(d); time.Now().Before(end) && os.Getppid() == parent; {
			time.Sleep(min(50*time.Millisecond, time.Until(end)))
		}
	}
	f, _ := os.OpenFile(filepath.Join(dir, "calls.log"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	fmt.Fprintln(f, strings.Join(args, " "))
	f.Close()
	var st stubState
	b, err := os.ReadFile(filepath.Join(dir, "state.json"))
	if err != nil || json.Unmarshal(b, &st) != nil {
		fmt.Fprintln(os.Stderr, "stub state:", err)
		return 1
	}
	save := func() {
		b, _ := json.Marshal(st)
		_ = os.WriteFile(filepath.Join(dir, "state.json"), b, 0o600)
	}
	out := func(exit int, env []byte) int { os.Stdout.Write(append(env, '\n')); return exit }
	// Global flags: -C <repo> --json --no-input.
	for len(args) > 0 && strings.HasPrefix(args[0], "-") {
		if args[0] == "-C" {
			args = args[1:]
		}
		args = args[1:]
	}
	if len(args) == 0 {
		return out(2, stubEnvelope(false, 2, false, nil, "usage", "no command", nil))
	}
	flag := func(name string) string {
		if i := slices.Index(args, name); i >= 0 && i+1 < len(args) {
			return args[i+1]
		}
		return ""
	}
	switch args[0] {
	case "version":
		if st.Version == "die" {
			return 1
		}
		return out(0, stubEnvelope(true, 0, false, map[string]any{"name": "git-slot", "version": "0.1.0-stub", "envelope_version": 1, "capabilities": st.Capabilities}, "", "", nil))
	case "assign":
		branch := args[1]
		if !slices.Contains(args, "--new-branch") {
			// Plain assign takes an existing branch as it is.
			for i := range st.Slots {
				if st.Slots[i].Branch == branch && st.Slots[i].State == "attached" {
					s := st.Slots[i]
					return out(0, stubEnvelope(true, 0, false, map[string]any{"slot": s.N, "slot_id": fmt.Sprintf("slot-%02d", s.N), "path": s.Path, "branch": branch, "created_branch": false, "changed": false, "attached": true, "lease": s.Lease}, "", "", nil))
				}
			}
		} else if slices.Contains(st.Branches, branch) || slices.ContainsFunc(st.Slots, func(s stubSlot) bool { return s.Branch == branch }) {
			return out(5, stubEnvelope(false, 5, false, nil, "branch_exists", "branch "+branch+" already exists (branch); --new-branch only creates a new one", map[string]any{"branch": branch, "reason": "branch"}))
		}
		mode := st.Assign
		if mode == "kill-before" {
			_ = syscall.Kill(parent, syscall.SIGKILL)
			pause(time.Minute)
			return 1 // acting now would put a slot back where the test has cleaned up
		}
		if mode == "timeout" {
			d, err := time.ParseDuration(flag("--timeout"))
			if err != nil || d <= 0 {
				return out(2, stubEnvelope(false, 2, false, nil, "invalid_input", "invalid --timeout "+flag("--timeout"), nil))
			}
			pause(d)
			return out(1, stubEnvelope(false, 1, false, nil, "cancelled", "assign timed out after "+d.String(), nil))
		}
		if mode == "hang" {
			pause(time.Minute)
			return 1
		}
		if code, ok := strings.CutPrefix(mode, "fail:"); ok {
			return out(5, stubEnvelope(false, 5, false, nil, code, "refused", nil))
		}
		var s *stubSlot
		for i := range st.Slots {
			if st.Slots[i].State == "free" {
				s = &st.Slots[i]
				break
			}
		}
		if s == nil {
			n := len(st.Slots) + 1
			st.Slots = append(st.Slots, stubSlot{N: n, Path: filepath.Join(st.Root, fmt.Sprintf("slot-%02d", n))})
			s = &st.Slots[len(st.Slots)-1]
		}
		if err := os.MkdirAll(s.Path, 0o700); err != nil {
			return 1
		}
		if code, ok := strings.CutPrefix(mode, "unleased:"); ok {
			s.State, s.Branch, s.Lease = "attached", branch, ""
			st.Branches = append(st.Branches, branch)
			save()
			return out(1, stubEnvelope(false, 1, true, map[string]any{"slot": s.N, "slot_id": fmt.Sprintf("slot-%02d", s.N), "path": s.Path, "branch": branch, "attached": false}, code, "write worktree lock: rename: file exists", nil))
		}
		lease := make([]byte, 16)
		_, _ = rand.Read(lease)
		s.State, s.Branch, s.Lease = "attached", branch, hex.EncodeToString(lease)
		st.Branches = append(st.Branches, branch)
		save()
		data := map[string]any{"slot": s.N, "slot_id": fmt.Sprintf("slot-%02d", s.N), "path": s.Path, "branch": branch, "created_branch": true, "changed": true, "attached": true, "lease": s.Lease,
			"start_point": map[string]any{"ref": flag("--from"), "source": "explicit"}}
		switch {
		case mode == "kill-after":
			_ = syscall.Kill(parent, syscall.SIGKILL)
			pause(time.Minute)
		case mode == "die":
			return 1
		case strings.HasPrefix(mode, "partial:"):
			return out(7, stubEnvelope(false, 7, true, data, strings.TrimPrefix(mode, "partial:"), "post-assign hook failed", nil))
		}
		return out(0, stubEnvelope(true, 0, true, data, "", "", nil))
	case "ls":
		items := []map[string]any{}
		for _, s := range st.Slots {
			items = append(items, map[string]any{"slot": fmt.Sprintf("slot-%02d", s.N), "state": s.State, "branch": s.Branch, "path": s.Path, "lease": s.Lease})
		}
		return out(0, stubEnvelope(true, 0, false, map[string]any{"items": items, "total": len(items)}, "", "", nil))
	case "park":
		lease := flag("--lease")
		s := st.slot(args[1])
		if s == nil {
			return out(4, stubEnvelope(false, 4, false, nil, "not_found", "there is no "+args[1], map[string]any{"slot": args[1]}))
		}
		if lease != "" && (s.Lease != lease || s.State == "free") {
			return out(5, stubEnvelope(false, 5, false, nil, "lease_mismatch", args[1]+" no longer holds the occupancy of that lease", map[string]any{"state": s.State, "branch": s.Branch, "path": s.Path}))
		}
		if s.State == "broken" {
			return out(5, stubEnvelope(false, 5, false, nil, "slot_broken", args[1]+" is broken; fix each problem, then park again", map[string]any{"branch": s.Branch,
				"problems": []map[string]any{{"code": "upstream_default", "member": ".", "message": "branch " + s.Branch + " tracks origin/main, the default branch",
					"next_action": "git branch --unset-upstream " + s.Branch}}}))
		}
		mode, dry := st.Park, slices.Contains(args, "--dry-run")
		if dry {
			mode = st.Plan
		}
		if slow, ok := strings.CutPrefix(mode, "slow:"); ok {
			slow, mode, _ = strings.Cut(slow, ":")
			takes, _ := time.ParseDuration(slow)
			if limit, err := time.ParseDuration(flag("--timeout")); err == nil && limit < takes {
				pause(limit)
				return out(1, stubEnvelope(false, 1, false, nil, "cancelled", "git status stopped: context deadline exceeded", nil))
			}
			pause(takes)
		}
		if mode == "die" {
			return 1
		}
		if code, ok := strings.CutPrefix(mode, "hold:"); ok {
			_ = os.WriteFile(filepath.Join(dir, "held"), nil, 0o600)
			for deadline := time.Now().Add(20 * time.Second); time.Now().Before(deadline) && os.Getppid() == parent; time.Sleep(10 * time.Millisecond) {
				if _, err := os.Stat(filepath.Join(dir, "go")); err == nil {
					break
				}
			}
			mode = "refuse:" + code
		}
		if code, ok := strings.CutPrefix(mode, "refuse:"); ok {
			return out(5, stubEnvelope(false, 5, false, nil, code, args[1]+" refused: "+code, map[string]any{"branch": s.Branch}))
		}
		branch := s.Branch
		if dry {
			return out(0, stubEnvelope(true, 0, true, map[string]any{"slot": s.N, "slot_id": args[1], "path": s.Path, "state": "attached", "branch": branch, "released": false, "changed": true, "dry_run": true}, "", "", nil))
		}
		s.State, s.Branch, s.Lease = "free", "", ""
		save()
		data := map[string]any{"slot": s.N, "slot_id": args[1], "path": s.Path, "state": "attached", "branch": branch, "released": true, "changed": true}
		if code, ok := strings.CutPrefix(mode, "partial:"); ok {
			return out(7, stubEnvelope(false, 7, true, data, code, "post-park hook failed", nil))
		}
		return out(0, stubEnvelope(true, 0, true, data, "", "", nil))
	}
	return out(2, stubEnvelope(false, 2, false, nil, "usage", "unknown command "+args[0], nil))
}

// gitSlotStub is a test's handle on a stub: its executable and state.
type gitSlotStub struct {
	t        *testing.T
	dir, bin string
}

// newGitSlotStub makes a stub with every capability, whose new slots are
// made under root.
func newGitSlotStub(t *testing.T, root string) *gitSlotStub {
	t.Helper()
	dir := t.TempDir()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(dir, "git-slot")
	// A race-enabled binary sleeps a second at exit by default.
	script := "#!/bin/sh\nGORACE=atexit_sleep_ms=0 " + gitSlotStubEnv + "=" + strconv.Quote(dir) + " exec " + strconv.Quote(self) + " \"$@\"\n"
	if err := os.WriteFile(bin, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	s := &gitSlotStub{t: t, dir: dir, bin: bin}
	s.put(stubState{Root: root, Capabilities: slices.Clone(allCapabilities)})
	return s
}

func (s *gitSlotStub) state() stubState {
	s.t.Helper()
	var st stubState
	b, err := os.ReadFile(filepath.Join(s.dir, "state.json"))
	if err != nil || json.Unmarshal(b, &st) != nil {
		s.t.Fatalf("the stub's state: %v", err)
	}
	return st
}

func (s *gitSlotStub) put(st stubState) {
	s.t.Helper()
	b, _ := json.Marshal(st)
	if err := os.WriteFile(filepath.Join(s.dir, "state.json"), b, 0o600); err != nil {
		s.t.Fatal(err)
	}
}

// set changes the stub's state.
func (s *gitSlotStub) set(f func(*stubState)) {
	st := s.state()
	f(&st)
	s.put(st)
}

// calls are the commands the stub was asked, each without its global
// flags, joined by spaces.
func (s *gitSlotStub) calls() []string {
	s.t.Helper()
	b, err := os.ReadFile(filepath.Join(s.dir, "calls.log"))
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		s.t.Fatal(err)
	}
	var out []string
	for _, l := range strings.Split(strings.TrimSpace(string(b)), "\n") {
		f := strings.Fields(l)
		for len(f) > 0 && strings.HasPrefix(f[0], "-") {
			if f[0] == "-C" {
				f = f[1:]
			}
			f = f[1:]
		}
		out = append(out, strings.Join(f, " "))
	}
	return out
}

// verbs are the calls whose command is verb, the dry runs, which change
// nothing, left out.
func (s *gitSlotStub) verbs(verb string) []string {
	var out []string
	for _, c := range s.calls() {
		if (c == verb || strings.HasPrefix(c, verb+" ")) && !strings.Contains(c+" ", " --dry-run ") {
			out = append(out, c)
		}
	}
	return out
}

// attached are the stub's slots attached now.
func (s *gitSlotStub) attached() []stubSlot {
	var out []stubSlot
	for _, sl := range s.state().Slots {
		if sl.State == "attached" {
			out = append(out, sl)
		}
	}
	return out
}
