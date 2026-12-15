package transcript

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/loaful/corex/internal/core"
)

func write(t *testing.T, path, text string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
}

// Rows as Claude Code writes them: an API error row, a tool_use, an
// errored tool_result, and ordinary text; other row types are skipped.
func TestClaudeTail(t *testing.T) {
	home := t.TempDir()
	write(t, filepath.Join(home, ".claude/projects/-Users-x--app/sid-1.jsonl"), `{"type":"attachment","uuid":"a0"}
{"type":"assistant","uuid":"u1","timestamp":"2026-11-10T02:00:00.000Z","message":{"role":"assistant","content":[{"type":"text","text":"hello"}]}}
{"type":"assistant","uuid":"u2","timestamp":"2026-11-10T02:01:00.000Z","isApiErrorMessage":true,"message":{"role":"assistant","content":[{"type":"text","text":"You've hit your 5-hour limit · resets 11:40am"}]}}
{"type":"assistant","uuid":"u3","timestamp":"2026-11-10T02:02:00.000Z","message":{"role":"assistant","content":[{"type":"tool_use","id":"toolu_1","name":"Bash","input":{}}]}}
{"type":"user","uuid":"u4","timestamp":"2026-11-10T02:03:00.000Z","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_1","is_error":true,"content":"boom"}]}}
{"type":"api-request","uuid":"a1"}
`)
	tail, ok, err := Read(context.Background(), core.HarnessDirs(home, nil), core.Claude, "sid-1", 3)
	if err != nil || !ok {
		t.Fatal(ok, err)
	}
	if len(tail.Rows) != 3 || tail.Rows[0].ID != "u2" || !tail.Rows[0].Error || tail.Rows[0].Kind != "error" {
		t.Fatalf("rows: %+v", tail.Rows)
	}
	if tail.Rows[1].Kind != "tool_call" || tail.Rows[1].ToolID != "toolu_1" || tail.Rows[2].Kind != "tool_result" || !tail.Rows[2].Error || tail.Rows[2].Text != "boom" {
		t.Fatalf("rows: %+v", tail.Rows)
	}
	if want := time.Date(2026, 11, 10, 2, 3, 0, 0, time.UTC); !tail.LastAt.Equal(want) && tail.LastAt.Before(want) {
		t.Fatalf("last at %v", tail.LastAt)
	}
	if _, ok, _ := Read(context.Background(), core.HarnessDirs(home, nil), core.Claude, "nope", 3); ok {
		t.Fatal("found a transcript that does not exist")
	}
}

// Rows as Codex writes them: tool calls and outputs keyed by call_id, agent
// messages, an error event; developer messages are skipped.
func TestCodexTail(t *testing.T) {
	home := t.TempDir()
	write(t, filepath.Join(home, ".codex/sessions/2026/11/10/rollout-2026-11-10T02-00-00-thread-1.jsonl"), `{"timestamp":"2026-11-10T02:00:00.000Z","ordinal":0,"type":"session_meta","payload":{"id":"thread-1"}}
{"timestamp":"2026-11-10T02:00:01.000Z","ordinal":1,"type":"response_item","payload":{"type":"message","role":"developer","content":[{"type":"input_text","text":"You are Codex"}]}}
{"timestamp":"2026-11-10T02:00:02.000Z","ordinal":2,"type":"response_item","payload":{"type":"custom_tool_call","call_id":"call_1","name":"exec","input":"ls"}}
{"timestamp":"2026-11-10T02:00:03.000Z","ordinal":3,"type":"response_item","payload":{"type":"custom_tool_call_output","call_id":"call_1","output":[{"type":"input_text","text":"done"}]}}
{"timestamp":"2026-11-10T02:00:04.000Z","ordinal":4,"type":"response_item","payload":{"type":"function_call","call_id":"call_2","name":"spawn","arguments":"{}"}}
{"timestamp":"2026-11-10T02:00:05.000Z","ordinal":5,"type":"event_msg","payload":{"type":"error","message":"stream disconnected"}}
`)
	tail, ok, err := Read(context.Background(), core.HarnessDirs(home, nil), core.Codex, "thread-1", 10)
	if err != nil || !ok {
		t.Fatal(ok, err)
	}
	if len(tail.Rows) != 4 {
		t.Fatalf("rows: %+v", tail.Rows)
	}
	if tail.Rows[0].Kind != "tool_call" || tail.Rows[0].ToolID != "call_1" || tail.Rows[1].Kind != "tool_result" || tail.Rows[1].Text != "done" {
		t.Fatalf("rows: %+v", tail.Rows)
	}
	if tail.Rows[2].Kind != "tool_call" || tail.Rows[2].ToolID != "call_2" || !tail.Rows[3].Error || tail.Rows[3].Text != "stream disconnected" {
		t.Fatalf("rows: %+v", tail.Rows)
	}
}

// Rows as pi writes them: an assistant stopReason error with its message, a
// tool call, an errored toolResult.
func TestPiTail(t *testing.T) {
	home := t.TempDir()
	write(t, filepath.Join(home, ".pi/agent/sessions/--Users-x--app--/2026-11-10T02-00-00-000Z_sid-9.jsonl"), `{"type":"session","id":"sid-9"}
{"type":"message","id":"m1","timestamp":"2026-11-10T02:00:00.000Z","message":{"role":"assistant","stopReason":"error","errorMessage":"Upstream stream interrupted","content":[]}}
{"type":"message","id":"m2","timestamp":"2026-11-10T02:00:01.000Z","message":{"role":"assistant","stopReason":"toolUse","content":[{"type":"toolCall","id":"tc_1","name":"bash"}]}}
{"type":"message","id":"m3","timestamp":"2026-11-10T02:00:02.000Z","message":{"role":"toolResult","toolCallId":"tc_1","isError":true,"content":[{"type":"text","text":"exit 1"}]}}
`)
	tail, ok, err := Read(context.Background(), core.HarnessDirs(home, nil), core.Pi, "sid-9", 10)
	if err != nil || !ok || len(tail.Rows) != 4 {
		t.Fatalf("%v %v %+v", ok, err, tail.Rows)
	}
	if !tail.Rows[0].Error || tail.Rows[0].Text != "Upstream stream interrupted" || tail.Rows[2].Kind != "tool_call" || tail.Rows[2].ToolID != "tc_1" || !tail.Rows[3].Error || tail.Rows[3].ToolID != "tc_1" {
		t.Fatalf("rows: %+v", tail.Rows)
	}
	if len(tail.Pending) != 0 {
		t.Fatalf("pending: %+v", tail.Pending)
	}
}

// Steps as Antigravity stores them: error_details marks an error; the
// database's modification time is the last activity.
func TestAgyTail(t *testing.T) {
	if _, err := exec.LookPath("sqlite3"); err != nil {
		t.Skip("sqlite3 not installed")
	}
	home := t.TempDir()
	db := filepath.Join(home, ".gemini/antigravity-cli/conversations/conv-1.db")
	if err := os.MkdirAll(filepath.Dir(db), 0o700); err != nil {
		t.Fatal(err)
	}
	sql := "create table steps (idx integer primary key, step_type integer, status integer, error_details blob);" +
		"insert into steps values (1, 17, 3, null), (2, 132, 7, X'1213" + hexOf("file does not exist") + "'), (3, 15, 3, null);"
	if out, err := exec.Command("sqlite3", db, sql).CombinedOutput(); err != nil {
		t.Fatalf("%v %s", err, out)
	}
	tail, ok, err := Read(context.Background(), core.HarnessDirs(home, nil), core.Agy, "conv-1", 2)
	if err != nil || !ok || len(tail.Rows) != 2 {
		t.Fatalf("%v %v %+v", ok, err, tail.Rows)
	}
	if tail.Rows[0].ID != "2" || !tail.Rows[0].Error || tail.Rows[0].Text != "step status 7 file does not exist" || tail.Rows[1].Error {
		t.Fatalf("rows: %+v", tail.Rows)
	}
	if tail.LastAt.IsZero() {
		t.Fatal("no last activity")
	}
}

func hexOf(s string) string {
	const digits = "0123456789ABCDEF"
	out := make([]byte, 0, 2*len(s))
	for i := 0; i < len(s); i++ {
		out = append(out, digits[s[i]>>4], digits[s[i]&15])
	}
	return string(out)
}

// Parallel tool calls answered out of order are both complete; a call whose
// result never came stays pending even when more rows follow than a notice
// shows.
func TestPendingCallsKeepTheirPairing(t *testing.T) {
	home := t.TempDir()
	var rows []string
	rows = append(rows, `{"type":"assistant","uuid":"u1","timestamp":"2026-11-10T01:00:00.000Z","message":{"role":"assistant","content":[{"type":"tool_use","id":"A","name":"Bash"},{"type":"tool_use","id":"B","name":"Read"}]}}`)
	rows = append(rows, `{"type":"user","uuid":"u2","timestamp":"2026-11-10T01:00:01.000Z","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"B","content":"b"},{"type":"tool_result","tool_use_id":"A","content":"a"}]}}`)
	rows = append(rows, `{"type":"assistant","uuid":"u3","timestamp":"2026-11-10T01:00:02.000Z","message":{"role":"assistant","content":[{"type":"tool_use","id":"C","name":"Bash"}]}}`)
	for i := 0; i < 12; i++ {
		rows = append(rows, `{"type":"assistant","uuid":"m`+string(rune('a'+i))+`","timestamp":"2026-11-10T01:01:00.000Z","message":{"role":"assistant","content":[{"type":"text","text":"chatter"}]}}`)
	}
	write(t, filepath.Join(home, ".claude/projects/-Users-x--app/sid-2.jsonl"), strings.Join(rows, "\n")+"\n")
	tail, ok, err := Read(context.Background(), core.HarnessDirs(home, nil), core.Claude, "sid-2", 8)
	if err != nil || !ok || len(tail.Rows) != 8 {
		t.Fatalf("%v %v %d rows", ok, err, len(tail.Rows))
	}
	if len(tail.Pending) != 1 || tail.Pending[0].ToolID != "C" {
		t.Fatalf("pending: %+v", tail.Pending)
	}
	h := core.Assess(tail, false, time.Date(2026, 11, 10, 2, 0, 0, 0, time.UTC))
	if h.Hung == nil || h.Hung.ToolID != "C" {
		t.Fatalf("hung: %+v", h.Hung)
	}
}

// An Antigravity database in WAL mode shows its activity in the -wal file;
// the main file may stay old.
func TestAgyActivityFollowsTheWAL(t *testing.T) {
	if _, err := exec.LookPath("sqlite3"); err != nil {
		t.Skip("sqlite3 not installed")
	}
	home := t.TempDir()
	db := filepath.Join(home, ".gemini/antigravity-cli/conversations/conv-2.db")
	os.MkdirAll(filepath.Dir(db), 0o700)
	if out, err := exec.Command("sqlite3", db, "pragma journal_mode=wal; create table steps (idx integer primary key, step_type integer, status integer, error_details blob); insert into steps values (1, 17, 3, null);").CombinedOutput(); err != nil {
		t.Fatalf("%v %s", err, out)
	}
	old := time.Now().Add(-2 * time.Hour)
	os.Chtimes(db, old, old)
	// The sqlite3 command checkpoints on exit; a writer that stays open
	// leaves the -wal file, which is what the reader looks at.
	if _, err := os.Stat(db + "-wal"); err != nil {
		if err := os.WriteFile(db+"-wal", nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	tail, ok, err := Read(context.Background(), core.HarnessDirs(home, nil), core.Agy, "conv-2", 2)
	if err != nil || !ok {
		t.Fatal(ok, err)
	}
	if time.Since(tail.LastAt) > time.Hour {
		t.Fatalf("activity read from the stale main file: %v", tail.LastAt)
	}
	if !tail.Rows[0].At.IsZero() {
		t.Fatal("a step row claimed a time it does not have")
	}
}

// A1: Codex writes turn-abort errors (e.g. stream disconnected: Bad Request) as
// event_msg rows of type task_complete with a non-null error object; a normal
// task_complete has error: null and yields no row.
func TestCodexTaskCompleteErrorRow(t *testing.T) {
	home := t.TempDir()
	path := filepath.Join(home, ".codex/sessions/2026/11/10/rollout-2026-11-10T02-00-00-thread-tc.jsonl")
	write(t, path, `{"timestamp":"2026-11-10T02:00:00.000Z","ordinal":1,"type":"event_msg","payload":{"type":"task_complete","turn_id":"t0","error":null}}
{"timestamp":"2026-11-10T02:00:05.000Z","ordinal":2,"type":"event_msg","payload":{"type":"task_complete","turn_id":"t1","error":{"message":"stream disconnected before completion: Codex: Bad Request"}}}
`)
	tail, ok, err := Read(context.Background(), core.HarnessDirs(home, nil), core.Codex, "thread-tc", 10)
	if err != nil || !ok {
		t.Fatalf("ok=%v err=%v", ok, err)
	}
	if len(tail.Rows) != 1 {
		t.Fatalf("want 1 row (normal task_complete skipped), got %+v", tail.Rows)
	}
	r := tail.Rows[0]
	if r.Kind != "error" || !r.Error || r.ToolID != "t1" || r.Text != "stream disconnected before completion: Codex: Bad Request" {
		t.Fatalf("unexpected row: %+v", r)
	}
}

// A2: Assess counts only turn-level harness error rows (Kind == "error") in
// h.Errors; tool_result rows with Error == true stay out of h.Errors so routine
// non-zero exit codes do not page, while still rendering with [error] in notices.
func TestAssessIgnoresToolResultErrorsButNoticesStillMarkThem(t *testing.T) {
	now := time.Date(2026, 11, 10, 2, 0, 0, 0, time.UTC)
	toolOnly := core.Tail{
		Source: "/tmp/t.jsonl",
		Rows: []core.Row{
			{ID: "1", At: now.Add(-2 * time.Second), Kind: "tool_call", ToolID: "c1", Text: "Bash(…)"},
			{ID: "2", At: now.Add(-time.Second), Kind: "tool_result", ToolID: "c1", Error: true, Text: "exit status 1"},
		},
		LastAt: now.Add(-time.Second),
	}
	if h := core.Assess(toolOnly, false, now); len(h.Errors) != 0 {
		t.Fatalf("tool_result error must not count in Assess.Errors: %+v", h.Errors)
	}
	withTurnErr := toolOnly
	withTurnErr.Rows = append(withTurnErr.Rows, core.Row{
		ID: "3", At: now, Kind: "error", Error: true, Text: "5-hour limit",
	})
	h := core.Assess(withTurnErr, false, now)
	if len(h.Errors) != 1 || h.Errors[0].ID != "3" {
		t.Fatalf("want 1 turn-level error row, got %+v", h.Errors)
	}
	peer := core.Peer{Handle: "claude-01", Kind: core.Claude}
	_, hBody := core.HealthNotice(peer, core.NoticeStalled, withTurnErr, h, nil, now)
	_, eBody := core.ErrorNotice(peer, core.NoticeTurnError, "5-hour limit", "its summoner", withTurnErr)
	for name, body := range map[string]string{"HealthNotice": hBody, "ErrorNotice": eBody} {
		if !strings.Contains(body, "tool_result [error]: exit status 1") || !strings.Contains(body, "error [error]: 5-hour limit") {
			t.Fatalf("%s missing [error] marks:\n%s", name, body)
		}
	}
}

// A2b (S2b): readAgy marks a step with error_details (e.g. step_type 132,
// status 7 "file does not exist") as Kind "tool_result" with Error=true.
// Assess returns no Errors on it, and HealthNotice still prints it with [error].
func TestAgyStepErrorIsToolResultNotTurnError(t *testing.T) {
	if _, err := exec.LookPath("sqlite3"); err != nil {
		t.Skip("sqlite3 not installed")
	}
	home := t.TempDir()
	db := filepath.Join(home, ".gemini/antigravity-cli/conversations/conv-s2b.db")
	if err := os.MkdirAll(filepath.Dir(db), 0o700); err != nil {
		t.Fatal(err)
	}
	sql := "create table steps (idx integer primary key, step_type integer, status integer, error_details blob);" +
		"insert into steps values (1, 17, 3, null), (2, 132, 7, X'1213" + hexOf("file does not exist") + "'), (3, 15, 3, null);"
	if out, err := exec.Command("sqlite3", db, sql).CombinedOutput(); err != nil {
		t.Fatalf("%v %s", err, out)
	}
	tail, ok, err := Read(context.Background(), core.HarnessDirs(home, nil), core.Agy, "conv-s2b", 3)
	if err != nil || !ok || len(tail.Rows) != 3 {
		t.Fatalf("ok=%v err=%v rows=%+v", ok, err, tail.Rows)
	}
	if tail.Rows[1].Kind != "tool_result" || !tail.Rows[1].Error || tail.Rows[1].Text != "step status 7 file does not exist" {
		t.Fatalf("want tool_result with Error=true, got %+v", tail.Rows[1])
	}
	now := time.Date(2026, 11, 10, 2, 0, 0, 0, time.UTC)
	if h := core.Assess(tail, false, now); len(h.Errors) != 0 {
		t.Fatalf("Assess must not count agy step tool_result as turn error: %+v", h.Errors)
	}
	withTurn := tail
	withTurn.Rows = append(withTurn.Rows, core.Row{ID: "99", At: now, Kind: "error", Error: true, Text: "turn failed"})
	h := core.Assess(withTurn, false, now)
	_, body := core.HealthNotice(core.Peer{Handle: "agy-01", Kind: core.Agy}, core.NoticeStalled, withTurn, h, nil, now)
	if !strings.Contains(body, "tool_result [error]: step status 7 file does not exist") {
		t.Fatalf("HealthNotice missing [error] mark for agy step:\n%s", body)
	}
}

// Claude Code's transcripts live under CLAUDE_CONFIG_DIR when it is set.
func TestReadFollowsTheClaudeConfigDir(t *testing.T) {
	tmp := t.TempDir()
	home, cfg := filepath.Join(tmp, "home"), filepath.Join(tmp, "cfg")
	write(t, filepath.Join(cfg, "projects/-x/sid-o.jsonl"), `{"type":"assistant","uuid":"u1","timestamp":"2026-11-10T02:00:00.000Z","message":{"role":"assistant","content":[{"type":"text","text":"hello"}]}}
`)
	getenv := func(k string) string {
		if k == "CLAUDE_CONFIG_DIR" {
			return cfg
		}
		return ""
	}
	if _, ok, err := Read(context.Background(), core.HarnessDirs(home, getenv), core.Claude, "sid-o", 3); err != nil || !ok {
		t.Fatalf("not found under CLAUDE_CONFIG_DIR: ok %v err %v", ok, err)
	}
	if _, ok, err := Read(context.Background(), core.HarnessDirs(home, nil), core.Claude, "sid-o", 3); err != nil || ok {
		t.Fatalf("found under the home default, where nothing is: ok %v err %v", ok, err)
	}
}

// A Codex resume directory is read from CODEX_HOME when it is set.
func TestCwdFollowsCodexHome(t *testing.T) {
	tmp := t.TempDir()
	home, codexHome := filepath.Join(tmp, "home"), filepath.Join(tmp, "codexhome")
	write(t, filepath.Join(codexHome, "sessions/2026/11/10/rollout-2026-11-10T02-00-00-t-o.jsonl"), `{"type":"session_meta","payload":{"id":"t-o","cwd":"/work/o"}}
`)
	getenv := func(k string) string {
		if k == "CODEX_HOME" {
			return codexHome
		}
		return ""
	}
	if got := Cwd(context.Background(), core.HarnessDirs(home, getenv), core.Codex, "t-o"); got != "/work/o" {
		t.Fatalf("Cwd under CODEX_HOME = %q, want /work/o", got)
	}
	if got := Cwd(context.Background(), core.HarnessDirs(home, nil), core.Codex, "t-o"); got != "" {
		t.Fatalf("Cwd under the home default = %q, want none", got)
	}
}

// Unknown directories find nothing: an empty base is never the current
// directory.
func TestReadWithUnknownDirsFindsNothing(t *testing.T) {
	cwd := t.TempDir()
	write(t, filepath.Join(cwd, "projects/x/sid.jsonl"), `{"type":"assistant","uuid":"u1","timestamp":"2026-11-10T02:00:00.000Z","message":{"role":"assistant","content":[{"type":"text","text":"hello"}]}}
`)
	t.Chdir(cwd)
	if _, ok, err := Read(context.Background(), core.Dirs{}, core.Claude, "sid", 3); ok || err != nil {
		t.Fatalf("ok %v err %v, want nothing found", ok, err)
	}
}

func write512KBClaudeTranscript(tb testing.TB, dir, session string) string {
	tb.Helper()
	p := filepath.Join(dir, ".claude", "projects", "-Users-x--app", session+".jsonl")
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		tb.Fatal(err)
	}
	var b strings.Builder
	pad := strings.Repeat("abcdefghij0123456789 ", 20)
	base := time.Date(2026, 11, 10, 2, 0, 0, 0, time.UTC)
	for i := 0; b.Len() < 600*1024; i++ {
		ts := base.Add(time.Duration(i) * time.Second).Format(time.RFC3339Nano)
		id := strings.ReplaceAll(ts, ":", "")
		b.WriteString(`{"type":"assistant","uuid":"a-` + id + `","timestamp":"` + ts + `","requestId":"req_` + id + `","cwd":"/Users/x/app","message":{"id":"msg_` + id + `","role":"assistant","model":"claude-opus-4","usage":{"input_tokens":1200,"output_tokens":340,"cache_read_input_tokens":9000},"content":[{"type":"thinking","thinking":"` + pad + `","signature":"sig1234567890"},{"type":"text","text":"running command ` + pad[:80] + `"},{"type":"tool_use","id":"toolu_` + id + `","name":"Bash","input":{"command":"go test ./...","description":"run suite","timeout":120000,"extra":"` + pad + `"}}]}}` + "\n")
		b.WriteString(`{"type":"user","uuid":"u-` + id + `","timestamp":"` + ts + `","cwd":"/Users/x/app","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_` + id + `","content":[{"type":"text","text":"ok github.com/loaful/corex/internal/transcript 0.15s ` + pad + `"}]}]}}` + "\n")
	}
	if err := os.WriteFile(p, []byte(b.String()), 0o600); err != nil {
		tb.Fatal(err)
	}
	return p
}

func BenchmarkReadPath512KB(b *testing.B) {
	home := b.TempDir()
	path := write512KBClaudeTranscript(b, home, "bench-sid")
	ctx := context.Background()
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		tail, ok, err := ReadPath(ctx, path, core.Claude, core.TailRows)
		if err != nil || !ok || len(tail.Rows) != core.TailRows {
			b.Fatalf("ReadPath: ok=%v err=%v rows=%d", ok, err, len(tail.Rows))
		}
	}
}

func BenchmarkCacheReadUnchanged(b *testing.B) {
	home := b.TempDir()
	write512KBClaudeTranscript(b, home, "bench-sid")
	dirs := core.HarnessDirs(home, nil)
	cache := NewCache()
	ctx := context.Background()
	// Warm the cache.
	if tail, ok, err := cache.Read(ctx, dirs, core.Claude, "bench-sid", core.TailRows); err != nil || !ok || len(tail.Rows) != core.TailRows {
		b.Fatalf("warm cache.Read: ok=%v err=%v rows=%d", ok, err, len(tail.Rows))
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		tail, ok, err := cache.Read(ctx, dirs, core.Claude, "bench-sid", core.TailRows)
		if err != nil || !ok || len(tail.Rows) != core.TailRows {
			b.Fatalf("cache.Read: ok=%v err=%v rows=%d", ok, err, len(tail.Rows))
		}
	}
}

func TestClaudeDecodeParity(t *testing.T) {
	home := t.TempDir()
	path := filepath.Join(home, ".claude/projects/-Users-x--app/sid-parity.jsonl")
	write(t, path, strings.Join([]string{
		// User string content.
		`{"type":"user","uuid":"u1","timestamp":"2026-11-10T02:00:00.000Z","message":{"role":"user","content":"please check"}}`,
		// Assistant with non-whitespace text AND tool_use: emits message before tool_call.
		`{"type":"assistant","uuid":"a1","timestamp":"2026-11-10T02:00:01.000Z","message":{"role":"assistant","content":[{"type":"thinking","thinking":"secret"},{"type":"text","text":"running"},{"type":"tool_use","id":"t1","name":"Bash","input":{"cmd":"ls"}}]}}`,
		// Assistant with whitespace-only text AND tool_use: omits message, emits only tool_call.
		`{"type":"assistant","uuid":"a2","timestamp":"2026-11-10T02:00:02.000Z","message":{"role":"assistant","content":[{"type":"text","text":"   \n\t "},{"type":"tool_use","id":"t2","name":"Read","input":{"path":"a.go"}}]}}`,
		// User with text AND tool_result: user lines with tool blocks omit the message row.
		`{"type":"user","uuid":"u2","timestamp":"2026-11-10T02:00:03.000Z","message":{"role":"user","content":[{"type":"text","text":"ignored"},{"type":"tool_result","tool_use_id":"t1","content":[{"type":"text","text":"ok"},{"type":"output_text","text":"done"}]}]}}`,
		// API error message.
		`{"type":"assistant","uuid":"a3","timestamp":"2026-11-10T02:00:04.000Z","isApiErrorMessage":true,"message":{"role":"assistant","content":"rate limited"}}`,
	}, "\n")+"\n")

	tail, ok, err := ReadPath(context.Background(), path, core.Claude, 10)
	if err != nil || !ok {
		t.Fatalf("ok=%v err=%v", ok, err)
	}
	wantRows := []core.Row{
		{ID: "u1", At: when("2026-11-10T02:00:00.000Z"), Kind: "message", Text: "please check"},
		{ID: "a1", At: when("2026-11-10T02:00:01.000Z"), Kind: "message", Text: "running"},
		{ID: "a1/t1", At: when("2026-11-10T02:00:01.000Z"), Kind: "tool_call", Text: "Bash(…)", ToolID: "t1"},
		{ID: "a2/t2", At: when("2026-11-10T02:00:02.000Z"), Kind: "tool_call", Text: "Read(…)", ToolID: "t2"},
		{ID: "u2/t1", At: when("2026-11-10T02:00:03.000Z"), Kind: "tool_result", Text: "ok done", ToolID: "t1"},
		{ID: "a3", At: when("2026-11-10T02:00:04.000Z"), Kind: "error", Text: "rate limited", Error: true},
	}
	if !reflect.DeepEqual(tail.Rows, wantRows) {
		t.Fatalf("rows mismatch:\ngot:  %+v\nwant: %+v", tail.Rows, wantRows)
	}
	wantPending := []core.Row{
		{ID: "a2/t2", At: when("2026-11-10T02:00:02.000Z"), Kind: "tool_call", Text: "Read(…)", ToolID: "t2"},
	}
	if !reflect.DeepEqual(tail.Pending, wantPending) {
		t.Fatalf("pending mismatch:\ngot:  %+v\nwant: %+v", tail.Pending, wantPending)
	}
}

func TestCodexDecodeParity(t *testing.T) {
	home := t.TempDir()
	path := filepath.Join(home, ".codex/sessions/2026/11/10/rollout-2026-11-10T02-00-00-thread-p.jsonl")
	write(t, path, strings.Join([]string{
		// Numeric ordinal 0 and string ordinal, plus text fallback when content is empty.
		`{"timestamp":"2026-11-10T02:00:00.000Z","ordinal":0,"type":"response_item","payload":{"type":"agent_message","role":"assistant","text":"fallback text"}}`,
		`{"timestamp":"2026-11-10T02:00:01.000Z","ordinal":"ord-1","type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"hi"}]}}`,
		`{"timestamp":"2026-11-10T02:00:02.000Z","ordinal":2,"type":"response_item","payload":{"type":"message","role":"system","content":[{"type":"input_text","text":"skip"}]}}`,
		`{"timestamp":"2026-11-10T02:00:03.000Z","ordinal":3,"type":"response_item","payload":{"type":"function_call","call_id":"c1","name":"shell","arguments":"{\"cmd\":\"pwd\"}"}}`,
		`{"timestamp":"2026-11-10T02:00:04.000Z","ordinal":4,"type":"response_item","payload":{"type":"function_call","call_id":"c2","name":"read","arguments":"{}"}}`,
		`{"timestamp":"2026-11-10T02:00:05.000Z","ordinal":5,"type":"response_item","payload":{"type":"function_call_output","call_id":"c1","output":"ok"}}`,
		`{"timestamp":"2026-11-10T02:00:06.000Z","ordinal":6,"type":"event_msg","payload":{"type":"error","turn_id":"turn-1","message":"boom"}}`,
	}, "\n")+"\n")

	tail, ok, err := ReadPath(context.Background(), path, core.Codex, 3)
	if err != nil || !ok {
		t.Fatalf("ok=%v err=%v", ok, err)
	}
	wantRows := []core.Row{
		{ID: "4", At: when("2026-11-10T02:00:04.000Z"), Kind: "tool_call", Text: "read(…)", ToolID: "c2"},
		{ID: "5", At: when("2026-11-10T02:00:05.000Z"), Kind: "tool_result", Text: "ok", ToolID: "c1"},
		{ID: "6", At: when("2026-11-10T02:00:06.000Z"), Kind: "error", Text: "boom", Error: true, ToolID: "turn-1"},
	}
	if !reflect.DeepEqual(tail.Rows, wantRows) {
		t.Fatalf("rows mismatch:\ngot:  %+v\nwant: %+v", tail.Rows, wantRows)
	}
	// Check all rows with larger k to verify ordinal 0 and string ordinal "ord-1".
	full, ok, err := ReadPath(context.Background(), path, core.Codex, 10)
	if err != nil || !ok || len(full.Rows) != 6 {
		t.Fatalf("full: ok=%v err=%v rows=%+v", ok, err, full.Rows)
	}
	if full.Rows[0].ID != "0" || full.Rows[0].Text != "fallback text" || full.Rows[1].ID != "ord-1" || full.Rows[1].Text != "hi" {
		t.Fatalf("unexpected first rows: %+v", full.Rows[:2])
	}
	if len(tail.Pending) != 1 || tail.Pending[0].ToolID != "c2" {
		t.Fatalf("pending=%+v, want c2", tail.Pending)
	}
}

func TestPiDecodeParityAndPendingOutsideK(t *testing.T) {
	home := t.TempDir()
	path := filepath.Join(home, ".pi/agent/sessions/--app--/2026-11-10T02-00-00-000Z_sid-pi.jsonl")
	write(t, path, strings.Join([]string{
		`{"type":"message","id":"m0","timestamp":"2026-11-10T02:00:00.000Z","message":{"role":"assistant","content":[{"type":"text","text":"starting"},{"type":"toolCall","id":"tc_hang","name":"bash","arguments":{"cmd":"sleep 999"}}]}}`,
		`{"type":"message","id":"m1","timestamp":"2026-11-10T02:00:01.000Z","message":{"role":"user","content":"still there?"}}`,
		`{"type":"message","id":"m2","timestamp":"2026-11-10T02:00:02.000Z","message":{"role":"assistant","stopReason":"error","errorMessage":"timeout","content":[{"type":"text","text":"partial"}]}}`,
	}, "\n")+"\n")

	tail, ok, err := ReadPath(context.Background(), path, core.Pi, 2)
	if err != nil || !ok {
		t.Fatalf("ok=%v err=%v", ok, err)
	}
	wantRows := []core.Row{
		{ID: "m1", At: when("2026-11-10T02:00:01.000Z"), Kind: "message", Text: "still there?"},
		{ID: "m2", At: when("2026-11-10T02:00:02.000Z"), Kind: "error", Text: "partial timeout", Error: true},
	}
	if !reflect.DeepEqual(tail.Rows, wantRows) {
		t.Fatalf("rows mismatch:\ngot:  %+v\nwant: %+v", tail.Rows, wantRows)
	}
	if len(tail.Pending) != 1 || tail.Pending[0].ToolID != "tc_hang" || tail.Pending[0].ID != "m0/tc_hang" {
		t.Fatalf("pending=%+v, want tc_hang", tail.Pending)
	}
}

func TestPartialFirstLineSkippedAboveTailBytes(t *testing.T) {
	home := t.TempDir()
	path := filepath.Join(home, ".claude/projects/-Users-x--app/sid-big.jsonl")
	var b strings.Builder
	// Write > tailBytes so ReadPath seeks into the middle of a line.
	pad := strings.Repeat("x", 1024)
	for i := 0; b.Len() < tailBytes+16*1024; i++ {
		b.WriteString(`{"type":"assistant","uuid":"old-` + strconv.Itoa(i) + `","timestamp":"2026-11-10T01:00:00.000Z","message":{"role":"assistant","content":[{"type":"text","text":"` + pad + `"}]}}` + "\n")
	}
	b.WriteString(`{"type":"assistant","uuid":"final-1","timestamp":"2026-11-10T02:00:00.000Z","message":{"role":"assistant","content":[{"type":"tool_use","id":"hang_1","name":"Bash","input":{}}]}}` + "\n")
	b.WriteString(`{"type":"assistant","uuid":"final-2","timestamp":"2026-11-10T02:00:01.000Z","message":{"role":"assistant","content":[{"type":"text","text":"last line"}]}}` + "\n")
	write(t, path, b.String())

	tail, ok, err := ReadPath(context.Background(), path, core.Claude, 2)
	if err != nil || !ok {
		t.Fatalf("ok=%v err=%v", ok, err)
	}
	if len(tail.Rows) != 2 || tail.Rows[0].ID != "final-1/hang_1" || tail.Rows[1].ID != "final-2" || tail.Rows[1].Text != "last line" {
		t.Fatalf("unexpected tail rows: %+v", tail.Rows)
	}
	if len(tail.Pending) != 1 || tail.Pending[0].ToolID != "hang_1" {
		t.Fatalf("pending=%+v, want hang_1", tail.Pending)
	}
}

func TestCacheHitClonesAndInvalidatesOnAppendAndReplace(t *testing.T) {
	home := t.TempDir()
	dirs := core.HarnessDirs(home, nil)
	p1 := filepath.Join(home, ".claude/projects/-Users-x--app/sid-c.jsonl")
	line1 := `{"type":"assistant","uuid":"u1","timestamp":"2026-11-10T02:00:00.000Z","message":{"role":"assistant","content":[{"type":"tool_use","id":"tc1","name":"Bash","input":{}}]}}` + "\n"
	write(t, p1, line1)

	cache := NewCache()
	ctx := context.Background()

	t1, ok, err := cache.Read(ctx, dirs, core.Claude, "sid-c", core.TailRows)
	if err != nil || !ok || len(t1.Rows) != 1 || len(t1.Pending) != 1 {
		t.Fatalf("first read: ok=%v err=%v tail=%+v", ok, err, t1)
	}
	// Mutate returned slices; cached copy must remain untouched.
	t1.Rows[0].Text = "mutated"
	t1.Pending[0].ToolID = "mutated"

	t2, ok, err := cache.Read(ctx, dirs, core.Claude, "sid-c", core.TailRows)
	if err != nil || !ok {
		t.Fatalf("cached read: ok=%v err=%v", ok, err)
	}
	if t2.Rows[0].Text != "Bash(…)" || t2.Pending[0].ToolID != "tc1" {
		t.Fatalf("cache returned uncloned slices: rows=%+v pending=%+v", t2.Rows, t2.Pending)
	}

	// Append a tool_result: size/mtime change invalidates cache.
	line2 := `{"type":"user","uuid":"u2","timestamp":"2026-11-10T02:00:05.000Z","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"tc1","content":"done"}]}}` + "\n"
	write(t, p1, line1+line2)
	future := time.Now().Add(2 * time.Second)
	_ = os.Chtimes(p1, future, future)

	t3, ok, err := cache.Read(ctx, dirs, core.Claude, "sid-c", core.TailRows)
	if err != nil || !ok || len(t3.Rows) != 2 || len(t3.Pending) != 0 {
		t.Fatalf("after append: ok=%v err=%v tail=%+v", ok, err, t3)
	}

	// Delete old file and place a replacement in another matching project directory:
	// os.Stat fails, path cache evicts, and re-globbing finds the replacement.
	if err := os.Remove(p1); err != nil {
		t.Fatal(err)
	}
	p2 := filepath.Join(home, ".claude/projects/-Users-x--other/sid-c.jsonl")
	write(t, p2, `{"type":"assistant","uuid":"u9","timestamp":"2026-11-10T02:05:00.000Z","message":{"role":"assistant","content":[{"type":"text","text":"replaced"}]}}`+"\n")

	t4, ok, err := cache.Read(ctx, dirs, core.Claude, "sid-c", core.TailRows)
	if err != nil || !ok {
		t.Fatalf("after replacement: ok=%v err=%v", ok, err)
	}
	if t4.Source != p2 || len(t4.Rows) != 1 || t4.Rows[0].Text != "replaced" {
		t.Fatalf("after replacement: unexpected tail %+v", t4)
	}
}

func TestCacheInvalidatesAgyOnWALUpdate(t *testing.T) {
	if _, err := exec.LookPath("sqlite3"); err != nil {
		t.Skip("sqlite3 not installed")
	}
	home := t.TempDir()
	dirs := core.HarnessDirs(home, nil)
	db := filepath.Join(home, ".gemini/antigravity-cli/conversations/conv-cache.db")
	if err := os.MkdirAll(filepath.Dir(db), 0o700); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("sqlite3", db, "pragma journal_mode=wal; create table steps (idx integer primary key, step_type integer, status integer, error_details blob); insert into steps values (1, 17, 3, null);").CombinedOutput(); err != nil {
		t.Fatalf("%v %s", err, out)
	}
	old := time.Now().Add(-2 * time.Hour).Truncate(time.Second)
	if err := os.Chtimes(db, old, old); err != nil {
		t.Fatal(err)
	}
	wal := db + "-wal"
	if err := os.WriteFile(wal, []byte("wal-1"), 0o600); err != nil {
		t.Fatal(err)
	}
	t1Time := old.Add(10 * time.Minute)
	if err := os.Chtimes(wal, t1Time, t1Time); err != nil {
		t.Fatal(err)
	}

	cache := NewCache()
	ctx := context.Background()
	first, ok, err := cache.Read(ctx, dirs, core.Agy, "conv-cache", 4)
	if err != nil || !ok {
		t.Fatalf("first agy read: ok=%v err=%v", ok, err)
	}
	if !first.LastAt.Equal(t1Time) {
		t.Fatalf("first LastAt=%v, want %v", first.LastAt, t1Time)
	}

	// Update only -wal (main db stays untouched): cache must invalidate and observe newer LastAt.
	if err := os.WriteFile(wal, []byte("wal-2-updated"), 0o600); err != nil {
		t.Fatal(err)
	}
	t2Time := old.Add(20 * time.Minute)
	if err := os.Chtimes(wal, t2Time, t2Time); err != nil {
		t.Fatal(err)
	}

	second, ok, err := cache.Read(ctx, dirs, core.Agy, "conv-cache", 4)
	if err != nil || !ok {
		t.Fatalf("second agy read: ok=%v err=%v", ok, err)
	}
	if !second.LastAt.Equal(t2Time) {
		t.Fatalf("second LastAt=%v, want %v after -wal update", second.LastAt, t2Time)
	}
}

func TestCacheBoundsSizeAndConcurrentReads(t *testing.T) {
	home := t.TempDir()
	dirs := core.HarnessDirs(home, nil)
	cache := &Cache{maxEntries: 4}
	ctx := context.Background()

	for i := 0; i < 10; i++ {
		sid := "sid-" + strconv.Itoa(i)
		write(t, filepath.Join(home, ".claude/projects/-x", sid+".jsonl"),
			`{"type":"assistant","uuid":"u1","timestamp":"2026-11-10T02:00:00.000Z","message":{"role":"assistant","content":[{"type":"text","text":"hello"}]}}`+"\n")
		if _, ok, err := cache.Read(ctx, dirs, core.Claude, sid, core.TailRows); err != nil || !ok {
			t.Fatalf("read %s: ok=%v err=%v", sid, ok, err)
		}
	}
	cache.mu.Lock()
	pathsLen, tailsLen := len(cache.paths), len(cache.tails)
	cache.mu.Unlock()
	if pathsLen > 4 || tailsLen > 4 {
		t.Fatalf("cache exceeded bound: paths=%d tails=%d want <= 4", pathsLen, tailsLen)
	}

	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < 20; i++ {
				sid := "sid-" + strconv.Itoa((id+i)%10)
				if _, ok, err := cache.Read(ctx, dirs, core.Claude, sid, core.TailRows); err != nil || !ok {
					t.Errorf("concurrent read %s: ok=%v err=%v", sid, ok, err)
				}
			}
		}(g)
	}
	wg.Wait()
}

