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

