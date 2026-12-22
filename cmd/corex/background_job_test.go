package main

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/loaful/corex/internal/cli"
	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/store"
)

// Each command as the user's own background job runs it: the built binary,
// ME_LANE=delegated, and no agent above it, whoever runs this test (the
// process is orphaned first, so its parent is init). Every read of a Hub's
// Epics answers with what is there; every other command of the Operator's,
// the approver's, and the user's is refused with guard_denied; and nothing
// under the state directory changes.
func TestBackgroundJob(t *testing.T) {
	home, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(home, "corex")
	if out, err := exec.Command("go", "build", "-ldflags", "-X github.com/loaful/corex/internal/app.FenceRoot="+filepath.Join(home, "fence"), "-o", bin, ".").CombinedOutput(); err != nil {
		t.Fatalf("build: %v\n%s", err, out)
	}
	const server, session, block = "unix:///job.sock", "session:01a1eac4-f222-7d79-9291-9a8a86d39ec3", "block:01a1eac4-f222-7d79-9291-9a8a86d39ec4"
	hub, state := filepath.Join(home, "hub"), filepath.Join(home, "state")
	if err := os.Mkdir(hub, 0o700); err != nil {
		t.Fatal(err)
	}
	rex := filepath.Join(home, "rex")
	if err := os.WriteFile(rex, []byte(`#!/bin/sh
case "$*" in
*whoami*) echo '{"instance_id":"i-1","endpoint":"`+server+`"}' ;;
*"block ls"*) echo '{"blocks":[{"block_id":"`+block+`","window_id":"window:1"}]}' ;;
*) echo "unexpected: $*" >&2; exit 1 ;;
esac
`), 0o700); err != nil {
		t.Fatal(err)
	}
	amq := filepath.Join(home, "amq")
	if err := os.WriteFile(amq, []byte("#!/bin/sh\nexit 1\n"), 0o700); err != nil {
		t.Fatal(err)
	}

	s, now := store.Store{P: store.Paths{Home: state}}, time.Now().UTC()
	epic, key := core.SessionKey{Server: server, SessionID: session}, core.NewHubKey(server, hub)
	contract := filepath.Join(home, "goal.md")
	for _, err := range []error{
		os.WriteFile(contract, []byte("GOAL: x\n"), 0o600),
		s.PutLink(core.Link{Hub: key, Epic: epic, CreatedAt: now}),
		s.PutSessionPolicy(store.SessionPolicy{Kind: store.PolicyEpic, SessionID: session, Server: server, LeadRole: "implementer", LeadHandle: "claude-02"}),
		s.PutEpicLifecycle(store.EpicLifecycle{SessionID: session, Server: server, Hub: key, Name: "job-epic", State: store.EpicOpened, OpenedAt: now, UpdatedAt: now}),
		putAgent(s, testAgent{Handle: "claude-02", Kind: core.Claude, Role: "implementer", Server: server, SessionID: session, WindowID: "window:1", BlockID: block, AgentPID: 999999, AdoptedAt: now, Delegated: true}),
		func() error {
			_, err := s.PutGrant(store.Grant{Asked: "run it", RelayedBy: core.UserHandle, RelayedRole: core.GrantRoleUser, RelayedAt: now, SessionID: session,
				Contract: contract, ContractSHA256: store.ContractDigest([]byte("GOAL: x\n"))})
			return err
		}(),
	} {
		if err != nil {
			t.Fatal(err)
		}
	}

	runs := 0
	// orphaned runs args with no process of this test above it.
	orphaned := func(lane string, args ...string) (int, envelope) {
		t.Helper()
		runs++
		base := filepath.Join(home, "run-"+strconv.Itoa(runs))
		cmd := exec.Command("/bin/sh", append([]string{"-c", `base=$1; shift
(while kill -0 $$ 2>/dev/null; do sleep 0.01; done
"$@" >"$base.out" 2>"$base.err" </dev/null; echo $? >"$base.tmp"; mv "$base.tmp" "$base.code") >/dev/null 2>&1 &`, "sh", base, bin}, args...)...)
		cmd.Dir = home
		cmd.Env = []string{"HOME=" + home, "PATH=/usr/bin:/bin", "COREX_HOME=" + state, "XDG_CONFIG_HOME=" + filepath.Join(home, ".config"),
			"COREX_REX=" + rex, "COREX_AMQ=" + amq, "ME_HUB=" + hub, "ME_LANE=" + lane}
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%q: %v %s", args, err, out)
		}
		var code []byte
		for deadline := time.Now().Add(30 * time.Second); ; time.Sleep(10 * time.Millisecond) {
			var err error
			if code, err = os.ReadFile(base + ".code"); err == nil {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("%q did not end in 30s", args)
			}
		}
		stdout, _ := os.ReadFile(base + ".out")
		stderr, _ := os.ReadFile(base + ".err")
		n, err := strconv.Atoi(strings.TrimSpace(string(code)))
		if err != nil {
			t.Fatal(err)
		}
		return n, decode(t, args, result{code: n, stdout: string(stdout), stderr: string(stderr)})
	}

	// The user proposes: the human gate and the Operator's write pass, so no
	// refusal below is for what runs this test.
	if code, env := orphaned("", "hub", "add", hub, "--dry-run"); code != 0 {
		t.Fatalf("the orphaned process is not taken for the user: exit %d %+v", code, env.Error)
	}
	if code, env := orphaned("", "epic", "amend", session, "--asked", "also cover logout", "--op-id", "op-1"); code != 0 {
		t.Fatalf("the user's proposal: exit %d %+v", code, env.Error)
	}
	if code, env := orphaned("", "hub", "inbox"); code != 0 {
		t.Fatalf("the user's inbox: exit %d %+v", code, env.Error)
	}
	files := func() map[string]string {
		out := map[string]string{}
		if err := filepath.WalkDir(state, func(p string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() {
				return err
			}
			b, err := os.ReadFile(p)
			out[p] = fmt.Sprintf("%x", sha256.Sum256(b))
			return err
		}); err != nil {
			t.Fatal(err)
		}
		return out
	}
	before := files()

	reads := map[string]struct {
		args []string
		want string // in the data
	}{
		"epic list":       {[]string{"--hub=" + hub, "--include-closed"}, `"job-epic"`},
		"epic show":       {[]string{session}, `"job-epic"`},
		"epic grant":      {[]string{session}, `"contract_sha256_ok":true`},
		"epic amend list": {[]string{"--hub=" + hub}, `"am-1"`},
		"epic amend show": {[]string{"am-1", "--hub=" + hub}, "also cover logout"},
		"hub inbox":       {[]string{"--hub=" + hub, "--since=0", "--limit=200"}, `"amendment"`},
		"agent list":      {[]string{"--session=" + session, "--fields=handle,kind,role,task,session_id,cwd,lifecycle"}, `"claude-02"`},
		"consult list":    {[]string{"--hub=" + hub}, `"items":[]`},
		"epic artifacts":  {[]string{session}, `"items":[]`},
		"epic diff":       {[]string{session}, ""}, // no worktree slot: not_found
	}
	for name, r := range reads {
		code, env := orphaned("delegated", append(strings.Fields(name), r.args...)...)
		if name == "epic diff" {
			if code != 4 || env.code() != "not_found" {
				t.Errorf("%s as the job: exit %d %+v, want 4 not_found", name, code, env.Error)
			}
		} else if code != 0 || !strings.Contains(string(env.Data), r.want) {
			t.Errorf("%s as the job: exit %d %s %+v, want %s", name, code, env.Data, env.Error, r.want)
		}
	}
	guarded := 0
	for _, cmd := range registry().Commands {
		switch {
		case readsOnly(cmd):
			if _, ok := reads[cmd.Name()]; !ok {
				t.Errorf("%s admits the background job, and this test does not run it", cmd.Name())
			}
			continue
		case cmd.Guard == cli.GuardNone, cmd.Guard == cli.GuardProducer:
			continue
		}
		guarded++
		args := invocation(t, cmd, "", "", "")
		if code, env := orphaned("delegated", args...); code != 6 || env.code() != "guard_denied" || env.Error.Details["reason"] != "delegated" {
			t.Errorf("%q as the job: exit %d %+v, want 6 guard_denied delegated", args, code, env.Error)
		}
	}
	if guarded == 0 {
		t.Error("no guarded command was tried")
	}
	if after := files(); !maps.Equal(after, before) {
		b, _ := json.Marshal([]any{slices.Sorted(maps.Keys(before)), slices.Sorted(maps.Keys(after))})
		t.Errorf("the job changed the state directory: %s", b)
	}
}
