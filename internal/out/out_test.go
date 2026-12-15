package out

import (
	"bytes"
	"fmt"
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

func TestWarningsDiscardInMachineMode(t *testing.T) {
	var stderr bytes.Buffer
	w := NewWarnings(Printer{Streams: Streams{Stderr: &stderr}, Mode: Machine})
	fmt.Fprintln(w, "before stream")
	if got := len(w.Lines()); got != 1 {
		t.Fatalf("before Discard: len(Lines) = %d, want 1", got)
	}
	w.Discard()
	for i := range 1000 {
		fmt.Fprintf(w, "tick error %d\n", i)
		w.Add("added error")
	}
	if got := len(w.Lines()); got != 0 {
		t.Fatalf("after Discard: len(Lines) = %d, want 0", got)
	}
	if stderr.Len() != 0 {
		t.Fatalf("machine mode wrote %d bytes to stderr: %q", stderr.Len(), stderr.String())
	}

	// Human mode keeps forwarding diagnostics to stderr even if Discard is called.
	var humanStderr bytes.Buffer
	hw := NewWarnings(Printer{Streams: Streams{Stderr: &humanStderr}, Mode: Human})
	hw.Discard()
	fmt.Fprintln(hw, "human diag")
	if !strings.Contains(humanStderr.String(), "human diag") {
		t.Fatalf("human mode stderr = %q, want human diag", humanStderr.String())
	}
}
