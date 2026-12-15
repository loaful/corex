package app

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/loaful/corex/internal/amq"
	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/rex"
)

// A SessionStart that fails for a missing prerequisite tells the agent why
// it has no identity, within the hook reply's budget, however deep the
// error is wrapped; any other failure stays log-only.
func TestPrerequisiteNotice(t *testing.T) {
	for _, c := range []struct {
		err  error
		want string
	}{
		{fmt.Errorf("adopt: %w", fmt.Errorf("%w: amq init --add /r: flag provided but not defined: -add", amq.ErrAmqTooOld)), "brew upgrade amq"},
		{fmt.Errorf("%w on PATH, ~/.local/bin, or Homebrew; set COREX_AMQ", amq.ErrNoBinary), "COREX_AMQ"},
		{fmt.Errorf("%w: not on PATH and no bundled Rex server; set COREX_REX", rex.ErrNoBinary), "COREX_REX"},
		{fmt.Errorf("observe: %w", fmt.Errorf("%w: connection refused", rex.ErrUnreachable)), "Rex is running"},
	} {
		n := PrerequisiteNotice(c.err)
		if !strings.Contains(n, c.want) || !strings.Contains(n, "did not adopt") {
			t.Errorf("PrerequisiteNotice(%v) = %q, want it to say %q", c.err, n, c.want)
		}
		if core.ContextLen(n) > core.ContextCap {
			t.Errorf("notice for %v is %d runes, past ContextCap %d", c.err, core.ContextLen(n), core.ContextCap)
		}
	}
	for _, err := range []error{errors.New("disk on fire"), ErrSharedHarness, ErrStartedInPane} {
		if n := PrerequisiteNotice(err); n != "" {
			t.Errorf("PrerequisiteNotice(%v) = %q, want log-only", err, n)
		}
	}
}
