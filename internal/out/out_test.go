package out

import (
	"bytes"
	"fmt"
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
