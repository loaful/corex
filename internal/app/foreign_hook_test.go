package app

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/rex"
)

// A hook's environment and payload are written by whoever runs it: an agent
// in another pane can name this pane, its agent's pid, and its session. These
// tests run such hooks from a worker's process, whose ancestry holds none of
// the victim's.

const foreignShell, foreignHook = 0x3ffffe10, 0x3ffffe11

// foreignAncestry is a hook that agent pid, of the process name name, runs in
// its own tool shell.
func foreignAncestry(name string, pid int) func() ([]proc, error) {
	return func() ([]proc, error) {
		return []proc{{PID: foreignHook, Name: "corex"}, {PID: foreignShell, Name: "sh"}, {PID: pid, Name: name}, {PID: 1, Name: "launchd"}}, nil
	}
}

// noRex is a Rex a caller broke for its own command (COREX_REX, REX_SERVER).
type noRex struct{ *fakeTerm }

func (noRex) Foreground(context.Context, string) (rex.Process, bool, error) {
	return rex.Process{}, false, errors.New("rex is unreachable")
}

// Whatever a foreign agent's hook claims, at every event, and also when it
// breaks its own Rex so that no adoption can be judged, the pane's agent
// keeps its lease and its marks, and the hook hears none of its mail.
func TestAForeignHookIsNeverThePanesAgent(t *testing.T) {
	victim, worker := agentProcess(t), agentProcess(t)
	for _, o := range f14Owners {
		for name, in := range map[string]HookInput{
			"the agent's pid and session":             {SessionID: "owner-session", AgentPID: victim},
			"the agent's session, its own pid":        {SessionID: "owner-session", AgentPID: worker},
			"the agent's session, no pid":             {SessionID: "owner-session"},
			"a session of its own, the agent's pid":   {SessionID: "foreign", AgentPID: victim},
			"a session of its own, its own pid":       {SessionID: "foreign", AgentPID: worker},
			"a session of its own, no pid":            {SessionID: "foreign"},
			"no session, the agent's pid":             {AgentPID: victim},
			"no session, no pid":                      {},
			"a session of its own, a pid of no agent": {SessionID: "foreign", AgentPID: exitedPID},
		} {
			for _, broken := range []bool{false, true} {
				t.Run(string(o.kind)+"/"+name+map[bool]string{true: "/rex unreachable"}[broken], func(t *testing.T) {
					e, term, owner := f14World(t, o, victim)
					before, _, _ := e.agentAt(block)
					beforeTE, _, _ := e.Store.TurnError(owner.Handle)
					beforeTurn, hadTurn, _ := e.Store.Turn(owner.Handle)
					e.Ancestors = foreignAncestry(o.name, worker)
					if broken {
						e.Rex, e.RexOn = noRex{term}, func(string) Terminal { return noRex{term} }
					}
					in := in
					if o.kind == core.Agy {
						in.ConversationID, in.SessionID = in.SessionID, ""
					}
					if o.kind == core.Codex {
						in.TranscriptPath = []byte(`"/tmp/foreign.jsonl"`)
					}
					in.Error = "rate_limit"
					for _, event := range f14Events {
						if r, err := e.Hook(context.Background(), event, o.kind, Location{Block: block}, in); r != (Reply{}) {
							t.Errorf("%s: answered %+v (%v)", event, r, err)
						}
					}
					if after, ok, _ := e.agentAt(block); !ok || !reflect.DeepEqual(after, before) {
						t.Errorf("the pane's record changed:\nbefore %+v\nafter  %+v", before, after)
					}
					if recs, _ := e.agents(); len(recs) != 1 {
						t.Errorf("records %+v, want the pane's agent alone", recs)
					}
					if te, ok, _ := e.Store.TurnError(owner.Handle); !ok || te != beforeTE {
						t.Errorf("its turn-error mark changed: %+v %v", te, ok)
					}
					if turn, has, _ := e.Store.Turn(owner.Handle); has != hadTurn || !reflect.DeepEqual(turn, beforeTurn) {
						t.Errorf("its turn record changed: %+v", turn)
					}
					if wakerLive(t, e, string(owner.Handle)) {
						t.Error("the hook started its waker")
					}
					if ledger, _ := e.Store.Announced(owner.Handle); len(ledger.IDs) != 0 {
						t.Errorf("its mail was marked announced: %v", ledger.IDs)
					}
				})
			}
		}
	}
}

// The agent of a remote lease ends it from its own process only: a pid in a
// payload releases nothing.
func TestARemoteLeaseIsNotEndedByAPidAnyoneCanWrite(t *testing.T) {
	const remote, holder, worker = "tcp://remote.example:7070", 4101, 4102
	e := realAmqEnv(t, &fakeTerm{state: "idle"})
	plant(t, e, seed{Handle: "claude-01", Kind: core.Claude, Server: remote, BlockID: "block:remote", AgentPID: holder, AgentSessionID: sbSession})
	e.Ancestors = foreignAncestry("claude", worker)
	if _, err := e.Hook(context.Background(), EventSessionEnd, core.Claude, Location{Server: remote, Block: "block:remote"}, HookInput{SessionID: sbSession, AgentPID: holder}); err != nil {
		t.Fatal(err)
	}
	if _, live, _ := e.Store.LeaseOf("claude-01"); !live {
		t.Error("a SessionEnd from another process released the lease by naming its pid")
	}
}

// An agent's own hook is adopted in its pane as before: when its pid is the
// foreground, when the foreground is a program it opened or the launcher that
// started it, and when its ancestry could be read only up to the agent.
func TestAnAgentsOwnHookIsAdoptedInItsPane(t *testing.T) {
	self, parent := os.Getpid(), os.Getppid()
	child := agentProcess(t) // the test process's own
	partial := func(e *Env) {
		e.Ancestors = func() ([]proc, error) {
			return []proc{{PID: foreignHook, Name: "corex"}, {PID: self, Name: "agent"}}, errors.New("no such process")
		}
	}
	for name, c := range map[string]struct {
		kind core.Kind
		pid  int // the payload's
		fg   int
		with func(*Env)
	}{
		"claude, its own foreground":          {core.Claude, self, self, nil},
		"claude, reporting no pid":            {core.Claude, 0, self, nil},
		"codex, its own foreground":           {core.Codex, 0, self, nil},
		"agy, its own foreground":             {core.Agy, 0, self, nil},
		"agy, its ancestry read part way":     {core.Agy, 0, self, partial},
		"pi, its own foreground":              {core.Pi, self, self, nil},
		"pi, its ancestry read part way":      {core.Pi, self, self, partial},
		"pi, an editor it opened is in front": {core.Pi, self, child, nil},
		"pi, the launcher that started it is": {core.Pi, self, parent, nil},
	} {
		t.Run(name, func(t *testing.T) {
			e := realAmqEnv(t, &fakeTerm{fgPID: c.fg})
			if c.with != nil {
				c.with(&e)
			}
			in := HookInput{SessionID: "s1", AgentPID: c.pid}
			if c.kind == core.Agy {
				in = HookInput{ConversationID: "s1"}
			}
			loc := Location{Block: block}
			if _, err := e.Hook(context.Background(), EventSessionStart, c.kind, loc, in); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = e.Depart(context.Background(), loc, HookInput{}) })
			if a, ok, _ := e.agentAt(block); !ok || !a.Live() || a.Kind != c.kind || a.pid() != self {
				t.Errorf("adopted %+v, want a live %s of pid %d", a, c.kind, self)
			}
		})
	}
}

// A transcript names a session's past only as the file Claude Code keeps for
// that session. A payload that names any other file takes no departed agent's
// handle, however the entries read, and the session is adopted afresh.
func TestAForgedTranscriptProvesNoLineage(t *testing.T) {
	forged := `{"type":"user","sessionId":"old"}` + "\n" + `{"type":"user","sessionId":"new"}` + "\n"
	write := func(t *testing.T, path string) string {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(forged), 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	for name, path := range map[string]func(t *testing.T, e Env, projects string) string{
		"outside Claude Code's directory": func(t *testing.T, _ Env, _ string) string {
			return write(t, filepath.Join(t.TempDir(), "projects", "-work", "new.jsonl"))
		},
		"in its directory, outside projects": func(t *testing.T, e Env, _ string) string {
			return write(t, filepath.Join(e.ClaudeDir, "jobs", "a", "new.jsonl"))
		},
		"reached by dot-dot": func(t *testing.T, e Env, projects string) string {
			write(t, filepath.Join(e.ClaudeDir, "new.jsonl"))
			return projects + "/-work/../../new.jsonl"
		},
		"another session's": func(t *testing.T, _ Env, projects string) string {
			return write(t, filepath.Join(projects, "-work", "other.jsonl"))
		},
		"of no project": func(t *testing.T, _ Env, projects string) string {
			return write(t, filepath.Join(projects, "new.jsonl"))
		},
		"below a project": func(t *testing.T, _ Env, projects string) string {
			return write(t, filepath.Join(projects, "-work", "sub", "new.jsonl"))
		},
		"a link out of the directory": func(t *testing.T, _ Env, projects string) string {
			link := filepath.Join(projects, "-work", "new.jsonl")
			if err := os.Symlink(write(t, filepath.Join(t.TempDir(), "new.jsonl")), link); err != nil {
				t.Fatal(err)
			}
			return link
		},
		"a project that is a link": func(t *testing.T, _ Env, projects string) string {
			dir := t.TempDir()
			write(t, filepath.Join(dir, "new.jsonl"))
			if err := os.Symlink(dir, filepath.Join(projects, "-link")); err != nil {
				t.Fatal(err)
			}
			return filepath.Join(projects, "-link", "new.jsonl")
		},
		"relative": func(t *testing.T, _ Env, projects string) string {
			t.Chdir(filepath.Dir(write(t, filepath.Join(t.TempDir(), "new.jsonl"))))
			return "new.jsonl"
		},
	} {
		t.Run(name, func(t *testing.T) {
			diag := captureDiagnostics(t)
			e := realAmqEnv(t, &fakeTerm{})
			projects := filepath.Join(e.ClaudeDir, "projects")
			if err := os.MkdirAll(filepath.Join(projects, "-work"), 0o700); err != nil {
				t.Fatal(err)
			}
			first := startClaude(t, e, "block:a", HookInput{SessionID: "old", Source: "startup"})
			depart(t, e, "block:a", "old")
			raw, err := json.Marshal(path(t, e, projects))
			if err != nil {
				t.Fatal(err)
			}
			next := startClaude(t, e, "block:b", HookInput{SessionID: "new", Source: "resume", TranscriptPath: raw})
			if next.Handle == first.Handle {
				t.Errorf("took %s's handle on a transcript Claude Code did not write", first.Handle)
			}
			if !strings.Contains(diag.String(), "transcript") {
				t.Errorf("the refused transcript is not reported: %q", diag.String())
			}
		})
	}
}

// With Claude Code's directory unknown no transcript can be placed in it.
func TestATranscriptProvesNothingWithoutClaudesDirectory(t *testing.T) {
	e := realAmqEnv(t, &fakeTerm{})
	transcript := transcriptOf(t, e, "old", "new")
	first := startClaude(t, e, "block:a", HookInput{SessionID: "old", Source: "startup"})
	depart(t, e, "block:a", "old")
	e.ClaudeDir = ""
	if next := startClaude(t, e, "block:b", HookInput{SessionID: "new", Source: "resume", TranscriptPath: transcript}); next.Handle == first.Handle {
		t.Errorf("took %s's handle", first.Handle)
	}
}

// A pane whose agent crashed still holds its lease until it is collected: the
// refusal of a command there says so, and how to go on.
func TestAPaneOfAnExitedAgentIsRefusedWithTheWayOn(t *testing.T) {
	e := operatorWorld(t)
	put(t, e, seed{Handle: "claude-01", Kind: core.Claude, Role: core.PersonalRole, BlockID: "block:p", SessionID: "session:hub", AgentPID: exitedPID, AdoptedAt: time.Now()})
	_, err := e.ResolveOperator(paneEnv("block:p"))
	var stale *StaleLeaseError
	if operatorReason(err) != GuardOperatorOnly || !errors.As(err, &stale) || !strings.Contains(err.Error(), "collect") {
		t.Fatalf("%v, want the stale lease and `corex agent collect`", err)
	}
}
