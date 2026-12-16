package out

import (
	"bytes"
	"encoding/json"
	"fmt"
	"github.com/loaful/corex/internal/fault"
	"strings"
	"sync"
	"testing"
)

func TestTraceIDAndRedactUseCorexEnvVarsWithoutLegacyFallback(t *testing.T) {
	env := map[string]string{
		"REX_AMQ_ADAPTER_TRACE_ID": "legacy-trace",
	}
	if got := TraceID(func(k string) string { return env[k] }); got != "" {
		t.Fatalf("TraceID read legacy REX_AMQ_ADAPTER_TRACE_ID: got %q", got)
	}
	env["AGENT_TRACE_ID"] = "agent-trace"
	if got := TraceID(func(k string) string { return env[k] }); got != "agent-trace" {
		t.Fatalf("TraceID fallback = %q, want agent-trace", got)
	}
	env["COREX_TRACE_ID"] = "corex-trace"
	if got := TraceID(func(k string) string { return env[k] }); got != "corex-trace" {
		t.Fatalf("TraceID = %q, want corex-trace", got)
	}

	redacted := Redact("COREX_SUMMON=secret-tok-123 corex_summon:other-tok other=ok")
	if strings.Contains(redacted, "secret-tok-123") || strings.Contains(redacted, "other-tok") || !strings.Contains(redacted, "COREX_SUMMON=<redacted>") || !strings.Contains(redacted, "corex_summon:<redacted>") {
		t.Fatalf("Redact did not hide COREX_SUMMON: %q", redacted)
	}
}

func emitHuman(data any, fieldOrder []string) (int, string, string) {
	var stdout, stderr bytes.Buffer
	p := Printer{
		Streams: Streams{Stdout: &stdout, Stderr: &stderr},
		Mode:    Human,
		Verb:    "test cmd",
	}
	code := p.Emit(Response{Data: data, FieldOrder: fieldOrder})
	return code, stdout.String(), stderr.String()
}

func TestGenericTextRendererListTableAndFieldOrder(t *testing.T) {
	data := map[string]any{
		"items": []map[string]any{
			{"handle": "pi-01", "state": "live", "unread": 3, "meta": map[string]any{"role": "lead"}},
			{"handle": "codex-02", "state": "departed", "unread": 0},
		},
		"total":     2,
		"truncated": false,
	}

	code, got, stderr := emitHuman(data, []string{"handle", "state", "unread"})
	if code != 0 || stderr != "" {
		t.Fatalf("exit %d stderr=%q", code, stderr)
	}
	if strings.ContainsAny(got, "{}") {
		t.Fatalf("unexpected JSON braces in table output:\n%s", got)
	}
	lines := strings.Split(strings.TrimSpace(got), "\n")
	if len(lines) != 3 {
		t.Fatalf("want 3 lines (header + 2 rows), got %d:\n%s", len(lines), got)
	}
	if hdr := strings.Fields(lines[0]); strings.Join(hdr, ",") != "HANDLE,STATE,UNREAD" {
		t.Errorf("header = %v, want [HANDLE STATE UNREAD]", hdr)
	}
	if r1 := strings.Fields(lines[1]); strings.Join(r1, ",") != "pi-01,live,3" {
		t.Errorf("row 1 = %v, want [pi-01 live 3]", r1)
	}
	if r2 := strings.Fields(lines[2]); strings.Join(r2, ",") != "codex-02,departed,0" {
		t.Errorf("row 2 = %v, want [codex-02 departed 0]", r2)
	}

	// Reversed field order plus nested object column renders k=v with no braces.
	_, got2, _ := emitHuman(data, []string{"unread", "meta", "handle"})
	if strings.ContainsAny(got2, "{}") {
		t.Fatalf("nested cell emitted JSON braces:\n%s", got2)
	}
	lines2 := strings.Split(strings.TrimSpace(got2), "\n")
	if hdr := strings.Fields(lines2[0]); strings.Join(hdr, ",") != "UNREAD,META,HANDLE" {
		t.Errorf("reversed header = %v, want [UNREAD META HANDLE]", hdr)
	}
	if !strings.Contains(lines2[1], "role=lead") {
		t.Errorf("row 1 missing role=lead: %q", lines2[1])
	}
	if !strings.Contains(lines2[2], "-") {
		t.Errorf("row 2 missing '-' placeholder for absent meta: %q", lines2[2])
	}
}

func TestGenericTextRendererEmptyListAndTruncationFooter(t *testing.T) {
	empty := map[string]any{"items": []any{}, "total": 0, "truncated": false}
	code, got, stderr := emitHuman(empty, nil)
	if code != 0 || stderr != "" {
		t.Fatalf("exit %d stderr=%q", code, stderr)
	}
	if strings.TrimSpace(got) != "No items." {
		t.Fatalf("empty list output = %q, want %q", got, "No items.\n")
	}

	trunc := map[string]any{
		"items":       []map[string]any{{"id": "m-1", "count": 1000000}},
		"total":       5,
		"truncated":   true,
		"next_cursor": "cur-abc",
	}
	_, gotTrunc, _ := emitHuman(trunc, nil)
	for _, want := range []string{"ID", "COUNT", "m-1", "1000000", "Showing 1 of 5 items (truncated); next cursor: cur-abc"} {
		if !strings.Contains(gotTrunc, want) {
			t.Errorf("truncated output missing %q:\n%s", want, gotTrunc)
		}
	}
}

func TestGenericTextRendererObjectUnescapedAndSanitized(t *testing.T) {
	type nested struct {
		Rule string `json:"rule"`
		Note string `json:"note"`
	}
	type payload struct {
		Target  string   `json:"target"`
		Hint    string   `json:"hint"`
		Details nested   `json:"details"`
		Tags    []string `json:"tags"`
	}
	p := payload{
		Target:  "alpha & <dir>",
		Hint:    "see <state>/logs \x1b[31mred\u202ebidi",
		Details: nested{Rule: "r1", Note: "ok"},
		Tags:    []string{"a", "b"},
	}
	code, got, stderr := emitHuman(p, nil)
	if code != 0 || stderr != "" {
		t.Fatalf("exit %d stderr=%q", code, stderr)
	}
	for _, bad := range []string{`\u003c`, `\u003e`, `\u0026`, "{", "}", "\x1b", "\u202e"} {
		if strings.Contains(got, bad) {
			t.Errorf("object output contains forbidden %q:\n%s", bad, got)
		}
	}
	for _, want := range []string{
		"target:", "alpha & <dir>",
		"hint:", "see <state>/logs \\u001b[31mred\\u202ebidi",
		"details:", "rule:", "r1", "note:", "ok",
		"tags:", "a, b",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("object output missing %q:\n%s", want, got)
		}
	}

	// FieldOrder on an object preserves exact requested order and uses '-' for missing keys.
	_, proj, _ := emitHuman(p, []string{"hint", "missing_key", "target"})
	lines := strings.Split(strings.TrimSpace(proj), "\n")
	if len(lines) != 3 {
		t.Fatalf("projected object want 3 lines, got %d:\n%s", len(lines), proj)
	}
	if !strings.HasPrefix(lines[0], "hint:") || !strings.HasPrefix(lines[1], "missing_key:") || !strings.HasPrefix(lines[2], "target:") {
		t.Errorf("projected object wrong key order:\n%s", proj)
	}
}

// A list wrapper's own keys stay visible around the table: the cursor on a
// page that is not truncated, and any other key (hub list's config path).
func TestGenericTextRendererKeepsListMetadata(t *testing.T) {
	last := map[string]any{"hub": "/h", "items": []map[string]any{{"seq": 2}}, "next_since": 2, "truncated": false}
	_, got, _ := emitHuman(last, nil)
	for _, want := range []string{"SEQ", "hub:", "/h", "next since: 2"} {
		if !strings.Contains(got, want) {
			t.Errorf("last page missing %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, "truncated") {
		t.Errorf("last page claims truncation:\n%s", got)
	}
	empty := map[string]any{"items": []any{}, "next_since": 7, "config": "/c/config.toml", "truncated": false}
	_, got, _ = emitHuman(empty, nil)
	for _, want := range []string{"No items.", "config:", "/c/config.toml", "next since: 7"} {
		if !strings.Contains(got, want) {
			t.Errorf("empty page missing %q:\n%s", want, got)
		}
	}
	// --fields projects the items only: the wrapper's other keys and the
	// cursor stay.
	_, got, _ = emitHuman(last, []string{"seq"})
	if !strings.Contains(got, "hub:") || !strings.Contains(got, "next since: 2") {
		t.Errorf("projected page:\n%s", got)
	}
}

// A multi-line string in an object keeps its lines, indented under its key,
// each line still made visible.
func TestGenericTextRendererMultiLineValue(t *testing.T) {
	type doc struct {
		ID   string `json:"id"`
		Body string `json:"body"`
		Next string `json:"next"`
	}
	_, got, _ := emitHuman(doc{ID: "m-1", Body: "first line\nsecond \x1b[31mline\n", Next: "x"}, nil)
	want := "id:  m-1\nbody:\n  first line\n  second \\u001b[31mline\nnext:  x\n"
	if got != want {
		t.Errorf("multi-line object:\n got %q\nwant %q", got, want)
	}
}

// A list whose items hold a multi-line value prints each item as a block,
// so a body's lines survive; a list of one-line values stays a table.
func TestGenericTextRendererMultiLineItems(t *testing.T) {
	page := map[string]any{"items": []map[string]any{
		{"seq": 1, "body": "## Review queue\n\n- one\n- two"},
		{"seq": 2, "body": "## Review queue - one - two"},
	}, "next_since": 2, "truncated": false}
	_, got, _ := emitHuman(page, nil)
	want := "body:\n  ## Review queue\n  \n  - one\n  - two\nseq:  1\n\nbody:  ## Review queue - one - two\nseq:   2\n\nnext since: 2\n"
	if got != want {
		t.Errorf("multi-line items:\n got %q\nwant %q", got, want)
	}
	_, got, _ = emitHuman(map[string]any{"items": []map[string]any{{"seq": 1, "body": "one line\n"}}}, nil)
	if !strings.HasPrefix(got, "BODY") {
		t.Errorf("a trailing newline made a block:\n%s", got)
	}
}

func TestMachineModeEnvelopeUnchanged(t *testing.T) {
	var stdout, stderr bytes.Buffer
	p := Printer{
		Streams: Streams{Stdout: &stdout, Stderr: &stderr},
		Mode:    Machine,
		Verb:    "hub list",
		TraceID: "trace-1",
	}
	code := p.Emit(Response{
		Data:       map[string]any{"items": []any{}, "note": "<dir> & ok"},
		FieldOrder: []string{"note"},
	})
	if code != 0 || stderr.Len() != 0 {
		t.Fatalf("machine mode: code=%d stderr=%q", code, stderr.String())
	}
	raw := stdout.String()
	if strings.Contains(raw, `\u003c`) || strings.Contains(raw, `\u0026`) {
		t.Errorf("machine mode HTML-escaped output: %s", raw)
	}
	var env struct {
		OK   bool           `json:"ok"`
		V    int            `json:"v"`
		Data map[string]any `json:"data"`
		Meta Meta           `json:"meta"`
	}
	if err := json.Unmarshal([]byte(raw), &env); err != nil {
		t.Fatalf("machine mode invalid JSON: %v\n%s", err, raw)
	}
	if !env.OK || env.V != Version || env.Meta.Verb != "hub list" || env.Meta.TraceID != "trace-1" || env.Data["note"] != "<dir> & ok" {
		t.Fatalf("unexpected machine envelope: %+v", env)
	}
}

func TestGenericTextRendererNonObjectSlicesSanitized(t *testing.T) {
	// Pure string slice with ANSI escapes, bidi controls, newlines, tabs, CR,
	// empty string, and literal angle brackets/ampersands.
	strSlice := []string{
		"hello <world> & \x1b[31mred\u202ebidi",
		"line1\nline2\tcol\rret",
		"",
	}
	code, got, stderr := emitHuman(strSlice, nil)
	if code != 0 || stderr != "" {
		t.Fatalf("exit %d stderr=%q", code, stderr)
	}
	for _, bad := range []string{"\x1b", "\u202e", "\r", "\t", `\u003c`, `\u003e`, `\u0026`} {
		if strings.Contains(got, bad) {
			t.Errorf("string slice output contains forbidden %q:\n%q", bad, got)
		}
	}
	lines := strings.Split(strings.TrimSuffix(got, "\n"), "\n")
	if len(lines) != 3 {
		t.Fatalf("string slice want 3 single-line items, got %d:\n%q", len(lines), got)
	}
	if lines[0] != `hello <world> & \u001b[31mred\u202ebidi` {
		t.Errorf("line 0 = %q, want visible-escaped single line", lines[0])
	}
	if lines[1] != `line1 line2 col\u000dret` {
		t.Errorf("line 1 = %q, want collapsed single line", lines[1])
	}
	if lines[2] != "-" {
		t.Errorf("line 2 = %q, want '-'", lines[2])
	}

	// Mixed slice containing scalars, nil, nested slice, and nested map.
	mixed := map[string]any{
		"items": []any{
			"plain\x1b[32mok\nnext",
			nil,
			42,
			[]any{"a\n1", "b\t\x1b[1m"},
			map[string]any{"k\x1b": "v\n2\u202e"},
		},
		"total":     5,
		"truncated": false,
	}
	code, gotMixed, stderr := emitHuman(mixed, nil)
	if code != 0 || stderr != "" {
		t.Fatalf("exit %d stderr=%q", code, stderr)
	}
	for _, bad := range []string{"\x1b", "\u202e", "\t", "{", "}"} {
		if strings.Contains(gotMixed, bad) {
			t.Errorf("mixed slice output contains forbidden %q:\n%q", bad, gotMixed)
		}
	}
	mixedLines := strings.Split(strings.TrimSuffix(gotMixed, "\n"), "\n")
	if len(mixedLines) != 5 {
		t.Fatalf("mixed slice want 5 single-line items, got %d:\n%q", len(mixedLines), gotMixed)
	}
	wantMixed := []string{
		`plain\u001b[32mok next`,
		`-`,
		`42`,
		`a 1, b \u001b[1m`,
		`k\u001b=v 2\u202e`,
	}
	for i, want := range wantMixed {
		if mixedLines[i] != want {
			t.Errorf("mixed line %d = %q, want %q", i, mixedLines[i], want)
		}
	}
}

func TestGenericTextRendererListDryRun(t *testing.T) {
	// Empty list with dry_run: true (both default and with FieldOrder).
	emptyDry := map[string]any{"items": []any{}, "total": 0, "truncated": false, "dry_run": true}
	for _, fields := range [][]string{nil, {"dir", "status"}} {
		code, got, stderr := emitHuman(emptyDry, fields)
		if code != 0 || stderr != "" {
			t.Fatalf("empty dry-run (fields=%v): exit %d stderr=%q", fields, code, stderr)
		}
		if got != "No items (dry run).\n" {
			t.Errorf("empty dry-run (fields=%v) = %q, want %q", fields, got, "No items (dry run).\n")
		}
	}

	// Non-empty list with dry_run: true (default rendering).
	nonEmptyDry := map[string]any{
		"items": []map[string]any{
			{"dir": "/tmp/a", "status": "would_grant"},
		},
		"total":     1,
		"truncated": false,
		"dry_run":   true,
	}
	code, got, stderr := emitHuman(nonEmptyDry, nil)
	if code != 0 || stderr != "" {
		t.Fatalf("non-empty dry-run: exit %d stderr=%q", code, stderr)
	}
	if !strings.HasSuffix(got, "\n\n(dry run)\n") {
		t.Errorf("non-empty dry-run missing '(dry run)' footer:\n%q", got)
	}

	// Non-empty list with dry_run: true AND explicit --fields projection.
	code, gotProj, stderr := emitHuman(nonEmptyDry, []string{"status", "dir"})
	if code != 0 || stderr != "" {
		t.Fatalf("projected dry-run: exit %d stderr=%q", code, stderr)
	}
	lines := strings.Split(strings.TrimSpace(gotProj), "\n")
	if len(lines) < 3 {
		t.Fatalf("projected dry-run too few lines:\n%s", gotProj)
	}
	if hdr := strings.Fields(lines[0]); strings.Join(hdr, ",") != "STATUS,DIR" {
		t.Errorf("projected dry-run header = %v, want [STATUS DIR]", hdr)
	}
	if !strings.HasSuffix(gotProj, "\n\n(dry run)\n") {
		t.Errorf("projected dry-run missing '(dry run)' footer:\n%q", gotProj)
	}

	// Truncated + next_since + dry_run: true preserves both footers.
	truncDry := map[string]any{
		"items":      []map[string]any{{"id": "m-1"}},
		"total":      3,
		"truncated":  true,
		"next_since": 42,
		"dry_run":    true,
	}
	_, gotTruncDry, _ := emitHuman(truncDry, nil)
	for _, want := range []string{"Showing 1 of 3 items (truncated); next since: 42", "\n(dry run)\n"} {
		if !strings.Contains(gotTruncDry, want) {
			t.Errorf("truncated dry-run missing %q:\n%q", want, gotTruncDry)
		}
	}

	// Machine mode remains unchanged for dry_run list payloads.
	var stdout, errBuf bytes.Buffer
	p := Printer{
		Streams: Streams{Stdout: &stdout, Stderr: &errBuf},
		Mode:    Machine,
		Verb:    "trust grant",
	}
	mCode := p.Emit(Response{Data: nonEmptyDry, FieldOrder: []string{"status", "dir"}})
	if mCode != 0 || errBuf.Len() != 0 {
		t.Fatalf("machine mode dry-run: code=%d stderr=%q", mCode, errBuf.String())
	}
	if strings.Contains(stdout.String(), "(dry run)") {
		t.Errorf("machine mode leaked human dry-run suffix: %s", stdout.String())
	}
	var env struct {
		OK   bool           `json:"ok"`
		V    int            `json:"v"`
		Data map[string]any `json:"data"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &env); err != nil {
		t.Fatalf("machine mode invalid JSON: %v\n%s", err, stdout.String())
	}
	if !env.OK || env.V != Version || env.Data["dry_run"] != true {
		t.Fatalf("unexpected machine envelope for dry_run: %+v", env)
	}
}

// Discard, in machine mode, drops what was collected and every later line,
// so a stream that will end with no envelope holds none of them; a human's
// lines keep going to stderr.
func TestWarningsDiscard(t *testing.T) {
	m := NewWarnings(Printer{Mode: Machine})
	fmt.Fprintf(m, "before\npartial")
	m.Discard()
	fmt.Fprintf(m, "after\n")
	m.Add("added")
	if got := m.Lines(); len(got) != 0 {
		t.Fatalf("machine lines after Discard %q", got)
	}
	var stderr bytes.Buffer
	h := NewWarnings(Printer{Mode: Human, Streams: Streams{Stderr: &stderr}})
	h.Discard()
	fmt.Fprintf(h, "still told\n")
	if !strings.Contains(stderr.String(), "still told") {
		t.Fatalf("human stderr %q", stderr.String())
	}
}

// A stream's Rex poll writes diagnostics beside its emitter: the collector
// takes both (run with -race).
func TestWarningsTakeConcurrentWriters(t *testing.T) {
	w := NewWarnings(Printer{Mode: Machine})
	done := make(chan struct{})
	go func() {
		defer close(done)
		for range 100 {
			fmt.Fprintf(w, "poll\n")
		}
	}()
	for range 100 {
		w.Add("emitter")
	}
	<-done
	if got := len(w.Lines()); got != 200 {
		t.Fatalf("%d lines, want 200", got)
	}
}

// A human failure prints its details after the message, one line each in
// key order: lists joined, secrets redacted, control characters visible;
// objects, lists of objects, and "for" stay in --json. Machine mode keeps
// them in the envelope only.
func TestHumanErrorDetails(t *testing.T) {
	f := fault.New(fault.Conflict, "2 live Hub sessions of /h: name one with --session").
		With("reason", "several_hub_sessions").With("candidates", []string{"session:a", "session:b"}).
		With("for", "user").With("summon", map[string]any{"action": "refused"}).
		With("seats", []map[string]any{{"block": "b"}}).With("note", "token=abc \x1b[31m").
		WithHint("name one of details.candidates")
	var o, e bytes.Buffer
	if code := (Printer{Streams: Streams{Stdout: &o, Stderr: &e}, Mode: Human}).Fail(f); code != f.Exit() {
		t.Fatalf("exit %d", code)
	}
	want := "corex: 2 live Hub sessions of /h: name one with --session\n" +
		"corex: candidates: session:a, session:b\n" +
		"corex: note: token=<redacted> \\u001b[31m\n" +
		"corex: reason: several_hub_sessions\n" +
		"corex: hint: name one of details.candidates\n"
	if e.String() != want || o.Len() != 0 {
		t.Errorf("stderr:\n%s\nwant:\n%s", e.String(), want)
	}
}

func TestProgressReporterHumanAndMachine(t *testing.T) {
	var stdout, stderr bytes.Buffer
	human := Printer{Streams: Streams{Stdout: &stdout, Stderr: &stderr}, Mode: Human}
	report := human.ProgressReporter()
	if report == nil {
		t.Fatal("Human ProgressReporter returned nil")
	}
	report("allocating worktree...")
	report("   \t  ") // blank ignored
	report("agent \x1b[31mred\x1b[0m \u202ebidi\nnext")

	if stdout.Len() != 0 {
		t.Fatalf("ProgressReporter wrote to stdout: %q", stdout.String())
	}
	lines := strings.Split(strings.TrimRight(stderr.String(), "\n"), "\n")
	if len(lines) != 2 {
		t.Fatalf("got %d lines, want 2:\n%q", len(lines), stderr.String())
	}
	if lines[0] != "corex: allocating worktree..." {
		t.Errorf("line 0 = %q", lines[0])
	}
	if strings.Contains(lines[1], "\x1b") || strings.Contains(lines[1], "\u202e") {
		t.Errorf("control characters were not sanitized: %q", lines[1])
	}
	if !strings.Contains(lines[1], `\u001b[31mred\u001b[0m \u202ebidi next`) {
		t.Errorf("unexpected sanitized line 1: %q", lines[1])
	}

	var mStderr bytes.Buffer
	machine := Printer{Streams: Streams{Stdout: &stdout, Stderr: &mStderr}, Mode: Machine}
	if got := machine.ProgressReporter(); got != nil {
		t.Fatal("Machine ProgressReporter must be nil")
	}
	if mStderr.Len() != 0 {
		t.Fatalf("Machine mode wrote to stderr: %q", mStderr.String())
	}

	nilStderr := Printer{Mode: Human}
	if got := nilStderr.ProgressReporter(); got != nil {
		t.Fatal("nil Stderr ProgressReporter must be nil")
	}
}

func TestProgressReporterConcurrent(t *testing.T) {
	var stderr bytes.Buffer
	report := Printer{Streams: Streams{Stderr: &stderr}, Mode: Human}.ProgressReporter()
	const goroutines = 16
	const perG = 50
	var wg sync.WaitGroup
	for g := range goroutines {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := range perG {
				report(fmt.Sprintf("worker-%02d step-%02d", id, i))
			}
		}(g)
	}
	wg.Wait()

	lines := strings.Split(strings.TrimRight(stderr.String(), "\n"), "\n")
	if len(lines) != goroutines*perG {
		t.Fatalf("got %d lines, want %d", len(lines), goroutines*perG)
	}
	for i, line := range lines {
		if !strings.HasPrefix(line, "corex: worker-") || !strings.Contains(line, " step-") {
			t.Fatalf("line %d corrupted/interleaved: %q", i, line)
		}
	}
}

// Discard, in machine mode, drops what was collected and every later line,
// so a stream that will end with no envelope holds none of them; a human's
// lines keep going to stderr.
