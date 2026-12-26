package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/loaful/corex/internal/amq"
	"github.com/loaful/corex/internal/app"
	"github.com/loaful/corex/internal/cli"
	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/fault"
	"github.com/loaful/corex/internal/install"
	"github.com/loaful/corex/internal/out"
	"github.com/loaful/corex/internal/store"
)

// specExits is §3.4's table, copied from the spec by hand, and the codes
// added to it since (partial_failure, OWL-119): the oracle the
// published map is held to, never derived from fault's own table.
var specExits = map[string]int{
	"internal": 1, "rex_unavailable": 1, "amq_unavailable": 1, "timeout": 1, "resource_locked": 1,
	"usage": 2, "invalid_input": 2, "confirmation_required": 2,
	"permission_denied": 3, "untrusted_folder": 3, "unapproved_hooks": 3, "no_identity": 3,
	"not_found": 4,
	"conflict":  5, "busy": 5, "cap_reached": 5, "failed_precondition": 5,
	"guard_denied":  6,
	"partial_start": 7, "not_adopted": 7, "seat_failed": 7, "partial_failure": 7,
	"interrupted": 130, "terminated": 143,
}

// The exit and error map is closed and published: `schema errors` lists
// exactly §3.4's codes with their exit statuses, every app error is mapped
// into it, and real invocations exit with the status their code names.
func TestExitCodeMap(t *testing.T) {
	isolate(t)
	stubTools(t)
	code, env := machine(t, "schema", "errors")
	if code != 0 {
		t.Fatalf("schema errors: exit %d", code)
	}
	var published struct{ Errors []fault.Info }
	if err := json.Unmarshal(env.Data, &published); err != nil {
		t.Fatal(err)
	}
	got := map[string]int{}
	for _, i := range published.Errors {
		got[string(i.Code)] = i.Exit
		if i.Description == "" {
			t.Errorf("%s has no description", i.Code)
		}
	}
	if !mapsEqual(got, specExits) {
		t.Errorf("published map\n %v\nwant §3.4's\n %v", got, specExits)
	}
	for c, exit := range specExits {
		if fault.ExitCode(fault.Code(c)) != exit || !fault.Known(fault.Code(c)) {
			t.Errorf("%s exits %d, want %d", c, fault.ExitCode(fault.Code(c)), exit)
		}
	}
	if fault.Known("refused") || fault.ExitCode("refused") != 1 {
		t.Error("a code outside the set is known, or does not fall back to internal")
	}
	s := "session:01a1eac4-f222-7d79-9291-9a8a86d39ec3"
	// One real invocation per class reachable without Rex or amq.
	for _, c := range []want{
		{[]string{"version"}, 0, ""},
		{[]string{"agent", "list", "--help"}, 0, ""},
		{[]string{"hub", "list"}, 0, ""},
		{[]string{"nonesuch"}, 2, "usage"},
		{[]string{"agent", "retire", "../x"}, 2, "invalid_input"},
		{[]string{"mail", "dlq", "purge"}, 2, "confirmation_required"},
		{[]string{"skill", "show", "nonesuch"}, 4, "not_found"},
		{[]string{"agent", "retire", "codex-01"}, 5, "failed_precondition"},
	} {
		if c.args[len(c.args)-1] == "--help" {
			if r := invoke(t, "", c.args...); r.code != 0 {
				t.Errorf("%q: exit %d", c.args, r.code)
			}
			continue
		}
		check(t, []want{c})
	}
	t.Setenv("COREX_REX", filepath.Join(t.TempDir(), "no-rex"))
	check(t, []want{{[]string{"agent", "list", "--session", s}, 1, "rex_unavailable"}})
	t.Setenv("ME_LANE", "delegated")
	check(t, []want{{[]string{"trust", "grant", t.TempDir()}, 6, "guard_denied"}})
}

func mapsEqual(a, b map[string]int) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if w, ok := b[k]; !ok || w != v {
			return false
		}
	}
	return true
}

// hostile are values every id refuses: traversal, smuggled query and
// fragment, double encoding, a control character, a bidi override, a
// zero-width space, and whitespace.
var hostile = []string{"../../etc/passwd", "res_123?fields=secret", "res_123#frag", "res_123%2f..", "res_123\x07", "\u202eevil", "zero\u200bwidth", "two words"}

// hostileText are values no single line of text takes: control and format
// characters, which op ids and subjects refuse while keeping punctuation.
var hostileText = []string{"res_123\x07", "\u202eevil", "zero\u200bwidth", "a\nb", "a\x1b[31mb", "a\u2066b", "a\ufeffb"}

// sample is a valid value of each kind, so an invocation fails only on
// the one value a case makes hostile.
func sample(t *testing.T, v cli.Value) string {
	switch v.Kind {
	case cli.KindHandle, cli.KindTarget, cli.KindHandles:
		return "claude-02"
	case cli.KindRole:
		return "reviewer"
	case cli.KindCrew:
		return "pair"
	case cli.KindTopic:
		return "guide"
	case cli.KindSessionID:
		return "session:01a1eac4-f222-7d79-9291-9a8a86d39ec3"
	case cli.KindBlockID:
		return "block:01a1eac4-f234-7985-8bef-2ea92c753265"
	case cli.KindMessageID, cli.KindEventID, cli.KindMessageIDs:
		return "m-1"
	case cli.KindThreadID:
		return "p2p/a__b"
	case cli.KindOpID, cli.KindSingleLine, cli.KindBody:
		return "x"
	case cli.KindAmendID:
		return "am-1"
	case cli.KindSHA256:
		return strings.Repeat("0a", 32)
	case cli.KindDir, cli.KindOutDir, cli.KindPath:
		return t.TempDir()
	case cli.KindFile, cli.KindFileOrDash:
		return sampleFile(t)
	case cli.KindArtifact:
		return "a.md=@" + sampleFile(t)
	case cli.KindRef:
		return "inbox:1"
	case cli.KindDuration:
		return "5s"
	case cli.KindInt:
		return "1"
	case cli.KindEnum:
		return v.Enum[0]
	case cli.KindFields:
		return "handle"
	case cli.KindJSON:
		return `{"plan_complete":false,"slices":[]}`
	case cli.KindCommand:
		return "errors"
	}
	t.Fatalf("no sample for kind %s", v.Kind)
	return ""
}

func sampleFile(t *testing.T) string {
	p := filepath.Join(t.TempDir(), "f.md")
	if err := os.WriteFile(p, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

// idKinds are the kinds whose values name things (ids, names, refs): each
// refuses every hostile value.
var idKinds = map[cli.Kind]bool{cli.KindHandle: true, cli.KindTarget: true, cli.KindHandles: true, cli.KindRole: true, cli.KindCrew: true,
	cli.KindTopic: true, cli.KindSessionID: true, cli.KindBlockID: true, cli.KindMessageID: true, cli.KindEventID: true,
	cli.KindMessageIDs: true, cli.KindThreadID: true, cli.KindRef: true, cli.KindCursor: true}

// textKinds refuse the control and format characters of hostileText.
var textKinds = map[cli.Kind]bool{cli.KindOpID: true, cli.KindSingleLine: true}

// invocation is the words of cmd with every required value valid, and
// value at the given arg or flag.
func invocation(t *testing.T, cmd *cli.Command, argName, flagName, value string) []string {
	words := slices.Clone(cmd.Path)
	for _, a := range cmd.Args {
		switch {
		case a.Name == argName:
			words = append(words, value)
		case a.Required:
			words = append(words, sample(t, a.Value))
		}
	}
	for _, f := range cmd.Flags {
		switch {
		case f.Name == flagName:
			words = append(words, "--"+f.Name+"="+value)
		case f.Required:
			words = append(words, "--"+f.Name+"="+sample(t, f.Value))
		}
	}
	return words
}

// Every value is checked against its kind in the registry before anything
// else: a hostile id, name, or line of text is exit 2 with no caller
// lookup, no Rex or amq call, no @file read, and no directory created, so
// the whole set runs outside Rex with the state directory absent.
func TestPreIOValidation(t *testing.T) {
	isolate(t)
	marker := filepath.Join(t.TempDir(), "touched")
	stub := filepath.Join(t.TempDir(), "stub")
	if err := os.WriteFile(stub, []byte("#!/bin/sh\ntouch "+marker+"\nexit 1\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("COREX_REX", stub)
	t.Setenv("COREX_AMQ", stub)
	state := filepath.Join(t.TempDir(), "state-never-made")
	t.Setenv("COREX_HOME", state)
	// An agent shell would be refused by the human guard instead: run as
	// the human so validation is what answers.
	cases := 0
	for _, cmd := range registry().Commands {
		type slot struct {
			arg, flag string
			kind      cli.Kind
		}
		var slots []slot
		for _, a := range cmd.Args {
			slots = append(slots, slot{arg: a.Name, kind: a.Kind})
		}
		for _, f := range cmd.Flags {
			slots = append(slots, slot{flag: f.Name, kind: f.Kind})
		}
		for _, s := range slots {
			var values []string
			switch {
			case idKinds[s.kind]:
				values = append(slices.Clone(hostile), hostileText...)
			case textKinds[s.kind]:
				values = hostileText
			case s.kind == cli.KindBody:
				values = []string{"a\x1b[31mb", "a\u202eb", "a\x07b"}
			case s.kind == cli.KindJSON:
				values = []string{"not-json", "[1,2]", `{"unknown":1}`, "@/nonexistent/progress.json", "a\x07b"}
			case s.kind == cli.KindDir || s.kind == cli.KindFile:
				values = []string{"/nonexistent/x", "a\x07b"}
			default:
				continue
			}
			for _, v := range values {
				args := invocation(t, cmd, s.arg, s.flag, v)
				code, env := machine(t, args...)
				cases++
				if code != 2 || (env.code() != "invalid_input" && env.code() != "usage") {
					t.Errorf("%q: exit %d %q, want 2 invalid_input", args, code, env.code())
				}
			}
		}
	}
	if cases < 300 {
		t.Fatalf("only %d cases: the registry walk is not reaching the commands", cases)
	}
	if _, err := os.Stat(marker); err == nil {
		t.Error("a rejected invocation ran rex or amq")
	}
	if _, err := os.Stat(state); err == nil {
		t.Errorf("a rejected invocation created the state directory %s", state)
	}
	// -y and --yes are unknown flags everywhere: they never authorize.
	for _, cmd := range registry().Commands {
		for _, y := range []string{"-y", "--yes"} {
			args := append(invocation(t, cmd, "", "", ""), y)
			if code, env := machine(t, args...); code != 2 || env.code() != "usage" {
				t.Errorf("%q: exit %d %q, want 2 usage", args, code, env.code())
			}
		}
	}
}

// The human guard refuses (exit 6, guard_denied) every human-only command
// from an agent's harness session, an delegated run, a pane holding a live
// agent, or a process descending from one, before it asks Rex anything and
// whether or not it is a dry run. ME_LANE=delegated does not stop the Epic's
// own coordination (mail send, agent summon).
func TestHumanGate(t *testing.T) {
	isolate(t)
	marker := filepath.Join(t.TempDir(), "touched")
	stub := filepath.Join(t.TempDir(), "stub")
	if err := os.WriteFile(stub, []byte("#!/bin/sh\ntouch "+marker+"\nexit 1\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("COREX_REX", stub)
	t.Setenv("COREX_AMQ", stub)
	var gated []*cli.Command
	for _, cmd := range registry().Commands {
		if cmd.Guard == cli.GuardHuman {
			gated = append(gated, cmd)
		}
	}
	names := func() []string {
		var n []string
		for _, c := range gated {
			n = append(n, c.Name())
		}
		return n
	}()
	for _, want := range []string{"trust grant", "trust revoke", "trust root add", "trust root remove", "hub add", "hub remove", "install setup", "install remove", "stream panel", "logs show", "logs export"} {
		if !slices.Contains(names, want) {
			t.Errorf("%s is not guarded (guarded: %v)", want, names)
		}
	}
	try := func(label string, wantReason string) {
		t.Helper()
		for _, cmd := range gated {
			for _, dry := range []bool{false, true} {
				if dry && !cmd.DryRun {
					continue
				}
				args := invocation(t, cmd, "", "", "")
				if dry {
					args = append(args, "--dry-run")
				}
				code, env := machine(t, args...)
				reason, _ := map[string]any{}, ""
				if env.Error != nil {
					reason["r"] = env.Error.Details["reason"]
				}
				if code != 6 || env.code() != "guard_denied" || reason["r"] != wantReason {
					t.Errorf("%s: %q: exit %d %q reason %v, want 6 guard_denied %s", label, args, code, env.code(), reason["r"], wantReason)
				}
			}
		}
		if _, err := os.Stat(marker); err == nil {
			t.Errorf("%s: a refused command asked Rex or amq", label)
		}
	}
	for _, v := range []string{"CLAUDE_CODE_SESSION_ID", "CODEX_THREAD_ID", "PI_SESSION_ID", "ANTIGRAVITY_CONVERSATION_ID"} {
		t.Setenv(v, "an-agent-session")
		try(v, "human_only")
		t.Setenv(v, "")
	}
	t.Setenv("ME_LANE", "1")
	try("a misspelled ME_LANE=1", "delegated")
	t.Setenv("ME_LANE", "delegated")
	try("ME_LANE=delegated", "delegated")
	// Epic coordination runs in the delegated lane: these reach their caller lookup
	// (no Rex pane here) instead of the guard.
	check(t, []want{
		{[]string{"mail", "send", "--to", "claude-02", "--subject", "s", "--body", "b"}, 5, "failed_precondition"},
		{[]string{"agent", "summon", "reviewer", "--subject", "s", "--body", "b", "--asked", "review it"}, 5, "failed_precondition"},
	})
	t.Setenv("ME_LANE", "")
	if _, err := os.Stat(marker); err == nil {
		t.Error("a refused command asked Rex or amq")
	}
	// A pane that holds a live agent, and a process descending from one,
	// are agents however the environment was trimmed.
	home := os.Getenv("COREX_HOME")
	s := store.Store{P: store.Paths{Home: home}}
	if err := putAgent(s, testAgent{Handle: "claude-07", Kind: core.Claude, Role: core.PersonalRole, Server: "unix:///t.sock", BlockID: "block:pane",
		SessionID: "session:1", WindowID: "window:1", AgentPID: 999999}); err != nil {
		t.Fatal(err)
	}
	t.Setenv("REX_BLOCK", "block:pane")
	try("a live agent's pane", "human_only")
	t.Setenv("REX_BLOCK", "")
	if err := putAgent(s, testAgent{Handle: "codex-08", Kind: core.Codex, Role: "implementer", Server: "unix:///t.sock", BlockID: "block:above",
		SessionID: "session:1", WindowID: "window:1", AgentPID: os.Getppid()}); err != nil {
		t.Fatal(err)
	}
	try("under a live agent", "human_only")
}

// operatorFamily reports whether cmd is one of the Operator's commands: a
// write (GuardOperator) or a read (the Reader guards).
func operatorFamily(cmd *cli.Command) bool { return cmd.Guard == cli.GuardOperator || readsOnly(cmd) }

// readsOnly reports whether a Reader guard keeps cmd.
func readsOnly(cmd *cli.Command) bool {
	return cmd.Guard == cli.GuardReader || cmd.Guard == cli.GuardReaderOrSelf || cmd.Guard == cli.GuardReaderOrMember
}

// The Operator guard admits only an Epic's Operator (the user, a personal
// agent, a top-level attended standalone agent) to the Epic lifecycle and
// cockpit commands, inside Rex and out alike: everyone else is refused with
// exit 6 guard_denied before any Rex or amq call, dry run or not. An
// unadopted harness session outside Rex (a Desktop app's agent) is the
// user's; an agent of an Epic is refused from its own pane even after the
// Epic's narrator crashed, since its session's records still say Epic.
func TestOperatorGuard(t *testing.T) {
	isolate(t)
	marker := filepath.Join(t.TempDir(), "touched")
	stub := filepath.Join(t.TempDir(), "stub")
	if err := os.WriteFile(stub, []byte("#!/bin/sh\ntouch "+marker+"\nexit 1\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("COREX_REX", stub)
	t.Setenv("COREX_AMQ", stub)
	var gated []*cli.Command
	for _, cmd := range registry().Commands {
		if operatorFamily(cmd) {
			gated = append(gated, cmd)
		}
	}
	var names []string
	for _, c := range gated {
		names = append(names, c.Name())
	}
	slices.Sort(names)
	if want := []string{"consult close", "consult list", "consult open", "epic amend", "epic amend approve", "epic amend drop", "epic amend list", "epic amend show", "epic artifacts", "epic close", "epic diff", "epic grant", "epic list", "epic materialize", "epic open", "epic revive", "epic show", "hub inbox", "hub reply", "hub send"}; !slices.Equal(names, want) {
		t.Fatalf("Operator commands %v, want %v", names, want)
	}
	run := func(cmd *cli.Command, dry bool) (int, envelope) {
		t.Helper()
		args := invocation(t, cmd, "", "", "")
		if dry {
			args = append(args, "--dry-run")
		}
		return machine(t, args...)
	}
	refused := func(label, wantReason string, spare func(*cli.Command) bool) {
		t.Helper()
		for _, cmd := range gated {
			if spare != nil && spare(cmd) {
				continue
			}
			for _, dry := range []bool{false, true} {
				if dry && !cmd.DryRun {
					continue
				}
				code, env := run(cmd, dry)
				var reason any
				if env.Error != nil {
					reason = env.Error.Details["reason"]
				}
				if code != 6 || env.code() != "guard_denied" || reason != wantReason {
					t.Errorf("%s: %s (dry %v): exit %d %q reason %v, want 6 guard_denied %s", label, cmd.Name(), dry, code, env.code(), reason, wantReason)
				}
			}
		}
		if _, err := os.Stat(marker); err == nil {
			t.Fatalf("%s: a refused command asked Rex or amq", label)
		}
	}
	admitted := func(label string, only func(*cli.Command) bool) {
		t.Helper()
		for _, cmd := range gated {
			if only != nil && !only(cmd) {
				continue
			}
			if code, env := run(cmd, false); code == 6 || env.code() == "guard_denied" {
				t.Errorf("%s: %s refused by the guard: %+v", label, cmd.Name(), env.Error)
			}
		}
		os.Remove(marker)
	}
	for _, v := range []string{"delegated", "1"} {
		t.Setenv("ME_LANE", v)
		// The reads admit the user's background job, which this test is or
		// is not by who runs it: TestBackgroundJob and app's reader tests
		// say for whom.
		refused("ME_LANE="+v, "delegated", readsOnly)
		t.Setenv("ME_LANE", "")
	}
	// Past the gate, an approval still refuses a harness corex has no record
	// of, which the shell running this test may be under: TestApproverGuard.
	notApprove := func(c *cli.Command) bool { return c.Name() != "epic amend approve" }
	// A Desktop app's agent outside Rex: a harness session no hook adopted.
	for _, v := range []string{"CLAUDE_CODE_SESSION_ID", "CODEX_THREAD_ID", "PI_SESSION_ID", "ANTIGRAVITY_CONVERSATION_ID"} {
		t.Setenv(v, "a-desktop-session")
		admitted(v+" outside Rex", notApprove)
		t.Setenv(v, "")
	}
	admitted("the user's shell", notApprove)

	home := os.Getenv("COREX_HOME")
	s := store.Store{P: store.Paths{Home: home}}
	epic := "session:epic"
	if err := s.PutSessionPolicy(store.SessionPolicy{Kind: store.PolicyEpic, SessionID: epic, Server: "unix:///t.sock", LeadRole: "implementer", LeadHandle: "claude-02"}); err != nil {
		t.Fatal(err)
	}
	if err := s.PutEpicLifecycle(store.EpicLifecycle{SessionID: epic, Server: "unix:///t.sock", State: store.EpicOpened}); err != nil {
		t.Fatal(err)
	}
	for _, a := range []testAgent{
		{Handle: "claude-02", Kind: core.Claude, Role: "implementer", BlockID: "block:lead"},
		{Handle: "claude-03", Kind: core.Claude, Role: "reviewer", BlockID: "block:reviewer"},
		{Handle: "codex-04", Kind: core.Codex, Role: "implementer", BlockID: "block:worker"},
		{Handle: "codex-05", Kind: core.Codex, BlockID: "block:norole"},
		{Handle: "claude-06", Kind: core.Claude, Role: core.PersonalRole, BlockID: "block:personal", SessionID: "session:hub", AgentSessionID: "s-personal"},
	} {
		a.Server, a.WindowID, a.AgentPID = "unix:///t.sock", "window:1", 999999
		if a.SessionID == "" {
			a.SessionID = epic
		}
		if err := putAgent(s, a); err != nil {
			t.Fatal(err)
		}
	}
	// Any live agent of the Epic reads its grant (epic grant); only its lead
	// reads its view (epic show).
	member := func(c *cli.Command) bool { return c.Guard == cli.GuardReaderOrMember }
	inPane := func(block string) { t.Helper(); runInPane(t, s, block) }
	self := func(c *cli.Command) bool { return c.Guard == cli.GuardReaderOrSelf || member(c) }
	inPane("block:worker")
	refused("an Epic worker's pane", "operator_only", member)
	admitted("an Epic worker reading its own Epic's grant", member)
	// The reviewer of this Epic crashed: its record is gone from the live
	// ones, and the session's records still make its no-role agent an Epic's.
	if _, err := s.ReleaseLease("claude-03", 1, store.Departure{Reason: store.DepartSessionEnd, At: time.Now()}); err != nil {
		t.Fatal(err)
	}
	inPane("block:norole")
	refused("a no-role agent of an Epic whose reviewer crashed", "operator_only", member)
	admitted("a no-role agent of an Epic reading its own Epic's grant", member)
	inPane("block:worker")
	t.Setenv("CLAUDE_CODE_SESSION_ID", "nested-claude-p")
	refused("an unadopted session nested in a worker's pane", "operator_only", nil)
	t.Setenv("CLAUDE_CODE_SESSION_ID", "")
	inPane("block:lead")
	refused("the Epic's lead, outside its own session's reads", "operator_only", self)
	admitted("the Epic's lead reading its own session", self)
	inPane("block:personal")
	admitted("a personal agent's pane", nil)
	inPane("")
	// A harness session no hook adopted, nested under the personal agent
	// whose own session the environment also names.
	t.Setenv("CLAUDE_CODE_SESSION_ID", "s-personal")
	t.Setenv("CODEX_THREAD_ID", "nested-codex")
	refused("an unadopted session nested under the personal agent", "operator_only", nil)
	t.Setenv("CLAUDE_CODE_SESSION_ID", "")
	t.Setenv("CODEX_THREAD_ID", "")
	if err := putAgent(s, testAgent{Handle: "codex-08", Kind: core.Codex, Role: "implementer", Server: "unix:///t.sock", BlockID: "block:above",
		SessionID: epic, WindowID: "window:1", AgentPID: os.Getppid()}); err != nil {
		t.Fatal(err)
	}
	refused("under a live agent", "operator_only", nil)
	// The background job's marker buys an agent nothing.
	t.Setenv("ME_LANE", "delegated")
	refused("under a live agent, ME_LANE=delegated", "operator_only", nil)
	inPane("block:worker")
	refused("an Epic worker's pane, ME_LANE=delegated", "operator_only", member)
	t.Setenv("CLAUDE_CODE_SESSION_ID", "nested-claude-p")
	refused("an unadopted session in a worker's pane, ME_LANE=delegated", "operator_only", nil)
}

// An approval (epic amend approve) refuses, before it asks Rex or amq
// anything and dry run or not, a delegated run no record stands behind (any
// non-empty ME_LANE, a misspelled one included), a harness session corex has
// no record of, an Epic's agents, a personal agent recorded delegated, an
// unadopted harness session in a personal agent's pane, and a process under a
// live agent; --via changes none of that. The Operator gate refuses all of
// them but the unrecorded harness session, which the approval itself does. A
// live personal agent's pane passes, an inherited ME_LANE notwithstanding,
// and so does a top-level agent of no role; the retired markers
// (AGY_UNATTENDED, OWL_DISPATCH_RUN, OWL_DISPATCH_RUN_ID) are read by no rule.
func TestApproverGuard(t *testing.T) {
	isolate(t)
	marker := filepath.Join(t.TempDir(), "touched")
	stub := filepath.Join(t.TempDir(), "stub")
	if err := os.WriteFile(stub, []byte("#!/bin/sh\ntouch "+marker+"\nexit 1\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("COREX_REX", stub)
	t.Setenv("COREX_AMQ", stub)
	sha := strings.Repeat("0a", 32)
	runs := [][]string{
		{"epic", "amend", "approve", "am-1", "--expected-sha256", sha, "--asked", "yes"},
		{"epic", "amend", "approve", "am-1", "--expected-sha256", sha, "--asked", "yes", "--dry-run"},
		{"epic", "amend", "approve", "am-1", "--expected-sha256", sha, "--via", "her-weixin"},
	}
	refused := func(label, wantReason string) {
		t.Helper()
		for _, args := range runs {
			code, env := machine(t, args...)
			var reason any
			if env.Error != nil {
				reason = env.Error.Details["reason"]
			}
			if code != 6 || env.code() != "guard_denied" || reason != wantReason {
				t.Errorf("%s: %v: exit %d %q reason %v, want 6 guard_denied %s", label, args, code, env.code(), reason, wantReason)
			}
		}
		if _, err := os.Stat(marker); err == nil {
			t.Fatalf("%s: a refused approval asked Rex or amq", label)
		}
	}
	admitted := func(label string) {
		t.Helper()
		for _, args := range runs[:2] {
			if code, env := machine(t, args...); code == 6 || env.code() == "guard_denied" {
				t.Errorf("%s: %v refused by the guard: %+v", label, args, env.Error)
			}
		}
		os.Remove(marker)
	}
	for _, v := range []string{"delegated", "1"} {
		t.Setenv("ME_LANE", v)
		refused("an unrecorded caller with ME_LANE="+v, "delegated")
		t.Setenv("ME_LANE", "")
	}
	for _, v := range []string{"CLAUDE_CODE_SESSION_ID", "CODEX_THREAD_ID", "PI_SESSION_ID", "ANTIGRAVITY_CONVERSATION_ID"} {
		t.Setenv(v, "a-desktop-session")
		refused(v+" outside Rex", "operator_only")
		t.Setenv(v, "")
	}
	home := os.Getenv("COREX_HOME")
	s := store.Store{P: store.Paths{Home: home}}
	epic := "session:epic"
	if err := s.PutSessionPolicy(store.SessionPolicy{Kind: store.PolicyEpic, SessionID: epic, Server: "unix:///t.sock", LeadRole: "implementer", LeadHandle: "claude-02"}); err != nil {
		t.Fatal(err)
	}
	if err := s.PutEpicLifecycle(store.EpicLifecycle{SessionID: epic, Server: "unix:///t.sock", State: store.EpicOpened}); err != nil {
		t.Fatal(err)
	}
	for _, a := range []testAgent{
		{Handle: "claude-02", Kind: core.Claude, Role: "implementer", BlockID: "block:lead"},
		{Handle: "codex-04", Kind: core.Codex, Role: "reviewer", BlockID: "block:member"},
		{Handle: "codex-05", Kind: core.Codex, BlockID: "block:solo", SessionID: "session:solo"},
		{Handle: "claude-06", Kind: core.Claude, Role: core.PersonalRole, BlockID: "block:personal", SessionID: "session:hub"},
		{Handle: "claude-07", Kind: core.Claude, Role: core.PersonalRole, BlockID: "block:personal-delegated", SessionID: "session:hub", Delegated: true},
	} {
		a.Server, a.WindowID, a.AgentPID = "unix:///t.sock", "window:1", 999999
		if a.SessionID == "" {
			a.SessionID = epic
		}
		if err := putAgent(s, a); err != nil {
			t.Fatal(err)
		}
	}
	runInPane(t, s, "block:lead")
	refused("the Epic's lead", "operator_only")
	runInPane(t, s, "block:member")
	refused("an Epic member", "operator_only")
	runInPane(t, s, "block:solo")
	admitted("a top-level agent of no role")
	runInPane(t, s, "block:personal-delegated")
	refused("a personal agent recorded delegated", "delegated")
	runInPane(t, s, "block:personal")
	t.Setenv("CLAUDE_CODE_SESSION_ID", "nested-unadopted")
	refused("an unadopted harness session in a personal agent's pane", "operator_only")
	t.Setenv("CLAUDE_CODE_SESSION_ID", "")
	admitted("a personal agent's pane")
	t.Setenv("ME_LANE", "delegated")
	admitted("a personal agent's pane that inherited ME_LANE=delegated")
	t.Setenv("ME_LANE", "")
	for _, kv := range [][2]string{{"AGY_UNATTENDED", "1"}, {"OWL_DISPATCH_RUN", "run.1"}, {"OWL_DISPATCH_RUN_ID", "r-1"}} {
		t.Setenv(kv[0], kv[1])
		admitted("a personal agent's pane with the retired " + kv[0])
		t.Setenv(kv[0], "")
	}
	runInPane(t, s, "")
	if err := putAgent(s, testAgent{Handle: "codex-08", Kind: core.Codex, Role: "implementer", Server: "unix:///t.sock", BlockID: "block:above",
		SessionID: epic, WindowID: "window:1", AgentPID: os.Getppid()}); err != nil {
		t.Fatal(err)
	}
	refused("under a live agent", "operator_only")
}

// inject is amq wake's injector: exactly three positional arguments after
// the verb (the third amq's payload), its progress on stderr as one
// AMQ_INJECT_PROGRESS line, nothing on stdout, and exit 0 or 1; the
// waker the adapter registers passes exactly that argv. There is no
// five-argument form.
func TestInjectArgvUnchanged(t *testing.T) {
	isolate(t)
	stubTools(t)
	w := amq.Waker{InjectVia: "/state/bin/inject", Handle: "codex-01", Root: "/state/amq-root"}
	if tgt := w.Target(); tgt.InjectVia != "/state/bin/inject" || !slices.Equal(tgt.InjectArgs, []string{"inject", "codex-01", "/state/amq-root"}) || tgt.RetryUntil != "injected" {
		t.Fatalf("waker target %+v", tgt)
	}
	progress := regexp.MustCompile(`^AMQ_INJECT_PROGRESS=[a-z_]+\n`)
	root := filepath.Join(os.Getenv("COREX_HOME"), "amq-root")
	for _, c := range []struct {
		args []string
		want string // the progress line
	}{
		{[]string{"inject"}, "AMQ_INJECT_PROGRESS=failed\n"},
		{[]string{"inject", "codex-01", root}, "AMQ_INJECT_PROGRESS=failed\n"},
		{[]string{"inject", "codex-01", root, "payload", "block:x", "unix:///s"}, "AMQ_INJECT_PROGRESS=failed\n"},
		{[]string{"inject", "Bad Handle", root, "payload"}, "AMQ_INJECT_PROGRESS=failed\n"},
		{[]string{"inject", "codex-01", root, "payload"}, ""},
	} {
		r := invoke(t, "", c.args...)
		if r.stdout != "" || (r.code != 0 && r.code != 1) || !progress.MatchString(r.stderr) || c.want != "" && !strings.HasPrefix(r.stderr, c.want) {
			t.Errorf("%q: exit %d, stdout %q, stderr %q", c.args, r.code, r.stdout, r.stderr)
		}
	}
	// The wrong argc answers with v1's exact bytes.
	if r := invoke(t, "", "inject", "a", "b"); r.code != 1 || r.stdout != "" || r.stderr != "AMQ_INJECT_PROGRESS=failed\ncorex: inject: want <handle> <root> <payload>\n" {
		t.Errorf("wrong argc: %d %q", r.code, r.stderr)
	}
}

// Every legacy top-level verb is gone: each is a usage error naming no
// alias, and the root help lists nouns only.
func TestLegacyVerbsAreUsage(t *testing.T) {
	isolate(t)
	stubTools(t)
	for _, v := range []string{"who", "env", "title", "join", "crews", "summon", "await", "retire", "collect", "send", "reply", "read", "drain",
		"thread", "trace", "dlq", "list", "link", "unlink", "view", "hand-back", "notify-personal", "events", "panel", "setup", "status", "remove"} {
		check(t, []want{{[]string{v}, 2, "usage"}})
	}
	r := invoke(t, "", "--help", "--text")
	if r.code != 0 {
		t.Fatalf("--help: exit %d", r.code)
	}
	for _, noun := range []string{"agent", "mail", "epic", "hub", "crew", "trust", "stream", "logs", "install", "skill", "schema", "version"} {
		if !strings.Contains(r.stdout, "\n  "+noun+" ") {
			t.Errorf("root help lacks %s:\n%s", noun, r.stdout)
		}
	}
	if strings.Contains(r.stdout, "\n  who ") || strings.Contains(r.stdout, "\n  hook ") || strings.Contains(r.stdout, "\n  inject ") || strings.Contains(r.stdout, "__internal") {
		t.Errorf("root help lists a legacy or internal command:\n%s", r.stdout)
	}
	code, env := machine(t, "schema")
	var sch struct{ Commands []struct{ Name string } }
	if err := json.Unmarshal(env.Data, &sch); code != 0 || err != nil {
		t.Fatal(err)
	}
	for _, c := range sch.Commands {
		if strings.HasPrefix(c.Name, "hook") || strings.HasPrefix(c.Name, "inject") || strings.HasPrefix(c.Name, "__internal") {
			t.Errorf("schema lists the internal callback %s", c.Name)
		}
	}
}

// A panic in a command answers as a failure in the caller's mode: in
// machine mode one internal envelope (exit 1) and nothing on stderr, with a
// redacted crash dump (0600) under <state>/logs.
func TestPanicAnswersInternal(t *testing.T) {
	isolate(t)
	var o, e bytes.Buffer
	c := &cli.Ctx{Getenv: os.Getenv, Out: out.Printer{Streams: out.Streams{Stdout: &o, Stderr: &e}, Mode: out.Machine, Verb: "agent list"}}
	code := protect(c, func() int { panic(errors.New("boom token=s3cret")) })
	if code != 1 || e.Len() != 0 {
		t.Fatalf("exit %d, stderr %q", code, e.String())
	}
	env := decode(t, nil, result{code: code, stdout: o.String()})
	if env.code() != "internal" || env.Meta.Verb != "agent list" {
		t.Fatalf("envelope %+v", env)
	}
	if m := env.Error.Message; strings.Contains(m, "s3cret") || !strings.Contains(m, "token=<redacted>") {
		t.Errorf("the crash message is not redacted: %q", m)
	}
	dump, _ := env.Error.Details["crash_dump"].(string)
	b, err := os.ReadFile(dump)
	if err != nil {
		t.Fatalf("crash dump %q: %v", dump, err)
	}
	if st, _ := os.Stat(dump); st.Mode().Perm() != 0o600 {
		t.Errorf("crash dump mode %v", st.Mode().Perm())
	}
	if strings.Contains(string(b), "s3cret") || !strings.Contains(string(b), "token=<redacted>") {
		t.Errorf("crash dump is not redacted:\n%s", b)
	}
}

// Machine mode is one envelope line on stdout and nothing on stderr for
// usage errors too; --text puts the data on stdout and the diagnostics on
// stderr; meta carries the trace id from the environment.
func TestOutputModes(t *testing.T) {
	isolate(t)
	t.Setenv("AGENT_TRACE_ID", "trace-a")
	_, env := machine(t, "nonesuch", "--json")
	if env.Meta.TraceID != "trace-a" {
		t.Errorf("trace id %q", env.Meta.TraceID)
	}
	t.Setenv("COREX_TRACE_ID", "trace-b")
	if _, env := machine(t, "version"); env.Meta.TraceID != "trace-b" {
		t.Errorf("COREX_TRACE_ID does not win: %q", env.Meta.TraceID)
	}
	r := invoke(t, "", "nonesuch", "--text")
	if r.code != 2 || r.stdout != "" || !strings.HasPrefix(r.stderr, "corex: unknown command") || strings.Contains(r.stderr, "\x1b") {
		t.Errorf("--text failure: %d %q %q", r.code, r.stdout, r.stderr)
	}
	if r := invoke(t, "", "version", "--json", "--text"); r.code != 2 {
		t.Errorf("--json --text: exit %d", r.code)
	}
	r = invoke(t, "", "skill", "show", "session", "--text")
	if r.code != 0 || !strings.HasPrefix(r.stdout, "#") {
		t.Errorf("skill show --text is not raw markdown: %q", r.stdout[:min(80, len(r.stdout))])
	}
}

// hub inbox reads a Hub's inbox from the records alone: with Rex and amq
// both failing (and marking any call), the user outside Rex reads it,
// pages it, and narrows it, and nothing asks Rex or amq.
func TestHubInboxReadsWithRexDown(t *testing.T) {
	home := isolate(t)
	marker := filepath.Join(t.TempDir(), "touched")
	stub := filepath.Join(t.TempDir(), "stub")
	if err := os.WriteFile(stub, []byte("#!/bin/sh\ntouch "+marker+"\nexit 1\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("COREX_REX", stub)
	t.Setenv("COREX_AMQ", stub)
	hub, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	s := store.Store{P: store.Paths{Home: filepath.Join(home, "state")}}
	key := core.NewHubKey("unix:///t.sock", hub)
	if err := s.PutLink(core.Link{Hub: key, Epic: core.SessionKey{Server: "unix:///t.sock", SessionID: "session:01a1eac4-f222-7d79-9291-9a8a86d39ec3"}}); err != nil {
		t.Fatal(err)
	}
	for i, kind := range []string{store.InboxHandBack, store.InboxAttention} {
		if _, _, err := s.AppendHubInbox(context.Background(), hub, store.HubInboxEntry{Epic: "session:01a1eac4-f222-7d79-9291-9a8a86d39ec3", HubKey: key, Kind: kind, By: "agy-01", DedupeKey: fmt.Sprint("k", i)}, time.Now()); err != nil {
			t.Fatal(err)
		}
	}
	code, env := machine(t, "hub", "inbox", "--hub", hub)
	var page struct {
		Hub   string `json:"hub"`
		Items []struct {
			Seq  int64  `json:"seq"`
			Kind string `json:"kind"`
		} `json:"items"`
		NextSince int64 `json:"next_since"`
	}
	if code != 0 || json.Unmarshal(env.Data, &page) != nil || page.Hub != hub || len(page.Items) != 2 || page.NextSince != 2 {
		t.Fatalf("hub inbox: exit %d %s %+v", code, env.Data, env.Error)
	}
	if code, env := machine(t, "hub", "inbox", "--hub", hub, "--since", "1", "--kind", "attention"); code != 0 || !strings.Contains(string(env.Data), `"seq":2`) || strings.Contains(string(env.Data), `"seq":1,`) {
		t.Errorf("--since 1 --kind attention: exit %d %s", code, env.Data)
	}
	// Rows of the kinds an adapter with narrators kept stay readable, but
	// --kind no longer names them.
	if _, _, err := s.AppendHubInbox(context.Background(), hub, store.HubInboxEntry{Epic: "session:01a1eac4-f222-7d79-9291-9a8a86d39ec3", HubKey: key, Kind: store.InboxHandBack, By: "agy-01", DedupeKey: "k-old"}, time.Now()); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(s.P.HubInboxPath(hub))
	if err != nil {
		t.Fatal(err)
	}
	lines := bytes.Split(bytes.TrimSpace(b), []byte("\n"))
	var row map[string]any
	if err := json.Unmarshal(lines[len(lines)-1], &row); err != nil {
		t.Fatal(err)
	}
	row["kind"] = "narrator"
	if lines[len(lines)-1], err = json.Marshal(row); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(s.P.HubInboxPath(hub), append(bytes.Join(lines, []byte("\n")), '\n'), 0o600); err != nil {
		t.Fatal(err)
	}
	var all struct {
		Items []struct{ Kind string } `json:"items"`
	}
	if code, env := machine(t, "hub", "inbox", "--hub", hub); code != 0 || json.Unmarshal(env.Data, &all) != nil || len(all.Items) != 3 || all.Items[2].Kind != "narrator" {
		t.Errorf("an old narrator row: exit %d %s", code, env.Data)
	}
	check(t, []want{
		{[]string{"hub", "inbox", "--hub", hub, "--kind", "narrator"}, 2, "invalid_input"},
		{[]string{"hub", "inbox", "--hub", hub, "--kind", "reply"}, 2, "invalid_input"},
		{[]string{"hub", "inbox", "--hub", hub, "--epic", "session:01a1eac4-f222-7d79-9291-9a8a86d39ec4"}, 3, "permission_denied"},
		{[]string{"hub", "inbox", "--hub", hub, "--kind", "gossip"}, 2, "invalid_input"},
	})
	if _, err := os.Stat(marker); err == nil {
		t.Error("hub inbox asked Rex or amq")
	}
}

// Every `hub inbox` page names its store in data.store_id, an empty one too,
// so a consumer whose --since is of a store since replaced can tell: that read
// is an ok page with no items and its own --since back, as ever.
func TestHubInboxPageNamesItsStore(t *testing.T) {
	home := isolate(t)
	stub := filepath.Join(t.TempDir(), "stub") // a runner has neither installed
	if err := os.WriteFile(stub, []byte("#!/bin/sh\nexit 1\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("COREX_REX", stub)
	t.Setenv("COREX_AMQ", stub)
	hub, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	s := store.Store{P: store.Paths{Home: filepath.Join(home, "state")}}
	add := func(n int) {
		t.Helper()
		for i := range n {
			if _, _, err := s.AppendHubInbox(context.Background(), hub, store.HubInboxEntry{Epic: "session:e", Kind: store.InboxAttention, By: "agy-01", DedupeKey: fmt.Sprint("k", i)}, time.Now()); err != nil {
				t.Fatal(err)
			}
		}
	}
	type page struct {
		StoreID   string            `json:"store_id"`
		Items     []json.RawMessage `json:"items"`
		NextSince int64             `json:"next_since"`
	}
	read := func(since string) page {
		t.Helper()
		code, env := machine(t, "hub", "inbox", "--hub", hub, "--since", since)
		var p page
		if code != 0 || json.Unmarshal(env.Data, &p) != nil || p.StoreID == "" {
			t.Fatalf("--since %s: exit %d %s %+v", since, code, env.Data, env.Error)
		}
		return p
	}
	never := read("0") // no inbox yet
	add(3)
	old := read("0")
	if len(old.Items) != 3 || old.NextSince != 3 || old.StoreID != never.StoreID || read("3").StoreID != old.StoreID {
		t.Fatalf("one store, several ids: %+v, empty %+v", old, never)
	}
	if err := os.RemoveAll(s.P.Home); err != nil {
		t.Fatal(err)
	}
	add(1)
	stale := read("3")
	if len(stale.Items) != 0 || stale.NextSince != 3 || stale.StoreID == old.StoreID {
		t.Errorf("the old cursor on the replaced store: %+v, old store %s", stale, old.StoreID)
	}
	if r := invoke(t, "", "hub", "inbox", "--hub", hub, "--text"); r.code != 0 || !strings.Contains(r.stdout, stale.StoreID) {
		t.Errorf("--text hides the store: exit %d %s", r.code, r.stdout)
	}
}

func assertNoJSONOrHTMLEscape(t *testing.T, label, s string) {
	t.Helper()
	for _, bad := range []string{`\u003c`, `\u003e`, `\u0026`} {
		if strings.Contains(s, bad) {
			t.Errorf("%s emitted HTML escape %s:\n%s", label, bad, s)
		}
	}
	trimmed := strings.TrimSpace(s)
	if strings.HasPrefix(trimmed, "{") || strings.HasPrefix(trimmed, "[") {
		t.Errorf("%s emitted raw JSON:\n%s", label, s)
	}
}

func TestHumanTextRenderingFormatters(t *testing.T) {
	pkgDir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	home := isolate(t)
	stubTools(t)
	asTheUser(t)

	// 1. schema errors --text: aligned table with literal <state> and <dir>.
	r := invoke(t, "", "schema", "errors", "--text")
	if r.code != 0 || r.stderr != "" {
		t.Fatalf("schema errors --text: exit %d stderr=%q", r.code, r.stderr)
	}
	assertNoJSONOrHTMLEscape(t, "schema errors --text", r.stdout)
	for _, want := range []string{"CODE", "EXIT", "RETRYABLE", "DESCRIPTION", "<state>/logs", "<dir>"} {
		if !strings.Contains(r.stdout, want) {
			t.Errorf("schema errors --text missing %q:\n%s", want, r.stdout)
		}
	}

	// 2. schema --text and schema <command> --text.
	r = invoke(t, "", "schema", "--text")
	if r.code != 0 || r.stderr != "" {
		t.Fatalf("schema --text: exit %d stderr=%q", r.code, r.stderr)
	}
	assertNoJSONOrHTMLEscape(t, "schema --text", r.stdout)
	for _, want := range []string{"envelope:", "groups:", "commands:", "errors:", "<state>/logs"} {
		if !strings.Contains(r.stdout, want) {
			t.Errorf("schema --text missing %q:\n%s", want, r.stdout)
		}
	}

	r = invoke(t, "", "schema", "agent", "list", "--text")
	if r.code != 0 || r.stderr != "" {
		t.Fatalf("schema agent list --text: exit %d stderr=%q", r.code, r.stderr)
	}
	assertNoJSONOrHTMLEscape(t, "schema agent list --text", r.stdout)
	for _, want := range []string{"name:", "agent list", "flags:", "NAME", "KIND"} {
		if !strings.Contains(r.stdout, want) {
			t.Errorf("schema agent list --text missing %q:\n%s", want, r.stdout)
		}
	}

	// 3. hub list / add / remove --text.
	r = invoke(t, "", "hub", "list", "--text")
	if r.code != 0 || !strings.Contains(r.stdout, "No items.") || !strings.Contains(r.stdout, "config:") {
		t.Fatalf("empty hub list --text: exit %d stdout=%q stderr=%q", r.code, r.stdout, r.stderr)
	}
	assertNoJSONOrHTMLEscape(t, "empty hub list --text", r.stdout)

	hubDir := filepath.Join(home, "my-hub")
	if err := os.MkdirAll(hubDir, 0o700); err != nil {
		t.Fatal(err)
	}
	r = invoke(t, "", "hub", "add", hubDir, "--dry-run", "--text")
	if r.code != 0 || !strings.Contains(r.stdout, "Would add Hub directory") {
		t.Fatalf("hub add --dry-run --text: exit %d stdout=%q stderr=%q", r.code, r.stdout, r.stderr)
	}
	assertNoJSONOrHTMLEscape(t, "hub add --dry-run --text", r.stdout)

	r = invoke(t, "", "hub", "add", hubDir, "--text")
	if r.code != 0 || !strings.Contains(r.stdout, "Added Hub directory") {
		t.Fatalf("hub add --text: exit %d stdout=%q stderr=%q", r.code, r.stdout, r.stderr)
	}
	assertNoJSONOrHTMLEscape(t, "hub add --text", r.stdout)

	r = invoke(t, "", "hub", "list", "--text")
	if r.code != 0 || !strings.Contains(r.stdout, "PATH") || !strings.Contains(r.stdout, "SOURCE") || !strings.Contains(r.stdout, hubDir) || !strings.Contains(r.stdout, "config:") {
		t.Fatalf("hub list --text: exit %d stdout=%q stderr=%q", r.code, r.stdout, r.stderr)
	}
	assertNoJSONOrHTMLEscape(t, "hub list --text", r.stdout)

	r = invoke(t, "", "hub", "remove", hubDir, "--text")
	if r.code != 0 || !strings.Contains(r.stdout, "Removed Hub directory") {
		t.Fatalf("hub remove --text: exit %d stdout=%q stderr=%q", r.code, r.stdout, r.stderr)
	}
	assertNoJSONOrHTMLEscape(t, "hub remove --text", r.stdout)

	// 4. trust root list / add / remove and trust grant --dry-run --text.
	r = invoke(t, "", "trust", "root", "list", "--text")
	if r.code != 0 || !strings.Contains(r.stdout, "No items.") {
		t.Fatalf("empty trust root list --text: exit %d stdout=%q stderr=%q", r.code, r.stdout, r.stderr)
	}
	assertNoJSONOrHTMLEscape(t, "empty trust root list --text", r.stdout)

	projDir := filepath.Join(home, "projects")
	if err := os.MkdirAll(projDir, 0o700); err != nil {
		t.Fatal(err)
	}
	r = invoke(t, "", "trust", "root", "add", projDir, "--dry-run", "--text")
	if r.code != 0 || !strings.Contains(r.stdout, "PATH") || !strings.Contains(r.stdout, projDir) {
		t.Fatalf("trust root add --dry-run --text: exit %d stdout=%q stderr=%q", r.code, r.stdout, r.stderr)
	}
	assertNoJSONOrHTMLEscape(t, "trust root add --dry-run --text", r.stdout)

	r = invoke(t, "", "trust", "root", "add", projDir, "--text")
	if r.code != 0 || !strings.Contains(r.stdout, "PATH") || !strings.Contains(r.stdout, projDir) {
		t.Fatalf("trust root add --text: exit %d stdout=%q stderr=%q", r.code, r.stdout, r.stderr)
	}
	assertNoJSONOrHTMLEscape(t, "trust root add --text", r.stdout)

	r = invoke(t, "", "trust", "root", "list", "--text")
	if r.code != 0 || !strings.Contains(r.stdout, "PATH") || !strings.Contains(r.stdout, projDir) {
		t.Fatalf("trust root list --text: exit %d stdout=%q stderr=%q", r.code, r.stdout, r.stderr)
	}
	assertNoJSONOrHTMLEscape(t, "trust root list --text", r.stdout)

	r = invoke(t, "", "trust", "root", "remove", projDir, "--text")
	if r.code != 0 || !strings.Contains(r.stdout, "No items.") {
		t.Fatalf("trust root remove --text: exit %d stdout=%q stderr=%q", r.code, r.stdout, r.stderr)
	}
	assertNoJSONOrHTMLEscape(t, "trust root remove --text", r.stdout)

	r = invoke(t, "", "trust", "grant", projDir, "--dry-run", "--text")
	if r.code != 0 || !strings.Contains(r.stdout, "STATUS") || !strings.Contains(r.stdout, "would_grant") || !strings.Contains(r.stdout, projDir) {
		t.Fatalf("trust grant --dry-run --text: exit %d stdout=%q stderr=%q", r.code, r.stdout, r.stderr)
	}
	assertNoJSONOrHTMLEscape(t, "trust grant --dry-run --text", r.stdout)

	// 5. install status --text with no installed harnesses prints a clear empty-state line.
	bin := filepath.Join(t.TempDir(), "corex")
	buildCmd := exec.Command("go", "build", "-o", bin, ".")
	buildCmd.Dir = pkgDir
	if outb, err := buildCmd.CombinedOutput(); err != nil {
		t.Fatalf("build corex: %v\n%s", err, outb)
	}
	emptyHome := filepath.Join(t.TempDir(), "empty-home")
	if err := os.MkdirAll(emptyHome, 0o700); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(bin, "install", "status", "--text")
	cmd.Env = []string{
		"HOME=" + emptyHome,
		"PATH=/usr/bin:/bin",
		"COREX_HOME=" + filepath.Join(emptyHome, "state"),
		"XDG_CONFIG_HOME=" + filepath.Join(emptyHome, ".config"),
		"XDG_STATE_HOME=" + filepath.Join(emptyHome, ".local", "state"),
		"CLAUDE_CONFIG_DIR=" + filepath.Join(emptyHome, "no-claude"),
		"CODEX_HOME=" + filepath.Join(emptyHome, "no-codex"),
		"PI_CODING_AGENT_DIR=" + filepath.Join(emptyHome, "no-pi"),
	}
	var instOut, instErr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &instOut, &instErr
	if err := cmd.Run(); err != nil {
		t.Fatalf("empty install status --text: %v stdout=%q stderr=%q", err, instOut.String(), instErr.String())
	}
	if strings.TrimSpace(instOut.String()) == "" || !strings.Contains(instOut.String(), "No supported harnesses detected.") {
		t.Fatalf("empty install status --text: stdout=%q stderr=%q", instOut.String(), instErr.String())
	}
	assertNoJSONOrHTMLEscape(t, "empty install status --text", instOut.String())
	for _, verb := range []string{"setup", "remove"} {
		var buf bytes.Buffer
		if err := (installResult{verb: verb}).text(&buf); err != nil {
			t.Fatalf("empty install %s text: %v", verb, err)
		}
		if !strings.Contains(buf.String(), "No supported harnesses detected.") {
			t.Errorf("empty install %s text = %q, want empty-state line", verb, buf.String())
		}
	}

	// 6. mail dlq read formatter and mail drain empty-state formatter.
	var dlqBuf bytes.Buffer
	err = dlqMessageText(map[string]any{
		"id":          "dlq-1",
		"reason":      "bad <header> & \x1b[31mred",
		"from":        "codex-01",
		"body":        "hello <world>",
		"truncated":   true,
		"total_bytes": 128,
		"full_path":   "/tmp/blob.txt",
	})(&dlqBuf)
	if err != nil {
		t.Fatal(err)
	}
	dlqOut := dlqBuf.String()
	assertNoJSONOrHTMLEscape(t, "dlqMessageText", dlqOut)
	for _, want := range []string{"id: dlq-1", "reason: bad <header> & \\u001b[31mred", "hello <world>", "[truncated: 128 bytes"} {
		if !strings.Contains(dlqOut, want) {
			t.Errorf("dlqMessageText missing %q:\n%s", want, dlqOut)
		}
	}

	var drainBuf bytes.Buffer
	if err := drainedText(mailbox{}, nil, true)(&drainBuf); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(drainBuf.String(), "No unread messages.") {
		t.Errorf("empty drainedText = %q, want empty-state line", drainBuf.String())
	}
	var turnBuf bytes.Buffer
	if err := drainedForTurnText(nil, nil, app.DrainRemaining{})(&turnBuf); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(turnBuf.String(), "No unread messages.") {
		t.Errorf("empty drainedForTurnText = %q, want empty-state line", turnBuf.String())
	}
}

func TestFieldsTextProjectionOrder(t *testing.T) {
	whoFixture(t)
	for _, tc := range []struct {
		fields string
		cols   []string
	}{
		{"handle,state,unread", []string{"HANDLE", "STATE", "UNREAD"}},
		{"unread,handle,state", []string{"UNREAD", "HANDLE", "STATE"}},
	} {
		code, stdout, stderr := agentText(t, "agent", "list", "--fields", tc.fields)
		if code != 0 || stderr != "" {
			t.Fatalf("agent list --fields %s --text: exit %d stderr=%q stdout=%q", tc.fields, code, stderr, stdout)
		}
		assertNoJSONOrHTMLEscape(t, "agent list --fields "+tc.fields, stdout)
		lines := strings.Split(strings.TrimSpace(stdout), "\n")
		if len(lines) < 2 {
			t.Fatalf("agent list --fields %s --text: expected header + rows, got:\n%s", tc.fields, stdout)
		}
		gotCols := strings.Fields(lines[0])
		if !slices.Equal(gotCols, tc.cols) {
			t.Errorf("agent list --fields %s --text: header = %v, want %v\n%s", tc.fields, gotCols, tc.cols, stdout)
		}
		if !strings.Contains(stdout, "pi-self") || !strings.Contains(stdout, "live") {
			t.Errorf("agent list --fields %s --text missing expected row values:\n%s", tc.fields, stdout)
		}
	}
}

func TestHubInboxTextPagination(t *testing.T) {
	home := isolate(t)
	stubTools(t)
	hub, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	s := store.Store{P: store.Paths{Home: filepath.Join(home, "state")}}
	key := core.NewHubKey("unix:///t.sock", hub)
	if err := s.PutLink(core.Link{
		Hub:  key,
		Epic: core.SessionKey{Server: "unix:///t.sock", SessionID: "session:01a1eac4-f222-7d79-9291-9a8a86d39ec3"},
	}); err != nil {
		t.Fatal(err)
	}
	for i, kind := range []string{store.InboxHandBack, store.InboxAttention} {
		if _, _, err := s.AppendHubInbox(context.Background(), hub, store.HubInboxEntry{
			Epic:      "session:01a1eac4-f222-7d79-9291-9a8a86d39ec3",
			HubKey:    key,
			Kind:      kind,
			By:        "agy-01",
			DedupeKey: fmt.Sprint("page-k", i),
			Body:      fmt.Sprintf("## Entry %d\n\n- first point\n- second point", i),
		}, time.Now()); err != nil {
			t.Fatal(err)
		}
	}

	page1 := invoke(t, "", "hub", "inbox", "--hub", hub, "--limit", "1", "--text")
	if page1.code != 0 || page1.stderr != "" {
		t.Fatalf("hub inbox page1 --text: code=%d stderr=%q", page1.code, page1.stderr)
	}
	assertNoJSONOrHTMLEscape(t, "hub inbox page1 --text", page1.stdout)
	if strings.ContainsAny(page1.stdout, "{}") {
		t.Fatalf("hub inbox page1 --text emitted raw JSON:\n%s", page1.stdout)
	}
	if !strings.Contains(page1.stdout, "handback") || !strings.Contains(page1.stdout, "Showing 1 items (truncated); next since: 1") {
		t.Fatalf("hub inbox page1 --text missing entry or next_since footer:\n%s", page1.stdout)
	}

	page2 := invoke(t, "", "hub", "inbox", "--hub", hub, "--since", "1", "--limit", "1", "--text")
	if page2.code != 0 || page2.stderr != "" {
		t.Fatalf("hub inbox page2 --text: code=%d stderr=%q", page2.code, page2.stderr)
	}
	assertNoJSONOrHTMLEscape(t, "hub inbox page2 --text", page2.stdout)
	if strings.ContainsAny(page2.stdout, "{}") {
		t.Fatalf("hub inbox page2 --text emitted raw JSON:\n%s", page2.stdout)
	}
	if !strings.Contains(page2.stdout, "attention") || strings.Contains(page2.stdout, "handback") || strings.Contains(page2.stdout, "truncated") {
		t.Fatalf("hub inbox page2 --text unexpected output:\n%s", page2.stdout)
	}
	// A body keeps its lines on a page, not one flattened cell.
	if !strings.Contains(page2.stdout, "\n  - first point\n  - second point\n") {
		t.Fatalf("hub inbox --text flattened a multi-line body:\n%s", page2.stdout)
	}
	// The last page is not truncated, yet its next_since is the --since the
	// next poll reuses (guide topic epic), and the wrapper's hub stays shown.
	if !strings.Contains(page2.stdout, "next since: 2") || !strings.Contains(page2.stdout, "hub:") {
		t.Fatalf("hub inbox last page --text lost its cursor or hub:\n%s", page2.stdout)
	}
}

// install status --text prints rows built from paths and probe summaries
// the adapter did not write: none reaches the terminal raw.
func TestInstallTextIsVisible(t *testing.T) {
	r := installResult{verb: "status",
		Items:  []install.Item{{Agent: "claude", Kind: "hook", Path: "/s\u202e/x", State: "legacy", Note: "legacy \x1b[31m"}},
		Checks: []runtimeCheck{{Name: "state", Status: "warn", Summary: "dir /s\u202e", Fix: "rm \x1b[2J"}},
		Notes:  []string{"note \u202e"}}
	var b bytes.Buffer
	if err := r.text(&b); err != nil {
		t.Fatal(err)
	}
	if strings.ContainsAny(b.String(), "\u202e\x1b") || !strings.Contains(b.String(), `/s\u202e/x`) || !strings.Contains(b.String(), `fix: rm \u001b[2J`) {
		t.Fatalf("install text:\n%q", b.String())
	}
}

// crew list --fields projects its items only: the wrapper's roles still
// print in text, as they do in --json.
func TestFieldsTextKeepsWrapperKeys(t *testing.T) {
	isolate(t)
	stubTools(t)
	r := invoke(t, "", "crew", "list", "--fields", "name,lead", "--text")
	if r.code != 0 || !strings.Contains(r.stdout, "roles:") || !strings.Contains(r.stdout, "reviewer") {
		t.Fatalf("crew list --fields --text: exit %d stdout:\n%s\nstderr %q", r.code, r.stdout, r.stderr)
	}
}

// A truncated message's footer prints its byte count as a number and its
// spill path made visible, in mail read and mail dlq read alike.
func TestTruncatedMessageFooterText(t *testing.T) {
	for name, text := range map[string]func(map[string]any) func(io.Writer) error{"read": messageText, "dlq": dlqMessageText} {
		var b strings.Builder
		msg := map[string]any{"body": "x", "truncated": true, "total_bytes": 17, "full_path": "/tmp/a\x1b[2Jb"}
		if err := text(msg)(&b); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(b.String(), "[truncated: 17 bytes in all;") || strings.Contains(b.String(), "%!") || strings.Contains(b.String(), "\x1b") {
			t.Errorf("%s: %q", name, b.String())
		}
	}
}

// trust root remove uses cli.KindPath so operators can remove a registered
// trust root after deleting its directory from disk, while unregistered paths
// still fail with a domain/internal error rather than KindDir invalid_input.
func TestTrustRootRemoveDeletedDirectory(t *testing.T) {
	isolate(t)
	asTheUser(t)
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(base, "deleted-root")
	if err := os.Mkdir(root, 0o700); err != nil {
		t.Fatal(err)
	}
	check(t, []want{
		{[]string{"trust", "root", "add", root}, 0, ""},
	})
	if err := os.RemoveAll(root); err != nil {
		t.Fatal(err)
	}
	// Dry run succeeds on deleted registered root without removing it.
	code, env := machine(t, "trust", "root", "remove", root, "--dry-run")
	if code != 0 {
		t.Fatalf("trust root remove deleted --dry-run: exit %d %+v", code, env.Error)
	}
	if code, env := machine(t, "trust", "root", "list"); code != 0 || !strings.Contains(string(env.Data), root) {
		t.Fatalf("dry-run removed registered root: exit %d %s", code, env.Data)
	}
	// Real remove succeeds on deleted registered root.
	if code, env := machine(t, "trust", "root", "remove", root); code != 0 {
		t.Fatalf("trust root remove deleted: exit %d %+v", code, env.Error)
	}
	// Removing an unregistered nonexistent path fails with domain error, not invalid_input.
	code, env = machine(t, "trust", "root", "remove", filepath.Join(base, "never-registered"), "--dry-run")
	if code == 0 || env.code() == "invalid_input" {
		t.Fatalf("unregistered nonexistent root: exit %d %q, want non-zero domain error", code, env.code())
	}
}

// epic amend list and hub inbox accept canonical --session and legacy --epic
// interchangeably, returning identical envelopes and rejecting both together.
func TestSessionFlagAliasEquivalence(t *testing.T) {
	home := isolate(t)
	stubTools(t)
	asTheUser(t)
	hub, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	s := store.Store{P: store.Paths{Home: filepath.Join(home, "state")}}
	epicID := "session:01a1eac4-f222-7d79-9291-9a8a86d39ec3"
	key := core.NewHubKey("unix:///t.sock", hub)
	if err := s.PutLink(core.Link{Hub: key, Epic: core.SessionKey{Server: "unix:///t.sock", SessionID: epicID}}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.AppendHubInbox(context.Background(), hub, store.HubInboxEntry{
		Epic: epicID, HubKey: key, Kind: store.InboxHandBack, By: "agy-01", DedupeKey: "k-alias",
	}, time.Now()); err != nil {
		t.Fatal(err)
	}

	// hub inbox: --session and --epic return identical output, --fields projects items.
	c1, e1 := machine(t, "hub", "inbox", "--hub", hub, "--session", epicID)
	c2, e2 := machine(t, "hub", "inbox", "--hub", hub, "--epic", epicID)
	if c1 != 0 || c2 != 0 || !bytes.Equal(e1.Data, e2.Data) {
		t.Fatalf("hub inbox --session vs --epic: (%d %s) vs (%d %s)", c1, e1.Data, c2, e2.Data)
	}
	if !strings.Contains(string(e1.Data), `"kind":"handback"`) {
		t.Fatalf("hub inbox --session filtered out its Epic's entry: %s", e1.Data)
	}

	// epic amend list: --session and --epic return identical envelopes.
	a1, ea1 := machine(t, "epic", "amend", "list", "--hub", hub, "--session", epicID)
	a2, ea2 := machine(t, "epic", "amend", "list", "--hub", hub, "--epic", epicID)
	if a1 != 0 || a2 != 0 || !bytes.Equal(ea1.Data, ea2.Data) {
		t.Fatalf("epic amend list --session vs --epic: (%d %s) vs (%d %s)", a1, ea1.Data, a2, ea2.Data)
	}

	// Passing both --session and --epic is a usage error on both commands.
	check(t, []want{
		{[]string{"epic", "amend", "list", "--hub", hub, "--session", epicID, "--epic", epicID}, 2, "usage"},
		{[]string{"hub", "inbox", "--hub", hub, "--session", epicID, "--epic", epicID}, 2, "usage"},
	})
}

// mail trace accepts canonical --id and legacy positional <id>, rejecting both
// or neither with exit 2 usage.
func TestMailTraceFlagAndPositional(t *testing.T) {
	isolate(t)
	stubTools(t)
	id := "2026-11-17T18-41-43.284Z_pid65763_92afbd15"
	check(t, []want{
		{[]string{"mail", "trace"}, 2, "usage"},
		{[]string{"mail", "trace", "--id", id, id}, 2, "usage"},
		{[]string{"mail", "trace", "--id", "../../etc/passwd"}, 2, "invalid_input"},
		{[]string{"mail", "trace", "../../etc/passwd"}, 2, "invalid_input"},
		// Both valid forms pass pre-I/O validation and reach the caller lookup (exit 5 outside Rex).
		{[]string{"mail", "trace", "--id", id}, 5, "failed_precondition"},
		{[]string{"mail", "trace", id}, 5, "failed_precondition"},
	})
}

// The seven mutating commands that take --input accept a JSON object on
// stdin with the validation and guards their flags have. The test runs as
// the user (asTheUser), as an outside producer for hub notify (asAProducer),
// and for epic amend approve as an attended personal agent: who may run each
// is the guards' own tests.
func TestMutatingCommandsAcceptInputJSON(t *testing.T) {
	isolate(t)
	stubTools(t)
	asTheUser(t)
	asAProducer(t)
	sid := "session:01a1eac4-f222-7d79-9291-9a8a86d39ec3"
	sha := strings.Repeat("0a", 32)

	// hub notify --input - succeeds end-to-end (no_live_personal exits 0).
	r := invoke(t, `{"ref":"timer:7","event-id":"tick-input-7","summary":"standup","dry-run":true}`, "hub", "notify", "--input", "-")
	env := decode(t, nil, r)
	if r.code != 0 || !strings.Contains(string(env.Data), `"status":"no_live_personal"`) {
		t.Fatalf("hub notify --input -: exit %d %s %+v", r.code, env.Data, env.Error)
	}

	hubDir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	// Each newly enabled command parses --input - and reaches its domain/precondition check
	// (not exit 2 usage/invalid_input).
	cases := []struct {
		name     string
		args     []string
		stdin    string
		wantCode int
		wantErr  string
	}{
		{"epic close", []string{"epic", "close", "--input", "-"}, `{"session":"` + sid + `","asked":"close it","dry-run":true}`, 4, "not_found"},
		{"epic revive", []string{"epic", "revive", "--input", "-"}, `{"session":"` + sid + `","asked":"revive it","dry-run":true}`, 4, "not_found"},
		{"epic amend", []string{"epic", "amend", "--input", "-"}, `{"session":"` + sid + `","hub":"` + hubDir + `","asked":"update","op-id":"op-1","dry-run":true}`, 3, "permission_denied"},
		{"hub send", []string{"hub", "send", "--input", "-"}, `{"session":"` + sid + `","hub":"` + hubDir + `","body":"hello","dry-run":true}`, 3, "permission_denied"},
		{"hub reply", []string{"hub", "reply", "--input", "-"}, `{"seq":12,"hub":"` + hubDir + `","body":"yes","dry-run":true}`, 4, "not_found"},
	}
	for _, tc := range cases {
		r := invoke(t, tc.stdin, tc.args...)
		env := decode(t, tc.args, r)
		if r.code != tc.wantCode || env.code() != tc.wantErr {
			t.Errorf("%s --input -: exit %d %q (%+v), want %d %q", tc.name, r.code, env.code(), env.Error, tc.wantCode, tc.wantErr)
		}
	}

	// epic amend approve, from its approver: an attended personal agent in
	// its own Rex pane (the explicit approver fixture), with no such
	// amendment.
	const server = "unix:///t.sock"
	pid := strconv.Itoa(os.Getpid())
	fakeRex(t, `*whoami*) echo '{"instance_id":"t","endpoint":"`+server+`"}' ;;
*"block call -b block:me process"*) echo '{"foreground":{"pid":`+pid+`,"name":"claude"}}' ;;
*"block inspect block:me"*) echo '{"session_id":"session:hub","block":{"block_id":"block:me","window_id":"window:me","placement":"placed"}}' ;;`)
	t.Setenv("REX_SERVER", server)
	t.Setenv("REX_BLOCK", "block:me")
	t.Setenv("REX_SESSION", "session:hub")
	st := store.Store{P: store.Paths{Home: os.Getenv("COREX_HOME")}}
	if err := putAgent(st, testAgent{Handle: "claude-01", Kind: core.Claude, Role: "personal", Server: server, BlockID: "block:me", SessionID: "session:hub", WindowID: "window:me", AgentPID: os.Getpid(), AdoptedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	if err := st.PutSessionPolicy(store.SessionPolicy{Kind: store.PolicyHub, SessionID: "session:hub", Server: server, HubKey: core.NewHubKey(server, hubDir), CreatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	approve := []string{"epic", "amend", "approve", "--input", "-"}
	r = invoke(t, `{"am":"am-1","expected-sha256":"`+sha+`","asked":"yes","dry-run":true}`, approve...)
	if env := decode(t, approve, r); r.code != 4 || env.code() != "not_found" {
		t.Errorf("epic amend approve --input -: exit %d %q (%+v), want 4 not_found", r.code, env.code(), env.Error)
	}
	for _, v := range []string{"REX_SERVER", "REX_BLOCK", "REX_SESSION"} {
		t.Setenv(v, "")
	}

	// Unknown JSON keys are rejected with exit 2 usage.
	r = invoke(t, `{"ref":"timer:7","event-id":"e1","unknown_key":true}`, "hub", "notify", "--input", "-")
	if env := decode(t, nil, r); r.code != 2 || env.code() != "usage" {
		t.Errorf("unknown key in --input: exit %d %q, want 2 usage", r.code, env.code())
	}

	// Guards still block --input invocations before execution.
	t.Setenv("ME_LANE", "delegated")
	r = invoke(t, `{"session":"`+sid+`","body":"hello","dry-run":true}`, "hub", "send", "--input", "-")
	if env := decode(t, nil, r); r.code != 6 || env.code() != "guard_denied" {
		t.Errorf("hub send --input - delegated: exit %d %q, want 6 guard_denied", r.code, env.code())
	}
}
