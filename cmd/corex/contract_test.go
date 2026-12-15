package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/loaful/corex/internal/amq"
	"github.com/loaful/corex/internal/cli"
	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/fault"
	"github.com/loaful/corex/internal/out"
	"github.com/loaful/corex/internal/store"
)

// specExits is §3.4's table, copied from the spec by hand: the oracle the
// published map is held to, never derived from fault's own table.
var specExits = map[string]int{
	"internal": 1, "rex_unavailable": 1, "amq_unavailable": 1, "timeout": 1, "resource_locked": 1,
	"usage": 2, "invalid_input": 2, "confirmation_required": 2,
	"permission_denied": 3, "untrusted_folder": 3, "unapproved_hooks": 3, "no_identity": 3,
	"not_found": 4,
	"conflict":  5, "busy": 5, "cap_reached": 5, "failed_precondition": 5,
	"guard_denied":  6,
	"partial_start": 7, "not_adopted": 7, "seat_failed": 7,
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
	t.Setenv("ME_UNATTENDED", "1")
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
// from an agent's harness session, an unattended run, a pane holding a live
// agent, or a process descending from one, before it asks Rex anything and
// whether or not it is a dry run. ME_UNATTENDED=1 does not stop the Epic's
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
	for _, want := range []string{"trust grant", "trust root add", "trust root remove", "hub add", "hub remove", "install setup", "install remove", "stream panel"} {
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
	t.Setenv("ME_UNATTENDED", "1")
	try("ME_UNATTENDED=1", "unattended")
	// Epic coordination runs unattended: these reach their caller lookup
	// (no Rex pane here) instead of the guard.
	check(t, []want{
		{[]string{"mail", "send", "--to", "claude-02", "--subject", "s", "--body", "b"}, 5, "failed_precondition"},
		{[]string{"agent", "summon", "reviewer", "--subject", "s", "--body", "b", "--asked", "review it"}, 5, "failed_precondition"},
	})
	t.Setenv("ME_UNATTENDED", "")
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
		if cmd.Guard == cli.GuardOperator || cmd.Guard == cli.GuardOperatorOrSelf {
			gated = append(gated, cmd)
		}
	}
	var names []string
	for _, c := range gated {
		names = append(names, c.Name())
	}
	slices.Sort(names)
	if want := []string{"consult close", "consult list", "consult open", "epic amend", "epic amend drop", "epic amend list", "epic amend show", "epic artifacts", "epic close", "epic grant", "epic list", "epic materialize", "epic open", "epic revive", "epic show", "hub inbox", "hub reply", "hub send"}; !slices.Equal(names, want) {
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
	for _, kv := range [][2]string{{"ME_UNATTENDED", "1"}, {"AGY_UNATTENDED", "1"}, {"OWL_DISPATCH_RUN", "run.1"}, {"OWL_DISPATCH_RUN_ID", "r-1"}} {
		t.Setenv(kv[0], kv[1])
		refused(kv[0], "unattended", nil)
		t.Setenv(kv[0], "")
	}
	// A Desktop app's agent outside Rex: a harness session no hook adopted.
	for _, v := range []string{"CLAUDE_CODE_SESSION_ID", "CODEX_THREAD_ID", "PI_SESSION_ID", "ANTIGRAVITY_CONVERSATION_ID"} {
		t.Setenv(v, "a-desktop-session")
		admitted(v+" outside Rex", nil)
		t.Setenv(v, "")
	}
	admitted("the user's shell", nil)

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
	self := func(c *cli.Command) bool { return c.Guard == cli.GuardOperatorOrSelf }
	t.Setenv("REX_BLOCK", "block:worker")
	refused("an Epic worker's pane", "operator_only", nil)
	// The reviewer of this Epic crashed: its record is gone from the live
	// ones, and the session's records still make its no-role agent an Epic's.
	if _, err := s.ReleaseLease("claude-03", 1, store.Departure{Reason: store.DepartSessionEnd, At: time.Now()}); err != nil {
		t.Fatal(err)
	}
	t.Setenv("REX_BLOCK", "block:norole")
	refused("a no-role agent of an Epic whose reviewer crashed", "operator_only", nil)
	t.Setenv("REX_BLOCK", "block:worker")
	t.Setenv("CLAUDE_CODE_SESSION_ID", "nested-claude-p")
	refused("an unadopted session nested in a worker's pane", "operator_only", nil)
	t.Setenv("CLAUDE_CODE_SESSION_ID", "")
	t.Setenv("REX_BLOCK", "block:lead")
	refused("the Epic's lead, outside its own session's reads", "operator_only", self)
	admitted("the Epic's lead reading its own session", self)
	t.Setenv("REX_BLOCK", "block:personal")
	admitted("a personal agent's pane", nil)
	t.Setenv("REX_BLOCK", "")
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
}

// The approver guard (epic amend approve) refuses, before it asks Rex or
// amq anything and dry run or not, every unattended run, a harness session
// outside Rex, an Epic's agents, a top-level agent of no role, and a
// process under a live agent; an attended personal agent's pane passes it,
// and --via changes none of that.
func TestApproverGuard(t *testing.T) {
	isolate(t)
	marker := filepath.Join(t.TempDir(), "touched")
	stub := filepath.Join(t.TempDir(), "stub")
	if err := os.WriteFile(stub, []byte("#!/bin/sh\ntouch "+marker+"\nexit 1\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("COREX_REX", stub)
	t.Setenv("COREX_AMQ", stub)
	var names []string
	for _, cmd := range registry().Commands {
		if cmd.Guard == cli.GuardApprover {
			names = append(names, cmd.Name())
		}
	}
	if !slices.Equal(names, []string{"epic amend approve"}) {
		t.Fatalf("approver commands %v", names)
	}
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
	for _, kv := range [][2]string{{"ME_UNATTENDED", "1"}, {"AGY_UNATTENDED", "1"}, {"OWL_DISPATCH_RUN", "run.1"}, {"OWL_DISPATCH_RUN_ID", "r-1"}} {
		t.Setenv(kv[0], kv[1])
		refused(kv[0], "unattended")
		t.Setenv(kv[0], "")
	}
	for _, v := range []string{"CLAUDE_CODE_SESSION_ID", "CODEX_THREAD_ID", "PI_SESSION_ID", "ANTIGRAVITY_CONVERSATION_ID"} {
		t.Setenv(v, "a-desktop-session")
		refused(v+" outside Rex", "human_only")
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
	} {
		a.Server, a.WindowID, a.AgentPID = "unix:///t.sock", "window:1", 999999
		if a.SessionID == "" {
			a.SessionID = epic
		}
		if err := putAgent(s, a); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("REX_BLOCK", "block:lead")
	refused("the Epic's lead", "operator_only")
	t.Setenv("REX_BLOCK", "block:member")
	refused("an Epic member", "operator_only")
	t.Setenv("REX_BLOCK", "block:solo")
	refused("a top-level agent of no role", "human_only")
	t.Setenv("REX_BLOCK", "block:personal")
	t.Setenv("ME_UNATTENDED", "1")
	refused("a personal agent run unattended", "unattended")
	t.Setenv("ME_UNATTENDED", "")
	for _, args := range runs[:2] {
		if code, env := machine(t, args...); code == 6 || env.code() == "guard_denied" {
			t.Errorf("an attended personal agent's pane: %v refused by the guard: %+v", args, env.Error)
		}
	}
	os.Remove(marker)
	t.Setenv("REX_BLOCK", "")
	if err := putAgent(s, testAgent{Handle: "codex-08", Kind: core.Codex, Role: "implementer", Server: "unix:///t.sock", BlockID: "block:above",
		SessionID: epic, WindowID: "window:1", AgentPID: os.Getppid()}); err != nil {
		t.Fatal(err)
	}
	refused("under a live agent", "human_only")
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
	for _, noun := range []string{"agent", "mail", "epic", "hub", "crew", "trust", "stream", "install", "skill", "schema", "version"} {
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

// Registry contract guardrails: every KindSessionID flag uses canonical
// --session, every newly enabled mutating command accepts --input, stream/
// sequence commands expose --fields, and corex schema documents both pagination
// models.
func TestRegistryContractGuardrails(t *testing.T) {
	isolate(t)
	r := registry()
	for _, cmd := range r.Commands {
		for _, fl := range cmd.Flags {
			if fl.Kind == cli.KindSessionID && fl.Name != "session" {
				t.Errorf("%s: KindSessionID flag --%s is not canonical --session", cmd.Name(), fl.Name)
			}
		}
	}
	for _, words := range [][]string{
		{"epic", "close"}, {"epic", "revive"}, {"epic", "amend"}, {"epic", "amend", "approve"},
		{"hub", "send"}, {"hub", "reply"}, {"hub", "notify"},
	} {
		cmd := r.Find(words...)
		if cmd == nil || !cmd.Input {
			t.Errorf("%v: expected Input: true", words)
		}
	}
	for _, words := range [][]string{
		{"epic", "amend", "list"}, {"epic", "artifacts"}, {"hub", "list"}, {"trust", "root", "list"}, {"skill", "list"},
	} {
		cmd := r.Find(words...)
		if cmd == nil || !cmd.List {
			t.Errorf("%v: expected List: true", words)
		}
	}
	for _, words := range [][]string{{"mail", "drain"}, {"mail", "thread"}, {"hub", "inbox"}} {
		cmd := r.Find(words...)
		if cmd == nil || !cmd.Fields {
			t.Errorf("%v: expected Fields: true", words)
		}
	}
	// mail drain validates --fields before touching Rex or amq (mutating command with FieldModel).
	check(t, []want{
		{[]string{"mail", "drain", "--fields", "id,bogus_field"}, 2, "invalid_input"},
		{[]string{"hub", "inbox", "--fields", "seq,bogus_field"}, 2, "invalid_input"},
	})
	code, env := machine(t, "schema")
	if code != 0 || !strings.Contains(string(env.Data), "next_since") {
		t.Fatalf("schema missing sequence pagination contract: exit %d %s", code, env.Data)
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
	cf, ef := machine(t, "hub", "inbox", "--hub", hub, "--session", epicID, "--fields", "seq,kind")
	if cf != 0 || !strings.Contains(string(ef.Data), `"kind":"handback"`) || strings.Contains(string(ef.Data), `"dedupe_key"`) {
		t.Fatalf("hub inbox --fields: exit %d %s", cf, ef.Data)
	}

	// epic amend list: --session and --epic return identical paginated list envelopes.
	a1, ea1 := machine(t, "epic", "amend", "list", "--hub", hub, "--session", epicID)
	a2, ea2 := machine(t, "epic", "amend", "list", "--hub", hub, "--epic", epicID)
	if a1 != 0 || a2 != 0 || !bytes.Equal(ea1.Data, ea2.Data) {
		t.Fatalf("epic amend list --session vs --epic: (%d %s) vs (%d %s)", a1, ea1.Data, a2, ea2.Data)
	}
	assertListEnvelope(t, "epic amend list", ea1.Data)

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

// All seven newly enabled mutating commands accept --input - JSON objects and
// enforce the same validation and guards as CLI flags.
func TestMutatingCommandsAcceptInputJSON(t *testing.T) {
	isolate(t)
	stubTools(t)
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
		{"epic amend approve", []string{"epic", "amend", "approve", "--input", "-"}, `{"am":"am-1","hub":"` + hubDir + `","expected-sha256":"` + sha + `","asked":"yes","dry-run":true}`, 4, "not_found"},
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

	// Unknown JSON keys are rejected with exit 2 usage.
	r = invoke(t, `{"ref":"timer:7","event-id":"e1","unknown_key":true}`, "hub", "notify", "--input", "-")
	if env := decode(t, nil, r); r.code != 2 || env.code() != "usage" {
		t.Errorf("unknown key in --input: exit %d %q, want 2 usage", r.code, env.code())
	}

	// Guards still block --input invocations before execution.
	t.Setenv("ME_UNATTENDED", "1")
	r = invoke(t, `{"session":"`+sid+`","body":"hello","dry-run":true}`, "hub", "send", "--input", "-")
	if env := decode(t, nil, r); r.code != 6 || env.code() != "guard_denied" {
		t.Errorf("hub send --input - unattended: exit %d %q, want 6 guard_denied", r.code, env.code())
	}
}

// Every List: true command returns the standard list envelope with items,
// total, and truncated, and supports --limit, --cursor, and --fields.
func TestListCommandsStandardEnvelope(t *testing.T) {
	home := isolate(t)
	stubTools(t)
	asTheUser(t)

	// Seed two trust roots, two hubs, and one epic artifact manifest so pagination is exercised.
	r1, r2 := t.TempDir(), t.TempDir()
	check(t, []want{
		{[]string{"trust", "root", "add", r1, r2}, 0, ""},
		{[]string{"hub", "add", r1}, 0, ""},
		{[]string{"hub", "add", r2}, 0, ""},
	})

	// 1. skill list: pagination + cursor + fields + human (--text) consistency.
	code, env := machine(t, "skill", "list", "--limit", "2")
	if code != 0 {
		t.Fatalf("skill list: exit %d %+v", code, env.Error)
	}
	page1 := assertListEnvelope(t, "skill list", env.Data)
	if page1.Total < 3 || !page1.Truncated || page1.NextCursor == "" || len(page1.Items) != 2 {
		t.Fatalf("skill list page 1: %+v", page1)
	}
	code, env = machine(t, "skill", "list", "--limit", "2", "--cursor", page1.NextCursor, "--fields", "topic")
	if code != 0 {
		t.Fatalf("skill list page 2: exit %d %+v", code, env.Error)
	}
	page2 := assertListEnvelope(t, "skill list page 2", env.Data)
	if len(page2.Items) == 0 {
		t.Fatalf("skill list page 2 empty: %+v", page2)
	}
	if strings.Contains(string(env.Data), `"summary"`) {
		t.Errorf("skill list --fields topic did not project out summary: %s", env.Data)
	}
	extractTopics := func(items []json.RawMessage) []string {
		var out []string
		for _, raw := range items {
			var it struct {
				Topic string `json:"topic"`
			}
			if err := json.Unmarshal(raw, &it); err != nil || it.Topic == "" {
				t.Fatalf("skill list item %s: %v", raw, err)
			}
			out = append(out, it.Topic)
		}
		return out
	}
	p1Topics := extractTopics(page1.Items)
	p2Topics := extractTopics(page2.Items)
	seen := map[string]bool{}
	for _, tp := range p1Topics {
		seen[tp] = true
	}
	for _, tp := range p2Topics {
		if seen[tp] {
			t.Errorf("skill list pages overlap on topic %q (page1=%v, page2=%v)", tp, p1Topics, p2Topics)
		}
	}
	// Human mode (--text) must render only page.Items and include a continuation hint.
	txt1 := invoke(t, "", "skill", "list", "--text", "--limit", "2")
	if txt1.code != 0 {
		t.Fatalf("skill list --text --limit 2: exit %d stderr=%s", txt1.code, txt1.stderr)
	}
	for _, tp := range p1Topics {
		if !strings.Contains(txt1.stdout, "`"+tp+"`") {
			t.Errorf("skill list --text page 1 missing topic %q:\n%s", tp, txt1.stdout)
		}
	}
	for _, tp := range p2Topics {
		if strings.Contains(txt1.stdout, "`"+tp+"`") {
			t.Errorf("skill list --text page 1 leaked page 2 topic %q:\n%s", tp, txt1.stdout)
		}
	}
	if !strings.Contains(txt1.stdout, "--cursor "+page1.NextCursor) {
		t.Errorf("skill list --text page 1 missing continuation hint for cursor %q:\n%s", page1.NextCursor, txt1.stdout)
	}
	txt2 := invoke(t, "", "skill", "list", "--text", "--limit", "2", "--cursor", page1.NextCursor)
	if txt2.code != 0 {
		t.Fatalf("skill list --text page 2: exit %d stderr=%s", txt2.code, txt2.stderr)
	}
	for _, tp := range p2Topics {
		if !strings.Contains(txt2.stdout, "`"+tp+"`") {
			t.Errorf("skill list --text page 2 missing topic %q:\n%s", tp, txt2.stdout)
		}
	}
	for _, tp := range p1Topics {
		if strings.Contains(txt2.stdout, "`"+tp+"`") {
			t.Errorf("skill list --text page 2 leaked page 1 topic %q:\n%s", tp, txt2.stdout)
		}
	}
	if page2.NextCursor == "" && strings.Contains(txt2.stdout, "--cursor") {
		t.Errorf("skill list --text final page unexpectedly printed continuation hint:\n%s", txt2.stdout)
	}

	// 2. trust root list: pagination + fields.
	code, env = machine(t, "trust", "root", "list", "--limit", "1", "--fields", "path")
	if code != 0 {
		t.Fatalf("trust root list: exit %d %+v", code, env.Error)
	}
	trPage := assertListEnvelope(t, "trust root list", env.Data)
	if trPage.Total != 2 || !trPage.Truncated || trPage.NextCursor == "" || len(trPage.Items) != 1 {
		t.Fatalf("trust root list page 1: %+v", trPage)
	}

	// 3. hub list: preserves configured and config alongside pagination and --fields.
	code, env = machine(t, "hub", "list", "--limit", "1", "--fields", "path")
	if code != 0 {
		t.Fatalf("hub list: exit %d %+v", code, env.Error)
	}
	hubPage := assertListEnvelope(t, "hub list", env.Data)
	if hubPage.Total != 2 || !hubPage.Truncated || hubPage.NextCursor == "" || len(hubPage.Items) != 1 {
		t.Fatalf("hub list page 1: %+v", hubPage)
	}
	var hubExtra struct {
		Configured []string `json:"configured"`
		Config     string   `json:"config"`
	}
	if err := json.Unmarshal(env.Data, &hubExtra); err != nil || len(hubExtra.Configured) != 2 || hubExtra.Config == "" {
		t.Fatalf("hub list missing configured/config: %s (%v)", env.Data, err)
	}

	// 4. epic amend list: standard list envelope.
	code, env = machine(t, "epic", "amend", "list", "--hub", r1, "--limit", "1")
	if code != 0 {
		t.Fatalf("epic amend list: exit %d %+v", code, env.Error)
	}
	assertListEnvelope(t, "epic amend list", env.Data)

	// 5. epic artifacts: standard list envelope with seeded handback manifest.
	s := store.Store{P: store.Paths{Home: filepath.Join(home, "state")}}
	epicID := "session:01a1eac4-f222-7d79-9291-9a8a86d39ec3"
	if err := s.PutEpicLifecycle(store.EpicLifecycle{SessionID: epicID, Server: "unix:///t.sock", State: store.EpicOpened}); err != nil {
		t.Fatal(err)
	}
	code, env = machine(t, "epic", "artifacts", epicID, "--limit", "1")
	if code != 0 {
		t.Fatalf("epic artifacts: exit %d %+v", code, env.Error)
	}
	assertListEnvelope(t, "epic artifacts", env.Data)
}

type listEnvelope struct {
	Items      []json.RawMessage `json:"items"`
	Total      int               `json:"total"`
	Truncated  bool              `json:"truncated"`
	NextCursor string            `json:"next_cursor"`
}

func assertListEnvelope(t *testing.T, label string, raw json.RawMessage) listEnvelope {
	t.Helper()
	var keys map[string]json.RawMessage
	if err := json.Unmarshal(raw, &keys); err != nil {
		t.Fatalf("%s: invalid JSON %s: %v", label, raw, err)
	}
	for _, k := range []string{"items", "total", "truncated"} {
		if _, ok := keys[k]; !ok {
			t.Errorf("%s: list envelope missing %q in %s", label, k, raw)
		}
	}
	var env listEnvelope
	if err := json.Unmarshal(raw, &env); err != nil {
		t.Fatalf("%s: decode list envelope %s: %v", label, raw, err)
	}
	if env.Items == nil {
		t.Errorf("%s: items is null, want array in %s", label, raw)
	}
	return env
}
