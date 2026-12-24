package app

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/rex"
)

// A pid no process holds: the agent that held it has exited.
const exitedPID = 0x3ffffff0

// transcriptOf writes a Claude transcript with one entry per session, in the
// shape a conversation that changed session id leaves: the old entries are
// copied in front of the new ones.
func transcriptOf(t *testing.T, e Env, sessions ...string) json.RawMessage {
	t.Helper()
	var b strings.Builder
	b.WriteString(`{"type":"file-history-snapshot","messageId":"m"}` + "\n")
	for _, s := range sessions {
		fmt.Fprintf(&b, `{"type":"user","sessionId":%q,"timestamp":"2026-11-02T04:30:42.934Z"}`+"\n", s)
	}
	return writeTranscript(t, e, sessions[len(sessions)-1], b.String())
}

// writeTranscript writes body where Claude Code keeps session's transcript.
func writeTranscript(t *testing.T, e Env, session, body string) json.RawMessage {
	t.Helper()
	dir := filepath.Join(e.ClaudeDir, "projects", "-work")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, session+".jsonl")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return rawPath(t, path)
}

func rawPath(t *testing.T, path string) json.RawMessage {
	t.Helper()
	raw, err := json.Marshal(path)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

// startClaude runs the SessionStart hook of a Claude session in block b, in
// the process that is b's foreground.
func startClaude(t *testing.T, e Env, b string, in HookInput) agent {
	t.Helper()
	ctx := context.Background()
	fg, _, err := e.Rex.Foreground(ctx, b)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := asAgent(e, fg.PID).Hook(ctx, EventSessionStart, core.Claude, Location{Block: b}, in); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = e.Depart(context.Background(), Location{Block: b}, HookInput{}) })
	rec, ok, err := e.agentAt(b)
	if err != nil || !ok {
		t.Fatalf("no record for %s: %v", b, err)
	}
	return rec
}

// The conversation moved to a new session id while its process ran, so the
// record still names the old one and SessionEnd does not match it. Restarting
// the conversation is a resume of the same agent: peers keep reaching it under
// the handle they already hold.
func TestConversationThatChangedSessionIDKeepsItsHandle(t *testing.T) {
	term := &fakeTerm{fgPID: exitedPID}
	e := realAmqEnv(t, term)
	first := startClaude(t, e, "block:a", HookInput{SessionID: "old", Source: "startup"})
	if _, err := e.Hook(context.Background(), EventSessionEnd, core.Claude, Location{Block: "block:a"}, HookInput{SessionID: "new"}); err != nil {
		t.Fatal(err)
	}

	term.fgPID = os.Getpid()
	resumed := startClaude(t, e, "block:a", HookInput{SessionID: "new", Source: "resume", TranscriptPath: transcriptOf(t, e, "old", "old", "new")})

	if resumed.Handle != first.Handle {
		t.Fatalf("handle changed: %s -> %s", first.Handle, resumed.Handle)
	}
	if !resumed.Live() || resumed.Session() != "new" {
		t.Fatalf("record does not follow the conversation: %+v", resumed)
	}

	// From here the record holds the new id, so a plain resume finds it in
	// any pane, without reading the transcript.
	depart(t, e, "block:a", "new")
	again := startClaude(t, e, "block:b", HookInput{SessionID: "new", Source: "resume"})
	if again.Handle != first.Handle {
		t.Fatalf("handle lost on a later resume: %s -> %s", first.Handle, again.Handle)
	}
}

func TestConversationThatChangedSessionIDKeepsItsHandleInANewPane(t *testing.T) {
	e := realAmqEnv(t, &fakeTerm{})
	first := startClaude(t, e, "block:a", HookInput{SessionID: "old", Source: "startup"})
	depart(t, e, "block:a", "old")

	resumed := startClaude(t, e, "block:b", HookInput{SessionID: "new", Source: "resume", TranscriptPath: transcriptOf(t, e, "old", "new")})
	if resumed.Handle != first.Handle {
		t.Fatalf("handle changed: %s -> %s", first.Handle, resumed.Handle)
	}
}

// With several ancestors recorded, the conversation is the nearest one's.
func TestNearestAncestorWinsTheHandle(t *testing.T) {
	e := realAmqEnv(t, &fakeTerm{})
	far := startClaude(t, e, "block:a", HookInput{SessionID: "far", Source: "startup"})
	depart(t, e, "block:a", "far")
	near := startClaude(t, e, "block:b", HookInput{SessionID: "near", Source: "startup"})
	depart(t, e, "block:b", "near")

	resumed := startClaude(t, e, "block:c", HookInput{SessionID: "new", Source: "resume", TranscriptPath: transcriptOf(t, e, "far", "near", "new")})
	if resumed.Handle != near.Handle || resumed.Handle == far.Handle {
		t.Fatalf("took %s; far=%s near=%s", resumed.Handle, far.Handle, near.Handle)
	}
}

// A handle is never shared, and a conversation is one identity: while the
// ancestor runs in another pane, the conversation resumed here is the same
// agent, which the incumbent keeps. This pane gets no identity of its own,
// and is told why (§3.1, §3.2).
func TestAncestorRunningElsewhereKeepsItsHandle(t *testing.T) {
	a, b := sbAgent(t), sbAgent(t)
	e := realAmqEnv(t, &fakeTerm{fgs: map[string]rex.Process{
		"block:a": {PID: a.Process.Pid, Name: "claude"},
		"block:b": {PID: b.Process.Pid, Name: "claude"},
	}})
	running := startClaude(t, e, "block:a", HookInput{SessionID: "old", Source: "startup"})

	r, err := asAgent(e, b.Process.Pid).Hook(context.Background(), EventSessionStart, core.Claude, Location{Block: "block:b"}, HookInput{SessionID: "new", Source: "resume", TranscriptPath: transcriptOf(t, e, "old", "new")})
	if err != nil {
		t.Fatal(err)
	}
	if want := "conversation new is live as " + string(running.Handle) + " in block:a; this pane has no AMQ identity until that pane closes"; r.Notice != want {
		t.Errorf("notice %q, want %q", r.Notice, want)
	}
	if other, ok, _ := e.agentAt("block:b"); ok {
		t.Fatalf("the resumed conversation's pane holds %s", other.Handle)
	}
	if now := recordOf(t, e, running.Handle); !now.Live() || now.BlockID != "block:a" || now.Session() != "old" {
		t.Fatalf("the running ancestor lost its pane or session: %+v", now)
	}
}

// The nearest ancestor is the conversation's identity even while it runs: an
// older ancestor's handle is not this agent's, and the running one keeps its
// pane.
func TestRunningNearestAncestorIsTheIdentityAndKeepsItsPane(t *testing.T) {
	near, c := sbAgent(t), sbAgent(t)
	e := realAmqEnv(t, &fakeTerm{fgs: map[string]rex.Process{
		"block:b": {PID: near.Process.Pid, Name: "claude"},
		"block:c": {PID: c.Process.Pid, Name: "claude"},
	}})
	far := startClaude(t, e, "block:a", HookInput{SessionID: "far", Source: "startup"})
	depart(t, e, "block:a", "far")
	running := startClaude(t, e, "block:b", HookInput{SessionID: "near", Source: "startup"})

	r, err := asAgent(e, c.Process.Pid).Hook(context.Background(), EventSessionStart, core.Claude, Location{Block: "block:c"}, HookInput{SessionID: "new", Source: "resume", TranscriptPath: transcriptOf(t, e, "far", "near", "new")})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(r.Notice, "is live as "+string(running.Handle)+" in block:b") {
		t.Errorf("notice %q does not name %s in block:b", r.Notice, running.Handle)
	}
	if other, ok, _ := e.agentAt("block:c"); ok {
		t.Fatalf("took %s; far=%s near=%s", other.Handle, far.Handle, running.Handle)
	}
	if rec := recordOf(t, e, far.Handle); rec.Live() {
		t.Fatalf("the older ancestor %s was taken: %+v", far.Handle, rec)
	}
}

// Entries after the session's own are not its past.
func TestEntriesAfterItsOwnAreNotAncestors(t *testing.T) {
	e := realAmqEnv(t, &fakeTerm{})
	later := startClaude(t, e, "block:a", HookInput{SessionID: "later", Source: "startup"})
	depart(t, e, "block:a", "later")

	other := startClaude(t, e, "block:b", HookInput{SessionID: "new", Source: "resume", TranscriptPath: transcriptOf(t, e, "new", "later")})
	if other.Handle == later.Handle {
		t.Fatalf("took %s from an entry after its own", later.Handle)
	}
}

// The nearest ancestor is the last one before the session's own, even if an
// older one shows up on both sides of it.
func TestNearestAncestorIsTheLastBeforeItsOwn(t *testing.T) {
	path := filepath.Join(t.TempDir(), "t.jsonl")
	body := `{"sessionId":"far"}` + "\n" + `{"sessionId":"near"}` + "\n" + `{"sessionId":"far"}` + "\n" + `{"sessionId":"near"}` + "\n" + `{"sessionId":"new"}` + "\n"
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := transcriptAncestors(path, "new")
	if err != nil || strings.Join(got, ",") != "near,far" {
		t.Fatalf("%v %v", got, err)
	}
}

// Only Claude Code copies entries this way; another kind's transcript proves
// nothing about its handle.
func TestOtherKindsDoNotReadALineage(t *testing.T) {
	e := realAmqEnv(t, &fakeTerm{})
	first := adoptIn(t, e, "block:a", "old", 0)
	depart(t, e, "block:a", "old")

	if _, err := e.Hook(context.Background(), EventSessionStart, core.Codex, Location{Block: "block:b"}, HookInput{SessionID: "new", Source: "resume", TranscriptPath: transcriptOf(t, e, "old", "new")}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = e.Depart(context.Background(), Location{Block: "block:b"}, HookInput{}) })
	next, _, _ := e.agentAt("block:b")
	if next.Handle == first.Handle {
		t.Fatalf("took %s from a transcript", first.Handle)
	}
}

// Only what the transcript proves is claimed: without an ancestor on record
// the session is new, whatever ran in the pane before.
func TestNoRecordedAncestorIsANewAgent(t *testing.T) {
	e := realAmqEnv(t, &fakeTerm{})
	cases := map[string]func(session string) json.RawMessage{
		"only its own id": func(s string) json.RawMessage { return transcriptOf(t, e, s) },
		"other ancestors": func(s string) json.RawMessage { return transcriptOf(t, e, "unrelated", s) },
		"no transcript":   func(string) json.RawMessage { return nil },
		"null transcript": func(string) json.RawMessage { return json.RawMessage("null") },
		"missing file": func(s string) json.RawMessage {
			return rawPath(t, filepath.Join(e.ClaudeDir, "projects", "-work", s+".jsonl"))
		},
		"not a path": func(string) json.RawMessage { return json.RawMessage("7") },
	}
	n := 0
	for name, transcript := range cases {
		t.Run(name, func(t *testing.T) {
			n++
			block := fmt.Sprintf("block:%d", n)
			old := fmt.Sprintf("old-%d", n)
			first := startClaude(t, e, block, HookInput{SessionID: old, Source: "startup"})
			depart(t, e, block, old)
			session := fmt.Sprintf("new-%d", n)
			next := startClaude(t, e, block, HookInput{SessionID: session, Source: "resume", TranscriptPath: transcript(session)})
			if next.Handle == first.Handle {
				t.Fatalf("inherited %s without proof", first.Handle)
			}
		})
	}
}

// An agent that crashed mid-append leaves a torn line; the entries around it
// still prove the lineage.
func TestTornTranscriptLineDoesNotHideTheAncestor(t *testing.T) {
	e := realAmqEnv(t, &fakeTerm{})
	first := startClaude(t, e, "block:a", HookInput{SessionID: "old", Source: "startup"})
	depart(t, e, "block:a", "old")

	body := `{"type":"user","sessionId":"ol` + "\n" + `{"type":"user","sessionId":"old"}` + "\n" + `{"type":"user","sessionId":"new"}`
	resumed := startClaude(t, e, "block:a", HookInput{SessionID: "new", Source: "resume", TranscriptPath: writeTranscript(t, e, "new", body)})
	if resumed.Handle != first.Handle {
		t.Fatalf("handle changed: %s -> %s", first.Handle, resumed.Handle)
	}
}
