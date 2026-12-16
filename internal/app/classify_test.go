package app

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/loaful/corex/internal/amq"
	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/fault"
	"github.com/loaful/corex/internal/rex"
	"github.com/loaful/corex/internal/store"
	"github.com/loaful/corex/internal/trust"
)

// Every error the app returns maps into the closed set with the details a
// caller branches on; a code decided at the source survives a hint wrapped
// around it, and the message is the whole text.
func TestClassify(t *testing.T) {
	gateway := refusedSend(core.Endpoint{Handle: "claude-10", Role: "implementer"}, core.Endpoint{Handle: "claude-01", Role: core.PersonalRole},
		core.Decision{Reason: core.ReasonPersonalOnly})
	for _, c := range []struct {
		name    string
		err     error
		code    fault.Code
		details map[string]any
		next    string
	}{
		{"usage", fmt.Errorf("%w: bad", ErrUsage), fault.Usage, nil, ""},
		{"outside Rex", fmt.Errorf("x: %w", ErrNotInRex), fault.FailedPrecondition, map[string]any{"reason": "not_in_rex"}, ""},
		{"gateway refusal", refused("a to b", core.Decision{Reason: core.ReasonCrossEpic}), fault.PermissionDenied, map[string]any{"reason": string(core.ReasonCrossEpic)}, ""},
		{"gateway refusal with a hint", gateway, fault.PermissionDenied, map[string]any{"reason": string(core.ReasonPersonalOnly)}, ""},
		{"role refusal", fmt.Errorf("%w: only a personal agent opens Epics", ErrRefused), fault.PermissionDenied, map[string]any{"reason": "refused"}, ""},
		{"op id reused", errOpConflict("open", "op-1"), fault.Conflict, map[string]any{"reason": "op_id_reused"}, ""},
		{"no such agent", refusal(fault.NotFound, "not_in_session", "no agent x").With("kind", "agent"), fault.NotFound, map[string]any{"kind": "agent"}, ""},
		{"rex unreachable", fmt.Errorf("%w: down", rex.ErrUnreachable), fault.RexUnavailable, nil, ""},
		{"no rex", fmt.Errorf("%w: gone", rex.ErrNoBinary), fault.RexUnavailable, nil, ""},
		{"no amq", fmt.Errorf("%w: gone", amq.ErrNoBinary), fault.AMQUnavailable, nil, ""},
		{"amq too old", fmt.Errorf("%w: amq init --add /r: flag provided but not defined: -add", amq.ErrAmqTooOld), fault.AMQUnavailable, map[string]any{"reason": "amq_too_old", "for": "user"}, "brew update && brew upgrade amq"},
		{"unapproved hooks", trust.HooksUnapproved{File: "/h/.codex/hooks.json"}, fault.UnapprovedHooks, map[string]any{"for": "user"}, ""},
		{"no block", fmt.Errorf("%w: block:x", rex.ErrNotFound), fault.NotFound, map[string]any{"kind": "block"}, ""},
		{"untrusted", trust.Untrusted{Dir: "/w/app"}, fault.UntrustedFolder, map[string]any{"for": "user"}, "corex trust grant"},
		{"timeout", fmt.Errorf("await: %w", context.DeadlineExceeded), fault.Timeout, nil, ""},
		{"lock", fmt.Errorf("lock lifecycle.lock: %w", context.DeadlineExceeded), fault.ResourceLocked, map[string]any{"retry_after_ms": 1000}, ""},
		{"human gate", humanRefused(GuardUnattended, "unattended"), fault.GuardDenied, map[string]any{"reason": "unattended"}, ""},
		{"stale lease", &StaleLeaseError{Session: "s1", Handle: "agy-61", Block: "block:old", RexSession: "session:old", PID: 123, Reason: "agent_gone"}, fault.NoIdentity, map[string]any{"reason": "stale_lease", "lease_session": "session:old"}, ""},
		{"no identity", errors.New("no AMQ identity for this pane"), fault.NoIdentity, nil, ""},
		{"anything else", errors.New("disk on fire"), fault.Internal, nil, ""},
	} {
		f := Classify(c.err)
		if f.Code != c.code || f.Message != c.err.Error() {
			t.Errorf("%s: %s %q, want %s with the whole message", c.name, f.Code, f.Message, c.code)
		}
		for k, v := range c.details {
			if f.Details[k] != v {
				t.Errorf("%s: details[%s] = %v, want %v", c.name, k, f.Details[k], v)
			}
		}
		if !strings.HasPrefix(f.NextAction, c.next) {
			t.Errorf("%s: next_action %q, want %q", c.name, f.NextAction, c.next)
		}
		if errors.Is(c.err, ErrRefused) && !errors.Is(f, ErrRefused) {
			t.Errorf("%s: the classified error no longer matches ErrRefused", c.name)
		}
	}
	if !strings.Contains(Classify(gateway).Message, "epic handback") {
		t.Error("the wrapped hint was lost")
	}
}

func TestClassifyOperationalHintsAndNextActions(t *testing.T) {
	cases := []struct {
		name     string
		err      error
		wantCode fault.Code
		wantNext string
	}{
		{
			name:     "ErrJobNotShown",
			err:      fmt.Errorf("job: %w", ErrJobNotShown),
			wantCode: fault.FailedPrecondition,
		},
		{
			name:     "ErrNoView",
			err:      fmt.Errorf("view: %w", ErrNoView),
			wantCode: fault.FailedPrecondition,
			wantNext: "corex epic list",
		},
		{
			name:     "ErrCrewTaken",
			err:      fmt.Errorf("%w (pair)", ErrCrewTaken),
			wantCode: fault.Conflict,
			wantNext: core.EpicOpenCommand,
		},
		{
			name:     "store.ErrSessionTaken",
			err:      fmt.Errorf("%w: claude-01", store.ErrSessionTaken),
			wantCode: fault.Conflict,
			wantNext: "corex agent list --all",
		},
		{
			name:     "rex.ErrNoBinary",
			err:      fmt.Errorf("%w: rex missing", rex.ErrNoBinary),
			wantCode: fault.RexUnavailable,
		},
		{
			name:     "rex.ErrUnreachable",
			err:      fmt.Errorf("%w: socket refused", rex.ErrUnreachable),
			wantCode: fault.RexUnavailable,
		},
		{
			name:     "rex.ErrNotFound",
			err:      fmt.Errorf("%w: block:gone", rex.ErrNotFound),
			wantCode: fault.NotFound,
			wantNext: "corex agent list --all",
		},
		{
			name:     "amq.ErrNoBinary",
			err:      fmt.Errorf("%w: amq missing", amq.ErrNoBinary),
			wantCode: fault.AMQUnavailable,
		},
		{
			name:     "NoIdentity",
			err:      errors.New("no AMQ identity for this pane"),
			wantCode: fault.NoIdentity,
			wantNext: "corex agent list --all",
		},
		{
			name:     "ErrRefused epic_not_linked",
			err:      fmt.Errorf("%w: Epic session:e is not linked (%s)", ErrRefused, core.ReasonNotLinked),
			wantCode: fault.PermissionDenied,
			wantNext: "corex epic list",
		},
		{
			name:     "ErrRefused cross_epic",
			err:      refused("a to b", core.Decision{Reason: core.ReasonCrossEpic}),
			wantCode: fault.PermissionDenied,
		},
		{
			name:     "ErrRefused personal_only",
			err:      refused("a to b", core.Decision{Reason: core.ReasonPersonalOnly}),
			wantCode: fault.PermissionDenied,
		},
		{
			name:     "ErrRefused consultant_isolated",
			err:      refused("a to b", core.Decision{Reason: core.ReasonConsultIsolated}),
			wantCode: fault.PermissionDenied,
		},
		{
			name:     "ErrRefused generic",
			err:      fmt.Errorf("%w: policy denied", ErrRefused),
			wantCode: fault.PermissionDenied,
		},
		{
			name:     "ResourceLocked",
			err:      fmt.Errorf("lock epic.lock: %w", context.DeadlineExceeded),
			wantCode: fault.ResourceLocked,
		},
		{
			name:     "Timeout",
			err:      fmt.Errorf("await startup: %w", context.DeadlineExceeded),
			wantCode: fault.Timeout,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := Classify(tc.err)
			if f.Code != tc.wantCode {
				t.Fatalf("Code = %s, want %s", f.Code, tc.wantCode)
			}
			if strings.TrimSpace(f.Hint) == "" {
				t.Fatalf("Hint is empty for %s", tc.name)
			}
			if tc.wantNext != "" && f.NextAction != tc.wantNext {
				t.Fatalf("NextAction = %q, want %q", f.NextAction, tc.wantNext)
			}
		})
	}
}

// Unapproved Codex hooks are the user's to approve in /hooks, raised as an
// error or as a summon refusal: a hint, and no next_action an agent would
// run.
func TestUnapprovedHooksAreTheUsers(t *testing.T) {
	for name, f := range map[string]*fault.Error{
		"Classify":      Classify(trust.HooksUnapproved{File: "/h/.codex/hooks.json"}),
		"SummonRefusal": SummonRefusal("codex: " + trust.ReasonUnapprovedHooks + ": 2 hooks in /h/.codex/hooks.json"),
	} {
		if f.Code != fault.UnapprovedHooks || f.Details["for"] != "user" || !strings.Contains(f.Hint, "/hooks") || f.NextAction != "" {
			t.Errorf("%s: %s for=%v hint=%q next=%q", name, f.Code, f.Details["for"], f.Hint, f.NextAction)
		}
	}
}
