package main

import (
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/loaful/corex/internal/amq"
	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/store"
)

// clearHarnessSessions keeps the session of the agent running these tests,
// which its harness set in this environment, from deciding who the caller is.
func clearHarnessSessions(t *testing.T) {
	t.Helper()
	for _, v := range []string{"CLAUDE_CODE_SESSION_ID", "CODEX_THREAD_ID", "PI_SESSION_ID", "ANTIGRAVITY_CONVERSATION_ID"} {
		t.Setenv(v, "")
	}
}

// Exercise the public command with two tabs in one session, and records of
// another session. Stored windows deliberately lag the layout for agents moved
// between the tabs.
func whoFixture(t *testing.T) {
	t.Helper()
	dir := t.TempDir()
	clearHarnessSessions(t)
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	bin := filepath.Join(dir, "rex")
	script := fmt.Sprintf(`#!/bin/sh
shift
if [ "$1" = "-S" ]; then shift 2; fi
case "$*" in
  'whoami --json') echo '{"instance_id":"test","endpoint":"unix:///test.sock"}' ;;
  'block inspect block:self --json')
    case "$WHO_TEST_MODE" in
      unavailable) exit 4 ;;
      unknown) echo '{"session_id":"session:1","block":{"block_id":"block:self"}}'; exit 0 ;;
    esac
    echo '{"session_id":"session:1","block":{"block_id":"block:self","window_id":"window:1"}}' ;;
  'block ls -s session:1 --json')
    if [ "$WHO_TEST_MODE" = "list-failed" ]; then exit 4; fi
    echo '{"blocks":[{"block_id":"block:self","window_id":"window:1"},{"block_id":"block:mate","window_id":"window:1"},{"block_id":"block:moved-in","window_id":"window:1"},{"block_id":"block:other","window_id":"window:2"},{"block_id":"block:moved-out","window_id":"window:2"}]}' ;;
  'block inspect block:closed --json'|'block inspect block:closed-2 --json') exit 3 ;;
  'block inspect block:other --json'|'block inspect block:moved-out --json') echo '{"session_id":"session:1","block":{"window_id":"window:2"}}' ;;
  'block inspect '* ) echo '{"session_id":"session:1","block":{"window_id":"window:1"}}' ;;
  'session inspect session:1 --json') echo '{"session_id":"session:1","label":"Project","windows":[{"window_id":"window:1","label":"Work"}]}' ;;
  'block call -b block:other process')
    if [ "$WHO_TEST_MODE" = "other-gone" ]; then exit 3; fi
    echo '{"foreground":{"pid":%d,"name":"pi"}}' ;;
  'block call -b block:closed process'|'block call -b block:closed-2 process') exit 3 ;;
  'block call -b block:away process') exit 3 ;;
  'block call -b '*' program_status'*)
    echo "$*" >> "$WHO_TEST_LOOKS"
    if [ "$WHO_TEST_MODE" = "blocked" ]; then echo '{"records":[{"id":"","state":"blocked","kind":"permission","app":"pi"}]}'; else echo '{"records":[]}'; fi ;;
  'capture -b '*) echo "$*" >> "$WHO_TEST_LOOKS"; echo 'pi' ;;
  'block call '* ) echo '{"foreground":{"pid":%d,"name":"pi"}}' ;;
  *) echo "unexpected Rex command: $*" >&2; exit 1 ;;
esac
`, os.Getpid(), os.Getpid())
	if err := os.WriteFile(bin, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("COREX_REX", bin)
	t.Setenv("COREX_AMQ", "/usr/bin/false") // discovery must not need an AMQ subprocess
	t.Setenv("COREX_HOME", dir)
	t.Setenv("REX_SERVER", "unix:///test.sock")
	t.Setenv("REX_SESSION", "session:stale") // use the block's current location
	t.Setenv("REX_BLOCK", "block:self")
	t.Setenv("WHO_TEST_MODE", "")
	t.Setenv("WHO_TEST_LOOKS", filepath.Join(dir, "looks")) // every status read and capture
	s := store.Store{P: store.Paths{Home: dir}}
	for _, agent := range []struct{ handle, block, window, server, role string }{
		{"pi-self", "self", "1", "test", ""},
		{"pi-mate", "mate", "1", "test", "reviewer"},
		{"pi-moved-in", "moved-in", "2", "test", ""},
		{"pi-other", "other", "2", "test", ""},
		{"pi-moved-out", "moved-out", "1", "test", ""},
		{"pi-other-server", "mate", "1", "elsewhere", ""},
	} {
		if err := putAgent(s, testAgent{
			Handle: core.Handle(agent.handle), Kind: core.Pi, Role: agent.role, AgentPID: os.Getpid(),
			BlockID: "block:" + agent.block, SessionID: "session:1", WindowID: "window:" + agent.window, Server: "unix:///" + agent.server + ".sock",
		}); err != nil {
			t.Fatal(err)
		}
	}
	now := time.Now()
	for _, r := range []testAgent{
		{Handle: "pi-departed-1", SessionID: "session:1", WindowID: "window:1"},
		{Handle: "pi-departed-2", SessionID: "session:1", WindowID: "window:2"},
		{Handle: "pi-departed-elsewhere", SessionID: "session:2", WindowID: "window:9"},
	} {
		r.Kind, r.BlockID, r.Server, r.DepartedAt = core.Pi, "block:"+string(r.Handle), "unix:///test.sock", &now
		if err := putAgent(s, r); err != nil {
			t.Fatal(err)
		}
	}
}

// agentText runs an agent verb in text mode (--text): the table on stdout,
// diagnostics on stderr.
func agentText(t *testing.T, args ...string) (int, string, string) {
	t.Helper()
	r := invoke(t, "", append(args, "--text")...)
	return r.code, r.stdout, r.stderr
}

// collect runs `agent collect` in machine mode and returns its exit status
// and its warnings joined: what reconciliation could not settle.
func collect(t *testing.T) (int, string) {
	t.Helper()
	code, env := machine(t, "agent", "collect")
	return code, strings.Join(env.Warnings, "\n")
}

// agent list reads records and mailboxes; asked for the activity field, it
// looks at each live agent's pane, and the activity names the detect rule
// behind it: here a blocked status no rule of Pi's profile explains.
func TestAgentListObservesActivityOnlyWhenAsked(t *testing.T) {
	whoFixture(t)
	t.Setenv("WHO_TEST_MODE", "blocked")
	looks := os.Getenv("WHO_TEST_LOOKS")
	if code, out, errout := agentText(t, "agent", "list"); code != 0 {
		t.Fatalf("agent list: %d %s %s", code, out, errout)
	}
	if b, _ := os.ReadFile(looks); len(b) != 0 {
		t.Fatalf("a plain agent list looked at panes:\n%s", b)
	}
	code, env := machine(t, "agent", "list", "--fields", "handle,activity")
	if code != 0 {
		t.Fatalf("agent list --fields handle,activity: %d %s", code, env.Data)
	}
	var data struct {
		Items []struct {
			Handle   string `json:"handle"`
			Activity struct {
				State, Kind, Rule string
			} `json:"activity"`
		} `json:"items"`
	}
	if err := json.Unmarshal(env.Data, &data); err != nil {
		t.Fatal(err)
	}
	for _, it := range data.Items {
		if it.Handle != "pi-mate" {
			continue
		}
		if it.Activity.State != "blocked" || it.Activity.Kind != "permission" || it.Activity.Rule != "unmatched_osc_blocked" {
			t.Errorf("pi-mate activity %+v, want blocked (permission) by unmatched_osc_blocked", it.Activity)
		}
		return
	}
	t.Fatalf("no pi-mate in %s", env.Data)
}

// agent list shows the caller's Rex session only, both tabs of it, and
// with --all its departed agents too; the text table has ROLE and TAB.
func TestAgentListOnlyListsAgentsInCallersSession(t *testing.T) {
	for _, all := range []bool{false, true} {
		t.Run(fmt.Sprintf("all=%v", all), func(t *testing.T) {
			whoFixture(t)
			args := []string{"agent", "list"}
			if all {
				args = append(args, "--all")
			}
			code, out, errout := agentText(t, args...)
			if code != 0 {
				t.Fatalf("agent list failed: %d %s", code, errout)
			}
			got := strings.Fields(out)
			want := []string{"pi-self", "pi-mate", "pi-moved-in", "pi-other", "pi-moved-out"}
			departed := []string{"pi-departed-1", "pi-departed-2"}
			if all {
				want = append(want, departed...)
			}
			for _, handle := range want {
				if !slices.Contains(got, handle) {
					t.Errorf("missing agent of this session %s:\n%s", handle, out)
				}
			}
			for _, handle := range []string{"pi-other-server", "pi-departed-elsewhere"} {
				if slices.Contains(got, handle) {
					t.Errorf("exposed agent outside this session %s:\n%s", handle, out)
				}
			}
			for _, handle := range departed {
				if !all && slices.Contains(got, handle) {
					t.Errorf("departed agent %s appeared without --all:\n%s", handle, out)
				}
			}
			rows := map[string][]string{}
			for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
				f := strings.Fields(line)
				rows[f[0]] = f
			}
			if h := rows["HANDLE"]; len(h) < 4 || h[2] != "ROLE" || h[3] != "TAB" {
				t.Errorf("no ROLE and TAB columns: %v", h)
			}
			if r := rows["pi-mate"]; len(r) < 3 || r[2] != "reviewer" || rows["pi-self"][2] != "-" {
				t.Errorf("roles: pi-mate %v, pi-self %v", r, rows["pi-self"])
			}
			tabs := map[string]string{"pi-self": "Work", "pi-moved-in": "Work", "pi-other": "window:2", "pi-moved-out": "window:2"}
			if all {
				tabs["pi-departed-1"], tabs["pi-departed-2"] = "Work", "window:2"
			}
			for handle, tab := range tabs {
				if r := rows[handle]; len(r) < 4 || r[3] != tab {
					t.Errorf("%s: row %v, want tab %s", handle, r, tab)
				}
			}
		})
	}
}

// Without its session resolved, agent list fails and lists nothing: it
// never falls back to every record.
func TestAgentListCannotFallBackToGlobalDiscovery(t *testing.T) {
	for _, mode := range []string{"outside-rex", "unavailable", "unknown", "list-failed"} {
		t.Run(mode, func(t *testing.T) {
			whoFixture(t)
			t.Setenv("WHO_TEST_MODE", mode)
			if mode == "outside-rex" {
				t.Setenv("REX_BLOCK", "")
			}
			code, env := machine(t, "agent", "list")
			if code == 0 || env.OK || string(env.Data) != "null" {
				t.Fatalf("unresolved session must fail without listing agents: code=%d data=%s", code, env.Data)
			}
		})
	}
}

// snapshot is every file under dir with its contents.
func snapshot(t *testing.T, dir string) map[string]string {
	t.Helper()
	files := map[string]string{}
	err := filepath.WalkDir(dir, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			files[p+"/"] = ""
			return nil
		}
		b, err := os.ReadFile(p)
		files[p] = string(b)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return files
}

// agent list is a pure read (CQS): over a session whose agents a
// collection would park (a process that exited, a closed block) and with
// amq set to fail any waker repair, it changes no byte of the state
// directory, warns of nothing, and still shows the stale agents live;
// `agent collect` is what reconciles them.
func TestAgentListPure(t *testing.T) {
	whoFixture(t)
	gone := exec.Command("/usr/bin/true")
	if err := gone.Run(); err != nil {
		t.Fatal(err)
	}
	whoAgent(t, testAgent{Handle: "pi-mate", BlockID: "block:mate", AgentPID: gone.Process.Pid})
	whoAgent(t, testAgent{Handle: "pi-closed", BlockID: "block:closed"})
	marker := filepath.Join(t.TempDir(), "amq-ran")
	amq := filepath.Join(t.TempDir(), "amq")
	if err := os.WriteFile(amq, []byte("#!/bin/sh\ntouch "+marker+"\nexit 1\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("COREX_AMQ", amq)
	home := os.Getenv("COREX_HOME")
	before := snapshot(t, home)
	for _, args := range [][]string{{"agent", "list"}, {"agent", "list", "--all"}, {"agent", "list", "--fields", "handle,lifecycle,delivery"}} {
		code, env := machine(t, args...)
		if code != 0 || len(env.Warnings) != 0 {
			t.Fatalf("%v: exit %d, warnings %v", args, code, env.Warnings)
		}
	}
	if after := snapshot(t, home); !maps.Equal(before, after) {
		for k := range after {
			if before[k] != after[k] {
				t.Errorf("agent list changed %s", k)
			}
		}
		for k := range before {
			if _, ok := after[k]; !ok {
				t.Errorf("agent list removed %s", k)
			}
		}
	}
	if _, err := os.Stat(marker); err == nil {
		t.Error("agent list ran amq (a waker check or repair)")
	}
	if !whoRecord(t, "pi-mate").Live() || !whoRecord(t, "pi-closed").Live() {
		t.Fatal("agent list parked an agent")
	}
	// The same state is what agent collect reconciles.
	whoWorkingAmq(t)
	if code, warnings := collect(t); code != 0 {
		t.Fatalf("agent collect: exit %d, warnings %q", code, warnings)
	}
	if whoRecord(t, "pi-mate").Live() {
		t.Error("agent collect did not park an agent whose process exited")
	}
}

// agent list's default fields are handle, kind, role, tab, state, and
// unread; --fields takes any core.Agent field, and the page says whether
// it is complete.
func TestAgentListFieldsAndPage(t *testing.T) {
	whoFixture(t)
	code, env := machine(t, "agent", "list", "--all")
	if code != 0 {
		t.Fatalf("exit %d %+v", code, env.Error)
	}
	var page struct {
		Items     []map[string]any `json:"items"`
		Total     int              `json:"total"`
		Truncated bool             `json:"truncated"`
	}
	if err := json.Unmarshal(env.Data, &page); err != nil {
		t.Fatal(err)
	}
	if page.Total != 7 || len(page.Items) != 7 || page.Truncated {
		t.Fatalf("page %d/%d truncated=%v", len(page.Items), page.Total, page.Truncated)
	}
	for _, it := range page.Items {
		keys := slices.Sorted(maps.Keys(it))
		if !slices.Equal(keys, []string{"handle", "kind", "role", "state", "tab", "unread"}) {
			t.Fatalf("default fields %v", keys)
		}
	}
	code, env = machine(t, "agent", "list", "--fields", "handle,role,tab,lifecycle", "--limit", "2")
	if code != 0 {
		t.Fatalf("exit %d %+v", code, env.Error)
	}
	var proj struct {
		Items      []core.Agent `json:"items"`
		Truncated  bool         `json:"truncated"`
		NextCursor string       `json:"next_cursor"`
	}
	if err := json.Unmarshal(env.Data, &proj); err != nil {
		t.Fatal(err)
	}
	if len(proj.Items) != 2 || !proj.Truncated || proj.NextCursor == "" {
		t.Fatalf("page of 2: %+v", proj)
	}
	for _, a := range proj.Items {
		if a.Handle == "pi-mate" && (a.Role != "reviewer" || a.Tab != "Work" || a.Lifecycle.State != core.LifeLive) {
			t.Errorf("pi-mate: %+v", a)
		}
	}
	if code, env := machine(t, "agent", "list", "--cursor", proj.NextCursor, "--all"); code != 2 || env.code() != "invalid_input" {
		t.Errorf("a cursor of another listing: exit %d %s", code, env.code())
	}
	if code, env := machine(t, "agent", "list", "--fields", "nonesuch"); code != 2 || env.code() != "invalid_input" {
		t.Errorf("an unknown field: exit %d %s", code, env.code())
	}
}

// Reconciliation reports what it could not settle in band and never puts
// another session's records in the caller's view.
func TestAgentCollectDoesNotExposeAnotherSession(t *testing.T) {
	whoFixture(t) // amq fails, so an attempt to park is a warning
	whoAgent(t, testAgent{Handle: "pi-away", BlockID: "block:away", SessionID: "session:2", WindowID: "window:9"})
	if code, warnings := collect(t); code != 7 || strings.Contains(warnings, "pi-away") {
		t.Fatalf("another session's broken waker affected collection: code=%d warnings=%q", code, warnings)
	}
}

// Another tab of the session is the caller's to reconcile: its agents are on
// the same task.
func TestAgentCollectReconcilesAnotherTabOfTheSession(t *testing.T) {
	whoFixture(t) // amq fails, so an attempt to park is a warning
	t.Setenv("WHO_TEST_MODE", "other-gone")
	if code, warnings := collect(t); code != 7 || !strings.Contains(warnings, "pi-other") {
		t.Fatalf("another tab's agent was not reconciled: code=%d warnings=%q", code, warnings)
	}
}

func TestAgentCollectParksAClosedBlockOfThisTab(t *testing.T) {
	whoFixture(t)
	s := whoStore()
	if err := putAgent(s, testAgent{
		Handle: "pi-closed", Kind: core.Pi, BlockID: "block:closed",
		Server: "unix:///test.sock", SessionID: "session:1", WindowID: "window:1",
	}); err != nil {
		t.Fatal(err)
	}
	whoWorkingAmq(t)
	if code, warnings := collect(t); code != 0 {
		t.Fatalf("collect: %d %q", code, warnings)
	}
	code, out, errout := agentText(t, "agent", "list", "--all")
	if code != 0 || !slices.Contains(strings.Fields(out), "pi-closed") {
		t.Fatalf("a closed block must remain discoverable as departed: code=%d stdout=%s stderr=%s", code, out, errout)
	}
	p, live, err := placed(s, "pi-closed")
	if err != nil || live || p.BlockID != "block:closed" {
		t.Fatalf("closed block was not collected: %+v live=%v %v", p, live, err)
	}
}

// whoWorkingAmq lets a park succeed, for tests that are not about its failure.
func whoWorkingAmq(t *testing.T) {
	t.Helper()
	bin := filepath.Join(os.Getenv("COREX_HOME"), "amq")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\necho '{\"schema\":2,\"wake\":{\"status\":\"missing\",\"live\":false}}'\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("COREX_AMQ", bin)
}

func whoStore() store.Store {
	return store.Store{P: store.Paths{Home: os.Getenv("COREX_HOME")}}
}

// whoAgent records a live agent on the fixture's server, recorded in
// session:1, window:1 unless the caller changes it.
func whoAgent(t *testing.T, r testAgent) {
	t.Helper()
	r.Kind = core.Pi
	if r.Server == "" {
		r.Server = "unix:///test.sock"
	}
	if r.WindowID == "" {
		r.WindowID = "window:1"
	}
	if r.SessionID == "" {
		r.SessionID = "session:1"
	}
	if err := putAgent(whoStore(), r); err != nil {
		t.Fatal(err)
	}
}

// whoState is where an agent runs or last ran, and whether it runs now.
type whoState struct {
	store.Place
	live bool
}

func (w whoState) Live() bool { return w.live }

func whoRecord(t *testing.T, handle core.Handle) whoState {
	t.Helper()
	if _, ok, err := whoStore().IdentityOf(handle); err != nil || !ok {
		t.Fatalf("no identity for %s: %v", handle, err)
	}
	p, live, err := placed(whoStore(), handle)
	if err != nil {
		t.Fatal(err)
	}
	return whoState{Place: p, live: live}
}

func TestAgentCollectParksAnAgentWhoseProcessExitedInThisSession(t *testing.T) {
	whoFixture(t)
	whoWorkingAmq(t)
	gone := exec.Command("/usr/bin/true")
	if err := gone.Run(); err != nil {
		t.Fatal(err)
	}
	whoAgent(t, testAgent{Handle: "pi-mate", BlockID: "block:mate", AgentPID: gone.Process.Pid})
	if code, warnings := collect(t); code != 0 || warnings != "" {
		t.Fatalf("collect failed: code=%d warnings=%q", code, warnings)
	}
	if whoRecord(t, "pi-mate").Live() {
		t.Fatal("an agent whose process exited was not parked")
	}
	_, out, _ := agentText(t, "agent", "list", "--all")
	if !strings.Contains(out, "departed") {
		t.Fatalf("parked agent is not listed as departed:\n%s", out)
	}
}

func TestAgentCollectLeavesAClosedBlockInAnotherSessionAlone(t *testing.T) {
	whoFixture(t) // amq fails, so an attempt to park shows on stderr
	for _, r := range []testAgent{
		{Handle: "pi-closed", BlockID: "block:closed", SessionID: "session:2", WindowID: "window:9"},
	} {
		whoAgent(t, r)
	}
	if code, warnings := collect(t); code != 7 || strings.Contains(warnings, "pi-closed") {
		t.Fatalf("another session's closed block was collected: code=%d warnings=%q", code, warnings)
	}
	if !whoRecord(t, "pi-closed").Live() {
		t.Fatal("another session's agent was parked")
	}
}

func TestAgentCollectLeavesAClosedBlockOnAnotherServerAlone(t *testing.T) {
	whoFixture(t)
	whoWorkingAmq(t)
	whoAgent(t, testAgent{Handle: "pi-closed", BlockID: "block:closed", Server: "unix:///elsewhere.sock"})
	if code, warnings := collect(t); code != 0 || warnings != "" {
		t.Fatalf("collect failed: code=%d warnings=%q", code, warnings)
	}
	if !whoRecord(t, "pi-closed").Live() {
		t.Fatal("another server's agent was parked")
	}
}

// An agent moved to another tab of the session stays this session's: who
// reconciles it, and records where it is now.
func TestAgentCollectFollowsAnAgentMovedToAnotherTab(t *testing.T) {
	whoFixture(t)
	whoWorkingAmq(t)
	gone := exec.Command("/usr/bin/true")
	if err := gone.Run(); err != nil {
		t.Fatal(err)
	}
	whoAgent(t, testAgent{Handle: "pi-moved-out", BlockID: "block:moved-out", AgentPID: gone.Process.Pid})
	if code, warnings := collect(t); code != 0 || warnings != "" {
		t.Fatalf("collect failed: code=%d warnings=%q", code, warnings)
	}
	r := whoRecord(t, "pi-moved-out")
	if r.Live() {
		t.Error("an agent of this session whose process exited was not parked")
	}
	if r.WindowID != "window:2" || r.SessionID != "session:1" {
		t.Errorf("the record does not follow the move: window %q, session %q", r.WindowID, r.SessionID)
	}
}

// A block absent from this session's layout may have moved to another session,
// where it is alive. Only its absence from Rex proves it gone.
func TestAgentCollectLeavesAnAgentMovedToAnotherSessionAlone(t *testing.T) {
	whoFixture(t)
	whoWorkingAmq(t)
	whoAgent(t, testAgent{Handle: "pi-moved-away", BlockID: "block:elsewhere", AgentPID: os.Getpid()})
	if code, warnings := collect(t); code != 0 || warnings != "" {
		t.Fatalf("collect failed: code=%d warnings=%q", code, warnings)
	}
	_, out, _ := agentText(t, "agent", "list", "--all")
	if !whoRecord(t, "pi-moved-away").Live() {
		t.Fatal("a live agent moved to another session was parked")
	}
	if strings.Contains(out, "pi-moved-away") {
		t.Fatalf("an agent in another session was listed:\n%s", out)
	}
}

func TestAgentCollectReportsAFailedWakerRetire(t *testing.T) {
	whoFixture(t) // amq fails
	whoAgent(t, testAgent{Handle: "pi-closed", BlockID: "block:closed"})
	code, warnings := collect(t)
	if code != 7 {
		t.Fatalf("a failed retire is a partial collection: code=%d warnings=%q", code, warnings)
	}
	if !strings.Contains(warnings, "pi-closed") {
		t.Fatalf("the failure was not reported: warnings=%q", warnings)
	}
	if !whoRecord(t, "pi-closed").Live() {
		t.Fatal("an agent whose waker survived was parked")
	}
}

// A collect that could not settle something answers partial_failure (exit 7)
// in both output modes: the envelope names the failed steps beside its data
// and warnings, and a person reads the same on stderr.
func TestAgentCollectFailureIsAPartialFailure(t *testing.T) {
	for _, c := range []struct{ name, block, steps string }{
		{"in Rex", "block:me", "collect,supervise"},
		{"outside Rex", "", "collect"},
	} {
		t.Run(c.name, func(t *testing.T) {
			whoFixture(t) // amq fails
			if c.block == "" {
				t.Setenv("REX_BLOCK", "")
			}
			whoAgent(t, testAgent{Handle: "pi-closed", BlockID: "block:closed"})
			code, env := machine(t, "agent", "collect")
			var failed []string
			if env.Error != nil {
				for _, f := range env.Error.Details["failed"].([]any) {
					failed = append(failed, f.(string))
				}
			}
			if code != 7 || env.code() != "partial_failure" || !strings.HasPrefix(strings.Join(failed, ",")+",", c.steps) || !strings.Contains(string(env.Data), `"scope":`) || len(env.Warnings) != len(failed) {
				t.Fatalf("collect: exit %d %+v failed %v data %s warnings %q", code, env.Error, failed, env.Data, env.Warnings)
			}
			r := invoke(t, "", "agent", "collect", "--text")
			if r.code != 7 || !strings.Contains(r.stdout, "scope:") || !strings.Contains(r.stderr, "corex: warning: collect: pi-closed") || !strings.Contains(r.stderr, " steps failed: ") {
				t.Fatalf("collect --text: exit %d %q %q", r.code, r.stdout, r.stderr)
			}
		})
	}
}

// A collect that Rex answered nothing settled nothing: each live agent it
// could not see is named, its record stands, and the collect fails as one
// that could not settle a record does, never exit 0 in silence.
func TestAgentCollectNamesTheAgentsRexCouldNotSee(t *testing.T) {
	whoFixture(t)
	whoWorkingAmq(t)
	t.Setenv("REX_BLOCK", "")
	t.Setenv("COREX_REX", "/usr/bin/false")
	code, warnings := collect(t)
	if code != 7 || !strings.Contains(warnings, "pi-self: Rex could not say whether it still runs: ") || !strings.Contains(warnings, "pi-other-server: Rex could not say") {
		t.Fatalf("collect with Rex down: exit %d warnings %q", code, warnings)
	}
	if r := invoke(t, "", "agent", "collect", "--text"); r.code != 7 || !strings.Contains(r.stderr, "pi-self: Rex could not say") || !strings.Contains(r.stderr, " steps failed: ") {
		t.Fatalf("collect --text with Rex down: exit %d %q", r.code, r.stderr)
	}
	if !whoRecord(t, "pi-self").Live() {
		t.Fatal("an agent Rex could not see was parked")
	}
}

func TestAgentCollectReconcilesEveryRecordPastAFailure(t *testing.T) {
	whoFixture(t) // amq fails
	whoAgent(t, testAgent{Handle: "pi-closed-1", BlockID: "block:closed"})
	whoAgent(t, testAgent{Handle: "pi-closed-2", BlockID: "block:closed-2"}) // one live agent per block (store I3)
	_, warnings := collect(t)
	for _, handle := range []string{"pi-closed-1", "pi-closed-2"} {
		if !strings.Contains(warnings, handle) {
			t.Errorf("collection stopped before %s: warnings=%q", handle, warnings)
		}
	}
}

func TestAgentCollectReportsAnUnusableLifecycleLock(t *testing.T) {
	whoFixture(t)
	lock := filepath.Join(os.Getenv("COREX_HOME"), "lifecycle.lock")
	if err := os.WriteFile(lock, nil, 0o400); err != nil {
		t.Fatal(err)
	}
	if code, warnings := collect(t); code != 7 || !strings.Contains(warnings, "lifecycle.lock") {
		t.Fatalf("the failure was not reported: code=%d warnings=%q", code, warnings)
	}
	code, out, errout := agentText(t, "agent", "list")
	got := strings.Fields(out)
	if code != 0 || !slices.Contains(got, "pi-mate") || !slices.Contains(got, "pi-other") || slices.Contains(got, "pi-other-server") {
		t.Fatalf("listing is not this session's: %d %s\n%s", code, errout, out)
	}
}

func TestAgentCollectOutsideRexCleansHistory(t *testing.T) {
	bin, err := amq.ResolveBin()
	if err != nil {
		if os.Getenv("COREX_REAL") == "1" {
			t.Fatalf("COREX_REAL=1 but %v", err)
		}
		t.Skipf("amq not installed: %v", err)
	}
	dir := t.TempDir()
	clearHarnessSessions(t)
	rexBin := filepath.Join(dir, "rex")
	if err := os.WriteFile(rexBin, []byte("#!/bin/sh\necho '{}'\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("COREX_REX", rexBin)
	t.Setenv("COREX_AMQ", bin)
	t.Setenv("COREX_HOME", dir)
	t.Setenv("REX_SERVER", "")
	t.Setenv("REX_SESSION", "")
	t.Setenv("REX_BLOCK", "")

	root := store.Paths{Home: dir}.Root()
	if err := amq.EnsureMailbox(shortly(t), bin, root, "codex-01"); err != nil {
		t.Fatal(err)
	}
	if err := amq.EnsureMailbox(shortly(t), bin, root, "claude-02"); err != nil {
		t.Fatal(err)
	}
	oldTime := time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)
	oldReadID := "2020-01-01T00-00-00.000Z_pid1_cccc0001"
	oldUnreadID := "2020-01-01T00-00-01.000Z_pid1_cccc0002"
	msg := func(id, body string) []byte {
		return []byte("---json\n{\"schema\":1,\"id\":\"" + id + "\",\"from\":\"codex-01\",\"to\":[\"claude-02\"],\"thread\":\"p2p/claude-02__codex-01\",\"subject\":\"s\",\"created\":\"2020-01-01T00:00:00Z\",\"kind\":\"status\"}\n---\n" + body + "\n")
	}
	oldReadPath := filepath.Join(root, "agents", "claude-02", "inbox", "cur", oldReadID+".md")
	oldUnreadPath := filepath.Join(root, "agents", "claude-02", "inbox", "new", oldUnreadID+".md")
	if err := os.WriteFile(oldReadPath, msg(oldReadID, "old read"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(oldUnreadPath, msg(oldUnreadID, "old unread"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{oldReadPath, oldUnreadPath} {
		if err := os.Chtimes(p, oldTime, oldTime); err != nil {
			t.Fatal(err)
		}
	}

	code, env := machine(t, "agent", "collect")
	if code != 0 || len(env.Warnings) != 0 {
		t.Fatalf("agent collect outside Rex: code=%d warnings=%v err=%+v", code, env.Warnings, env.Error)
	}
	var data struct {
		Scope   string             `json:"scope"`
		History amq.HistoryCleanup `json:"history"`
	}
	if err := json.Unmarshal(env.Data, &data); err != nil {
		t.Fatalf("decode collect data: %v (%s)", err, env.Data)
	}
	if data.Scope != "all" || data.History.Removed != 1 {
		t.Fatalf("collect history result: %+v", data)
	}
	if _, err := os.Stat(oldReadPath); !os.IsNotExist(err) {
		t.Fatalf("old read history survived collect: %v", err)
	}
	if _, err := os.Stat(oldUnreadPath); err != nil {
		t.Fatalf("old unread mail was removed by collect: %v", err)
	}
	if code, env := machine(t, "schema", "agent", "collect"); code != 0 {
		t.Fatalf("schema agent collect: code=%d err=%+v", code, env.Error)
	} else {
		var meta struct {
			Tier string `json:"tier"`
		}
		if err := json.Unmarshal(env.Data, &meta); err != nil || meta.Tier != "destructive" {
			t.Fatalf("agent collect schema tier = %q (err=%v), want destructive", meta.Tier, err)
		}
	}
}

// agent collect inside Rex resolves the target session directly from REX_BLOCK
// without calling caller(c), so a stale, duplicate, or unadopted harness
// session lease never deadlocks the command invoked to reap it; outside Rex
// (REX_BLOCK unset), it still runs scope "all" even when a harness session env
// var is present.
func TestAgentCollectDecoupledFromCallerSessionLease(t *testing.T) {
	t.Run("inside Rex with stale lease on caller conversation reaps without deadlocking", func(t *testing.T) {
		whoFixture(t)
		whoWorkingAmq(t)
		gone := exec.Command("/usr/bin/true")
		if err := gone.Run(); err != nil {
			t.Fatal(err)
		}
		if err := putAgent(whoStore(), testAgent{
			Handle: "agy-stale", Kind: core.Agy, Role: core.PersonalRole, Server: "unix:///test.sock", WindowID: "window:1", BlockID: "block:closed",
			SessionID: "session:1", AgentPID: gone.Process.Pid, AgentSessionID: "conv-stale",
		}); err != nil {
			t.Fatal(err)
		}
		t.Setenv("ANTIGRAVITY_CONVERSATION_ID", "conv-stale")

		// Control: caller-based command (agent env) fails with stale_lease.
		envCode, envRes := machine(t, "agent", "env")
		if envCode != 3 || envRes.Error == nil || envRes.Error.Code != "no_identity" || envRes.Error.Details["reason"] != "stale_lease" || envRes.Error.Details["lease_session"] != "session:1" || envRes.Error.NextAction != nil {
			t.Fatalf("control agent env = code %d err %+v, want exit 3 no_identity stale_lease with lease_session=session:1 and nil next_action", envCode, envRes.Error)
		}
		if strings.Contains(envRes.Error.Message, "is live as") {
			t.Fatalf("control agent env falsely claims live: %q", envRes.Error.Message)
		}

		// Control: Operator-gated command (epic list) fails closed with stale_lease (not "is live as").
		opCode, opRes := machine(t, "epic", "list")
		if opCode != 6 || opRes.Error == nil || opRes.Error.Code != "guard_denied" || opRes.Error.Details["reason"] != "operator_only" || opRes.Error.Details["stale_lease"] != true || opRes.Error.Details["lease_session"] != "session:1" || opRes.Error.NextAction != nil {
			t.Fatalf("control epic list = code %d err %+v, want exit 6 guard_denied operator_only stale_lease with lease_session=session:1 and nil next_action", opCode, opRes.Error)
		}
		if strings.Contains(opRes.Error.Message, "is live as") {
			t.Fatalf("control epic list falsely claims live: %q", opRes.Error.Message)
		}

		// agent collect resolves session:1 from REX_BLOCK and reaps agy-stale.
		code, env := machine(t, "agent", "collect")
		if code != 0 || len(env.Warnings) != 0 {
			t.Fatalf("agent collect under stale lease: code=%d warnings=%v err=%+v", code, env.Warnings, env.Error)
		}
		var data struct {
			Scope     string `json:"scope"`
			SessionID string `json:"session_id"`
		}
		if err := json.Unmarshal(env.Data, &data); err != nil || data.Scope != "session" || data.SessionID != "session:1" {
			t.Fatalf("collect data = %s (err=%v), want scope=session session_id=session:1", env.Data, err)
		}
		if whoRecord(t, "agy-stale").Live() {
			t.Fatal("agent collect did not reap the stale lease")
		}
	})

	t.Run("inside Rex with live duplicate session lease collects session without touching live incumbent", func(t *testing.T) {
		whoFixture(t)
		whoWorkingAmq(t)
		inc := exec.Command("/bin/sleep", "30")
		if err := inc.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = inc.Process.Kill(); _ = inc.Wait() })
		gone := exec.Command("/usr/bin/true")
		if err := gone.Run(); err != nil {
			t.Fatal(err)
		}
		whoAgent(t, testAgent{
			Handle: "pi-other", WindowID: "window:2", BlockID: "block:other",
			SessionID: "session:1", AgentPID: inc.Process.Pid, AgentSessionID: "conv-live-dup",
		})
		whoAgent(t, testAgent{
			Handle: "pi-dead", BlockID: "block:closed",
			SessionID: "session:1", AgentPID: gone.Process.Pid,
		})
		t.Setenv("PI_SESSION_ID", "conv-live-dup")

		// Control: caller-based command (agent env) refuses live duplicate.
		envCode, envRes := machine(t, "agent", "env")
		if envCode != 3 || envRes.Error == nil || !strings.Contains(envRes.Error.Message, "is live as pi-other") {
			t.Fatalf("control agent env = code %d err %+v, want live duplicate refusal", envCode, envRes.Error)
		}

		code, env := machine(t, "agent", "collect")
		if code != 0 || len(env.Warnings) != 0 {
			t.Fatalf("agent collect under live duplicate: code=%d warnings=%v err=%+v", code, env.Warnings, env.Error)
		}
		if whoRecord(t, "pi-dead").Live() {
			t.Fatal("agent collect did not reap dead peer pi-dead")
		}
		if !whoRecord(t, "pi-other").Live() {
			t.Fatal("agent collect wrongly parked live incumbent pi-other")
		}
	})

	t.Run("inside Rex with unadopted harness conversation still resolves session via REX_BLOCK", func(t *testing.T) {
		whoFixture(t)
		whoWorkingAmq(t)
		t.Setenv("ANTIGRAVITY_CONVERSATION_ID", "conv-unadopted")

		code, env := machine(t, "agent", "collect", "--dry-run")
		if code != 0 {
			t.Fatalf("agent collect --dry-run with unadopted session: code=%d err=%+v", code, env.Error)
		}
		var data struct {
			DryRun    bool   `json:"dry_run"`
			Scope     string `json:"scope"`
			SessionID string `json:"session_id"`
		}
		if err := json.Unmarshal(env.Data, &data); err != nil || !data.DryRun || data.Scope != "session" || data.SessionID != "session:1" {
			t.Fatalf("dry-run data = %s (err=%v)", env.Data, err)
		}
	})

	t.Run("outside Rex with harness session env var still runs scope all", func(t *testing.T) {
		whoFixture(t)
		t.Setenv("REX_BLOCK", "")
		t.Setenv("ANTIGRAVITY_CONVERSATION_ID", "conv-outside-rex")

		code, env := machine(t, "agent", "collect", "--dry-run")
		if code != 0 {
			t.Fatalf("agent collect --dry-run outside Rex: code=%d err=%+v", code, env.Error)
		}
		var data struct {
			DryRun bool   `json:"dry_run"`
			Scope  string `json:"scope"`
		}
		if err := json.Unmarshal(env.Data, &data); err != nil || !data.DryRun || data.Scope != "all" {
			t.Fatalf("outside Rex dry-run data = %s (err=%v), want scope=all", env.Data, err)
		}
	})

	t.Run("closed REX_BLOCK fails instead of escalating to scope all", func(t *testing.T) {
		whoFixture(t)
		t.Setenv("REX_BLOCK", "block:closed")

		code, env := machine(t, "agent", "collect", "--dry-run")
		if code != 4 || env.Error == nil || env.Error.Code != "not_found" {
			t.Fatalf("closed REX_BLOCK collect = code %d err %+v, want exit 4 not_found", code, env.Error)
		}
	})

	t.Run("stale lease in another Rex session does not advertise bare agent collect as next_action", func(t *testing.T) {
		whoFixture(t)
		whoWorkingAmq(t)
		gone := exec.Command("/usr/bin/true")
		if err := gone.Run(); err != nil {
			t.Fatal(err)
		}
		if err := putAgent(whoStore(), testAgent{
			Handle: "agy-elsewhere", Kind: core.Agy, Role: core.PersonalRole, Server: "unix:///test.sock", WindowID: "window:9", BlockID: "block:closed",
			SessionID: "session:2", AgentPID: gone.Process.Pid, AgentSessionID: "conv-other-session",
		}); err != nil {
			t.Fatal(err)
		}
		t.Setenv("ANTIGRAVITY_CONVERSATION_ID", "conv-other-session")

		envCode, envRes := machine(t, "agent", "env")
		if envCode != 3 || envRes.Error == nil || envRes.Error.Code != "no_identity" || envRes.Error.Details["reason"] != "stale_lease" || envRes.Error.Details["lease_session"] != "session:2" || envRes.Error.NextAction != nil {
			t.Fatalf("cross-session agent env = code %d err %+v, want exit 3 no_identity stale_lease with lease_session=session:2 and nil next_action", envCode, envRes.Error)
		}
		if !strings.Contains(envRes.Error.Message, "session:2") || !strings.Contains(envRes.Error.Hint, "recorded Rex session") {
			t.Fatalf("cross-session agent env message/hint missing session scoping guidance: msg=%q hint=%q", envRes.Error.Message, envRes.Error.Hint)
		}

		opCode, opRes := machine(t, "epic", "list")
		if opCode != 6 || opRes.Error == nil || opRes.Error.Code != "guard_denied" || opRes.Error.Details["reason"] != "operator_only" || opRes.Error.Details["stale_lease"] != true || opRes.Error.Details["lease_session"] != "session:2" || opRes.Error.NextAction != nil {
			t.Fatalf("cross-session epic list = code %d err %+v, want exit 6 guard_denied stale_lease with lease_session=session:2 and nil next_action", opCode, opRes.Error)
		}
		if !strings.Contains(opRes.Error.Message, "session:2") || !strings.Contains(opRes.Error.Hint, "recorded Rex session") {
			t.Fatalf("cross-session epic list message/hint missing session scoping guidance: msg=%q hint=%q", opRes.Error.Message, opRes.Error.Hint)
		}

		// Bare agent collect inside session:1 stays scoped to session:1 and leaves session:2 untouched.
		code, env := machine(t, "agent", "collect")
		if code != 0 || len(env.Warnings) != 0 {
			t.Fatalf("agent collect in session:1 = code %d warnings=%v err=%+v", code, env.Warnings, env.Error)
		}
		if !whoRecord(t, "agy-elsewhere").Live() {
			t.Fatal("session:1 agent collect wrongly reaped a lease belonging to session:2")
		}
	})

	t.Run("inside Rex session collect does not rewrite a colliding block ID on another Rex server", func(t *testing.T) {
		whoFixture(t)
		whoWorkingAmq(t)
		// Seed a live agent on another Rex server sharing BlockID "block:mate"
		// with test.sock's session:1 layout, placed in a distinct session/window.
		whoAgent(t, testAgent{
			Handle: "pi-other-server", BlockID: "block:mate", Server: "unix:///elsewhere.sock",
			SessionID: "session:2", WindowID: "window:9", AgentPID: os.Getpid(),
		})
		beforeID, ok, err := whoStore().IdentityOf("pi-other-server")
		if err != nil || !ok {
			t.Fatalf("seed identity: ok=%v err=%v", ok, err)
		}
		t.Setenv("ANTIGRAVITY_CONVERSATION_ID", "conv-unadopted")

		code, env := machine(t, "agent", "collect")
		if code != 0 || len(env.Warnings) != 0 {
			t.Fatalf("agent collect = code %d warnings=%v err=%+v", code, env.Warnings, env.Error)
		}
		got := whoRecord(t, "pi-other-server")
		if !got.Live() || got.Server != "unix:///elsewhere.sock" || got.SessionID != "session:2" || got.WindowID != "window:9" {
			t.Fatalf("other server's colliding block was rewritten by test.sock collect: %+v", got)
		}
		afterID, ok, err := whoStore().IdentityOf("pi-other-server")
		if err != nil || !ok {
			t.Fatalf("after identity: ok=%v err=%v", ok, err)
		}
		if !afterID.Fence.Equal(beforeID.Fence) {
			t.Fatalf("other server's fence changed from %+v to %+v", beforeID.Fence, afterID.Fence)
		}
	})

	t.Run("inside Rex session collect does not deliver departure notes to same session ID on another Rex server", func(t *testing.T) {
		whoFixture(t)
		whoWorkingAmq(t)
		// whoFixture seeds pi-mate on unix:///test.sock and pi-other-server on
		// unix:///elsewhere.sock, both in session:1.
		gone := exec.Command("/usr/bin/true")
		if err := gone.Run(); err != nil {
			t.Fatal(err)
		}
		whoAgent(t, testAgent{
			Handle: "pi-dead", BlockID: "block:closed", Server: "unix:///test.sock",
			SessionID: "session:1", AgentPID: gone.Process.Pid,
		})
		t.Setenv("ANTIGRAVITY_CONVERSATION_ID", "conv-unadopted")

		code, env := machine(t, "agent", "collect")
		if code != 0 || len(env.Warnings) != 0 {
			t.Fatalf("agent collect = code %d warnings=%v err=%+v", code, env.Warnings, env.Error)
		}
		if whoRecord(t, "pi-dead").Live() {
			t.Fatal("agent collect did not park dead local peer pi-dead")
		}
		localNotes, err := whoStore().TakeWindowNotes("pi-mate")
		if err != nil {
			t.Fatal(err)
		}
		if !slices.ContainsFunc(localNotes, func(n string) bool { return strings.Contains(n, "pi-dead") }) {
			t.Fatalf("local session mate pi-mate did not receive departure note: %v", localNotes)
		}
		remoteNotes, err := whoStore().TakeWindowNotes("pi-other-server")
		if err != nil {
			t.Fatal(err)
		}
		if len(remoteNotes) != 0 {
			t.Fatalf("other server's agent pi-other-server wrongly received departure notes: %v", remoteNotes)
		}
	})
}

// agent env reports the Rex session the caller's block is in now, in its data
// and in the shell exports: the inherited REX_SESSION goes stale when the
// operator moves the pane's window to another session (rex window move --to
// keeps the block), so it is never where the adapter reads placement.
func TestAgentEnvSessionIsTheBlocks(t *testing.T) {
	whoFixture(t) // REX_SESSION=session:stale; block:self is in session:1
	code, env := machine(t, "agent", "env")
	if code != 0 {
		t.Fatalf("agent env: exit %d %+v", code, env.Error)
	}
	var data map[string]any
	if err := json.Unmarshal(env.Data, &data); err != nil {
		t.Fatal(err)
	}
	if data["REX_SESSION"] != "session:1" {
		t.Errorf("agent env reports REX_SESSION %v, want the block's session:1", data["REX_SESSION"])
	}
	r := invoke(t, "", "agent", "env", "--sh")
	if r.code != 0 || !strings.Contains(r.stdout, "REX_SESSION='session:1'") || strings.Contains(r.stdout, "session:stale") {
		t.Errorf("agent env --sh: exit %d, stdout %q", r.code, r.stdout)
	}
}

// agent env reports the caller's lane, as me's hooks read it (`lane` in the
// JSON, ME_LANE=delegated in --sh only for the delegated lane): a personal
// agent's lane is personal whatever marker it inherited, since the
// environment never claims personal; an Epic member's is delegated by its
// record though its harness dropped the marker; an agent of no role is
// delegated only when the command's own environment carries ME_LANE.
func TestAgentEnvReportsTheLane(t *testing.T) {
	whoFixture(t)
	s := store.Store{P: store.Paths{Home: os.Getenv("COREX_HOME")}}
	for _, c := range []struct {
		label     string
		role      string
		delegated bool
		lane      string // ME_LANE in the command's environment
		want      string
	}{
		{"a personal agent that inherited ME_LANE", core.PersonalRole, false, "delegated", "personal"},
		{"a personal agent", core.PersonalRole, false, "", "personal"},
		{"an Epic member whose marker was removed", "implementer", true, "", "delegated"},
		{"a reviewer recorded outside any Epic", "reviewer", false, "", "delegated"},
		{"an agent of no role", "", false, "", "personal"},
		{"an agent of no role with ME_LANE", "", false, "delegated", "delegated"},
		{"an agent of no role with a misspelled ME_LANE", "", false, "1", "delegated"},
		{"an agent of no role recorded delegated", "", true, "", "delegated"},
	} {
		if err := putAgent(s, testAgent{Handle: "pi-self", Kind: core.Pi, Role: c.role, Delegated: c.delegated, AgentPID: os.Getpid(),
			BlockID: "block:self", SessionID: "session:1", WindowID: "window:1", Server: "unix:///test.sock"}); err != nil {
			t.Fatal(err)
		}
		t.Setenv("ME_LANE", c.lane)
		code, env := machine(t, "agent", "env")
		var data map[string]any
		if code != 0 || json.Unmarshal(env.Data, &data) != nil {
			t.Fatalf("%s: agent env: exit %d %+v", c.label, code, env.Error)
		}
		if data["lane"] != c.want || data["role"] != c.role {
			t.Errorf("%s: lane %v role %v, want lane %s", c.label, data["lane"], data["role"], c.want)
		}
		for k := range data {
			if strings.Contains(k, "UNATTENDED") {
				t.Errorf("%s: agent env reports %s", c.label, k)
			}
		}
		r := invoke(t, "", "agent", "env", "--sh")
		exported := strings.Contains(r.stdout, " ME_LANE=delegated\n")
		if r.code != 0 || exported != (c.want == "delegated") || strings.Count(r.stdout, "ME_LANE") > 1 {
			t.Errorf("%s: agent env --sh: exit %d, stdout %q", c.label, r.code, r.stdout)
		}
	}
}
