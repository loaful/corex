package out

import (
	"bytes"
	"encoding/json"
	"strings"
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

func TestGenericTextRendererTableEmptyTruncationAndFields(t *testing.T) {
	var stdout, stderr bytes.Buffer
	p := Printer{Streams: Streams{Stdout: &stdout, Stderr: &stderr}, Mode: Human, Verb: "agent list"}

	// List payload with explicit --fields order.
	listData := map[string]any{
		"items": []map[string]any{
			{"handle": "claude-01", "state": "live", "unread": 3},
			{"handle": "codex-02", "state": "departed", "unread": 0},
		},
		"total":       5,
		"truncated":   true,
		"next_cursor": "cur-2",
	}
	code := p.Emit(Response{Data: listData, Fields: []string{"handle", "state", "unread"}})
	if code != 0 || stderr.Len() != 0 {
		t.Fatalf("Emit list: code=%d stderr=%q", code, stderr.String())
	}
	got := stdout.String()
	lines := strings.Split(strings.TrimSpace(got), "\n")
	if len(lines) < 4 {
		t.Fatalf("expected table + truncation footer, got:\n%s", got)
	}
	headerFields := strings.Fields(lines[0])
	if strings.Join(headerFields, ",") != "HANDLE,STATE,UNREAD" {
		t.Fatalf("header order = %v, want [HANDLE STATE UNREAD]\nfull:\n%s", headerFields, got)
	}
	if strings.ContainsAny(got, "{}") {
		t.Fatalf("generic table emitted raw JSON braces:\n%s", got)
	}
	if !strings.Contains(got, "Showing 2 of 5 items (truncated; use --cursor cur-2).") {
		t.Fatalf("missing truncation footer:\n%s", got)
	}

	// Empty list payload emits explicit empty-state message.
	stdout.Reset()
	code = p.Emit(Response{Data: map[string]any{"items": []any{}, "total": 0, "truncated": false}})
	if code != 0 || strings.TrimSpace(stdout.String()) != "No items." {
		t.Fatalf("empty list: code=%d stdout=%q", code, stdout.String())
	}
}

func TestGenericTextRendererObjectUnescapedAndSanitized(t *testing.T) {
	var stdout, stderr bytes.Buffer
	p := Printer{Streams: Streams{Stdout: &stdout, Stderr: &stderr}, Mode: Human, Verb: "test"}

	obj := map[string]any{
		"usage":   "corex trust grant <dir> && <state>",
		"untrust": "ok \x1b[31mred\x1b[0m \u202ebidi",
		"nested":  map[string]any{"key": "<val>"},
		"tags":    []string{"alpha", "beta"},
	}
	code := p.Emit(Response{Data: obj, Fields: []string{"usage", "untrust", "tags", "nested"}})
	if code != 0 || stderr.Len() != 0 {
		t.Fatalf("Emit object: code=%d stderr=%q", code, stderr.String())
	}
	got := stdout.String()
	for _, bad := range []string{`\u003c`, `\u003e`, `\u0026`, "\x1b", "{", "}"} {
		if strings.Contains(got, bad) {
			t.Fatalf("output contains forbidden sequence %q:\n%s", bad, got)
		}
	}
	if !strings.Contains(got, "corex trust grant <dir> && <state>") {
		t.Fatalf("angle brackets or ampersand were not rendered literally:\n%s", got)
	}
	if !strings.Contains(got, `\u001b[31mred`) || !strings.Contains(got, `\u202ebidi`) {
		t.Fatalf("control/bidi characters were not sanitized with Visible:\n%s", got)
	}
	if !strings.Contains(got, "alpha, beta") {
		t.Fatalf("string slice not rendered cleanly:\n%s", got)
	}

	// Machine mode remains untouched v:2 JSON envelope.
	stdout.Reset()
	mp := Printer{Streams: Streams{Stdout: &stdout, Stderr: &stderr}, Mode: Machine, Verb: "test"}
	if code := mp.Emit(Response{Data: map[string]any{"x": "<dir>"}, Fields: []string{"x"}}); code != 0 {
		t.Fatalf("machine emit exit %d", code)
	}
	var env struct {
		OK   bool           `json:"ok"`
		V    int            `json:"v"`
		Data map[string]any `json:"data"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &env); err != nil || !env.OK || env.V != Version || env.Data["x"] != "<dir>" {
		t.Fatalf("machine envelope broken: %v %s", err, stdout.String())
	}
}
