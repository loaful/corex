package main

import (
	"strings"

	"github.com/loaful/corex/internal/app"
	"github.com/loaful/corex/internal/cli"
	"github.com/loaful/corex/internal/fault"
)

// batch is a command that does several things, each landing on its own, and
// goes on past one that fails: total of them were tried, and failed says
// which were not done.
type batch struct {
	what   string // what they are: "directories", "steps"
	total  int
	failed []batchFailure
}

type batchFailure struct {
	name string // the directory, the step
	err  error
}

func (b *batch) fail(name string, err error) { b.failed = append(b.failed, batchFailure{name, err}) }

// result is res as the batch's answer, the same in both output modes, for a
// batch whose items each land whole or not at all: with nothing failed a
// success; with every one failed the first failure's own error; otherwise
// partial_failure. res.Data reports every item either way.
func (b batch) result(res cli.Result) (cli.Result, error) {
	if n := len(b.failed); n > 0 && n == b.total {
		res.Incomplete = true
		return res, b.failed[0].err
	}
	lines := make([]string, len(b.failed))
	for i, f := range b.failed {
		lines[i] = f.name + ": " + app.Classify(f.err).Message
	}
	return b.partial(res, strings.Join(lines, "; "))
}

// partial is res as the answer of a batch that did part of its work:
// partial_failure (exit 7, meta.complete=false), whose message ends in why,
// unless nothing failed.
func (b batch) partial(res cli.Result, why string) (cli.Result, error) {
	if len(b.failed) == 0 {
		return res, nil
	}
	res.Incomplete = true
	names := make([]string, len(b.failed))
	for i, f := range b.failed {
		names[i] = f.name
	}
	return res, fault.New(fault.PartialFailure, "%d of %d %s failed: %s", len(b.failed), b.total, b.what, why).
		With("failed", names).With("total", b.total)
}
