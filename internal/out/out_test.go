package out

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/loaful/corex/internal/fault"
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

func TestPrinterEmitHumanDetailsSortedSanitizedAndFiltered(t *testing.T) {
	var stdout, stderr bytes.Buffer
	p := Printer{
		Streams: Streams{Stdout: &stdout, Stderr: &stderr},
		Mode:    Human,
		Verb:    "consult open",
	}
	err := fault.New(fault.Conflict, "2 live Hub sessions").
		With("window", "window:1\x1b[31mred\x1b[0m").
		With("candidates", []string{"session:a", "session:\u202eb"}).
		With("session_id", "session:hub-1").
		With("crash_dump", "/tmp/crash-1.txt").
		With("retry_after_ms", 1500).
		With("secret_note", "token=supersecret").
		With("for", "user").
		With("summon", map[string]any{"nested": "noisy"}).
		With("nested_struct", struct{ X int }{X: 1}).
		With("empty_str", "   ").
		With("empty_slice", []string{}).
		With("cause", fault.Timeout).
		WithHint("pick one session").
		WithNext("corex consult open q --session session:a")

	code := p.Emit(Response{Err: err})
	if code != 5 {
		t.Fatalf("exit code = %d, want 5", code)
	}
	if stdout.Len() != 0 {
		t.Fatalf("stdout in human error = %q, want empty", stdout.String())
	}
	got := stderr.String()
	wantLines := []string{
		"corex: 2 live Hub sessions",
		"corex: candidates: session:a, session:\\u202eb",
		"corex: cause: timeout",
		"corex: crash_dump: /tmp/crash-1.txt",
		"corex: retry after: 1.5s",
		"corex: secret_note: token=<redacted>",
		"corex: session_id: session:hub-1",
		"corex: window: window:1\\u001b[31mred\\u001b[0m",
		"corex: hint: pick one session",
		"corex: next: corex consult open q --session session:a",
	}
	want := strings.Join(wantLines, "\n") + "\n"
	if got != want {
		t.Fatalf("stderr mismatch:\ngot:\n%s\nwant:\n%s", got, want)
	}
	for _, forbidden := range []string{"\x1b", "\u202e", "supersecret", "for:", "summon:", "nested_struct:", "empty_str:", "empty_slice:"} {
		if strings.Contains(got, forbidden) {
			t.Errorf("stderr unexpectedly contained %q:\n%s", forbidden, got)
		}
	}
}

func TestPrinterEmitHumanRetryableIndication(t *testing.T) {
	t.Run("retryable without retry_after_ms prints retryable line", func(t *testing.T) {
		var stdout, stderr bytes.Buffer
		p := Printer{Streams: Streams{Stdout: &stdout, Stderr: &stderr}, Mode: Human, Verb: "agent list"}
		code := p.Emit(Response{Err: fault.New(fault.RexUnavailable, "rex unreachable").WithHint("start rex")})
		if code != 1 {
			t.Fatalf("exit code = %d, want 1", code)
		}
		want := "corex: rex unreachable\ncorex: retryable: yes\ncorex: hint: start rex\n"
		if stderr.String() != want {
			t.Fatalf("stderr = %q, want %q", stderr.String(), want)
		}
	})

	t.Run("retryable with retry_after_ms omits duplicate retryable line", func(t *testing.T) {
		var stdout, stderr bytes.Buffer
		p := Printer{Streams: Streams{Stdout: &stdout, Stderr: &stderr}, Mode: Human, Verb: "epic open"}
		code := p.Emit(Response{Err: fault.New(fault.ResourceLocked, "lock busy").With("retry_after_ms", 1000)})
		if code != 1 {
			t.Fatalf("exit code = %d, want 1", code)
		}
		want := "corex: lock busy\ncorex: retry after: 1s\n"
		if stderr.String() != want {
			t.Fatalf("stderr = %q, want %q", stderr.String(), want)
		}
	})
}

func TestPrinterEmitMachineEnvelopeUnchanged(t *testing.T) {
	cases := []struct {
		name        string
		err         *fault.Error
		wantDetails map[string]any
		wantNext    any
	}{
		{
			name:        "without details",
			err:         fault.New(fault.Timeout, "timed out").WithHint("retry"),
			wantDetails: map[string]any{},
			wantNext:    nil,
		},
		{
			name: "with details and next",
			err: fault.New(fault.Conflict, "2 live Hub sessions").
				With("candidates", []string{"session:a", "session:b"}).
				With("for", "user").
				WithHint("pick one").
				WithNext("corex consult open q --session session:a"),
			wantDetails: map[string]any{
				"candidates": []any{"session:a", "session:b"},
				"for":        "user",
			},
			wantNext: "corex consult open q --session session:a",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			p := Printer{
				Streams: Streams{Stdout: &stdout, Stderr: &stderr},
				Mode:    Machine,
				Verb:    "consult open",
				TraceID: "trace-1",
			}
			_ = p.Emit(Response{Err: tc.err})
			if stderr.Len() != 0 {
				t.Fatalf("machine mode wrote to stderr: %q", stderr.String())
			}
			if strings.Count(stdout.String(), "\n") != 1 {
				t.Fatalf("machine mode stdout not single line: %q", stdout.String())
			}
			var env map[string]any
			if err := json.Unmarshal(stdout.Bytes(), &env); err != nil {
				t.Fatalf("invalid json: %v", err)
			}
			if env["ok"] != false || env["v"] != float64(2) {
				t.Fatalf("unexpected envelope header: %#v", env)
			}
			errObj, ok := env["error"].(map[string]any)
			if !ok {
				t.Fatalf("missing error object: %#v", env)
			}
			if len(errObj) != 6 {
				t.Fatalf("error object field count = %d, want 6: %#v", len(errObj), errObj)
			}
			if errObj["next_action"] != tc.wantNext {
				t.Fatalf("next_action = %#v, want %#v", errObj["next_action"], tc.wantNext)
			}
			gotDetails, _ := json.Marshal(errObj["details"])
			wantDetails, _ := json.Marshal(tc.wantDetails)
			if string(gotDetails) != string(wantDetails) {
				t.Fatalf("details = %s, want %s", gotDetails, wantDetails)
			}
		})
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
