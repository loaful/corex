package app

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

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

// hungWhoami is a Rex server that never answers whoami, as rex's client
// reports it once the call's context ends: an exit, not ErrUnreachable.
type hungWhoami struct{ *fakeTerm }

func (hungWhoami) Whoami(ctx context.Context) (rex.Server, error) {
	<-ctx.Done()
	return rex.Server{}, errors.New("rex whoami --json: exit -1: ")
}

// A Rex server that does not answer adoption's first question within the
// hook's budget is one SessionStart tells the agent of (review S1-7).
func TestAdoptionRexThatNeverAnswersIsANotice(t *testing.T) {
	term := &fakeTerm{state: "idle"}
	e := fixture(t, term)
	hung := hungWhoami{term}
	e.Rex, e.RexOn = hung, func(string) Terminal { return hung }
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	_, err := e.Hook(ctx, EventSessionStart, core.Codex, Location{Block: "block:new"}, HookInput{SessionID: "s1"})
	if !errors.Is(err, rex.ErrUnreachable) || PrerequisiteNotice(err) == "" {
		t.Fatalf("Hook = %v, want a Rex that did not answer", err)
	}
}
