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
