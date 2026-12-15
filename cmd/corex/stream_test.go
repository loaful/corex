package main

import (
	"bytes"
	"fmt"
	"testing"

	"github.com/loaful/corex/internal/app"
	"github.com/loaful/corex/internal/cli"
	"github.com/loaful/corex/internal/out"
)

// Once a machine-mode stream emits its first frame, repeated Diagnostics writes
// from tick errors must not grow out.Warnings in memory and must write zero
// bytes to stderr. Warnings recorded before the first frame are still preserved
// if the stream fails before connecting.
func TestStreamMachineModeDiscardsDiagnosticsAfterFirstFrame(t *testing.T) {
	var stdout, stderr bytes.Buffer
	p := out.Printer{Streams: out.Streams{Stdout: &stdout, Stderr: &stderr}, Mode: out.Machine}
	c := &cli.Ctx{Out: p, Warn: out.NewWarnings(p)}
	restore := divertDiagnostics(c.Warn)
	defer restore()

	fc := newFrameCounter(c)

	// Pre-stream diagnostic is retained before the first frame.
	fmt.Fprintln(app.Diagnostics, "pre-stream warning")
	if got := len(c.Warn.Lines()); got != 1 {
		t.Fatalf("before first frame: len(Warn.Lines) = %d, want 1", got)
	}

	// Writing the first frame starts the stream and discards Warnings buffering.
	if _, err := fc.Write([]byte(`{"schema":1,"type":"snapshot"}` + "\n")); err != nil {
		t.Fatal(err)
	}
	if !fc.written {
		t.Fatal("frameCounter did not mark written")
	}

	// Simulate 1,000 consecutive tick errors writing to app.Diagnostics.
	for i := range 1000 {
		fmt.Fprintf(app.Diagnostics, "events: tick error %d\n", i)
	}
	if got := len(c.Warn.Lines()); got != 0 {
		t.Fatalf("after 1000 tick errors: len(Warn.Lines) = %d, want 0", got)
	}
	if stderr.Len() != 0 {
		t.Fatalf("machine-mode stream wrote %d bytes to stderr: %q", stderr.Len(), stderr.String())
	}
}
