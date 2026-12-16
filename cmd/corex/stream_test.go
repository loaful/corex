package main

import (
	"bytes"
	"fmt"
	"testing"

	"github.com/loaful/corex/internal/cli"
	"github.com/loaful/corex/internal/out"
)

// A machine-mode stream keeps the warnings an envelope would carry until
// its first frame is out, and none after: the stream ends with no envelope,
// so a failing tick's diagnostics would otherwise pile up in memory.
func TestFrameCounterDropsWarningsOnceAFrameIsOut(t *testing.T) {
	var stdout bytes.Buffer
	p := out.Printer{Mode: out.Machine, Streams: out.Streams{Stdout: &stdout}}
	c := &cli.Ctx{Out: p, Warn: out.NewWarnings(p)}
	fc := newFrameCounter(c)
	fmt.Fprintln(c.Warn, "before the first frame")
	if got := c.Warn.Lines(); len(got) != 1 {
		t.Fatalf("lines before a frame %q", got)
	}
	if _, err := fc.Write([]byte("{\"type\":\"snapshot\"}\n")); err != nil {
		t.Fatal(err)
	}
	for i := range 3 {
		fmt.Fprintf(c.Warn, "events: tick %d failed\n", i)
	}
	if got := c.Warn.Lines(); len(got) != 0 || !fc.written {
		t.Fatalf("lines after the first frame %q (written %v)", got, fc.written)
	}
}
