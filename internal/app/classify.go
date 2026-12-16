package app

import (
	"context"
	"errors"
	"regexp"
	"strings"

	"github.com/loaful/corex/internal/amq"
	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/fault"
	"github.com/loaful/corex/internal/rex"
	"github.com/loaful/corex/internal/store"
	"github.com/loaful/corex/internal/trust"
)

// Classify maps an error the app returns to its code in the closed set
// (fault). An error that already carries a code keeps it; the app's
// sentinels map here, the one place that knows them all; anything else is
// internal.
func Classify(err error) *fault.Error {
	if err == nil {
		return nil
	}
	if f, ok := fault.As(err); ok {
		if f != err || (f.Code == fault.PermissionDenied && f.Hint == "" && errors.Is(err, ErrRefused)) {
			// Wrapped on its way out (a hint appended): the code and
			// details are the source's, the message the whole text.
			whole := *f
			if f != err {
				whole.Message = err.Error()
			}
			if whole.Code == fault.PermissionDenied && whole.Hint == "" && errors.Is(err, ErrRefused) {
				reason, _ := whole.Details["reason"].(string)
				applyRefusalHint(&whole, reason)
			}
			return &whole
		}
		return f
	}
	msg := err.Error()
	switch {
	case errors.As(err, new(trust.Untrusted)):
		f := fault.Wrap(err, fault.UntrustedFolder)
		untrustedNext(f, msg)
		return f
	case errors.As(err, new(trust.HooksUnapproved)):
		return unapprovedHooksHint(fault.Wrap(err, fault.UnapprovedHooks))
	case errors.Is(err, ErrUsage):
		return fault.Wrap(err, fault.Usage)
	case errors.Is(err, ErrNotInRex):
		return fault.Wrap(err, fault.FailedPrecondition).With("reason", "not_in_rex").
			WithHint("run this from an agent's pane in a Rex terminal")
	case errors.Is(err, ErrJobNotShown):
		return fault.Wrap(err, fault.FailedPrecondition).With("reason", "job_not_shown").
			WithHint("show the Claude Code background session in a single Rex pane, then retry")
	case errors.Is(err, ErrNoView):
		return fault.Wrap(err, fault.FailedPrecondition).With("reason", "no_view").
			WithHint("this session has no recorded Epic view; inspect linked Epics with `corex epic list`").
			WithNext("corex epic list")
	case errors.Is(err, ErrCrewTaken):
		return fault.Wrap(err, fault.Conflict).
			WithHint("this Rex session already works as another crew; open a new Epic in its own Rex session for a different crew").
			WithNext(core.EpicOpenCommand)
	case errors.Is(err, store.ErrSessionTaken):
		return fault.Wrap(err, fault.Conflict).
			WithHint("this agent session already belongs to another handle; inspect live agents or reap stale leases with `corex agent collect`").
			WithNext("corex agent list --all")
	case errors.Is(err, rex.ErrNoBinary):
		return fault.Wrap(err, fault.RexUnavailable).
			WithHint("install the rex binary on PATH or set COREX_REX, then retry")
	case errors.Is(err, rex.ErrUnreachable):
		return fault.Wrap(err, fault.RexUnavailable).
			WithHint("start the Rex server or check REX_SERVER, then retry")
	case errors.Is(err, rex.ErrNotFound):
		return fault.Wrap(err, fault.NotFound).With("kind", "block").
			WithHint("the Rex block no longer exists; inspect live agents with `corex agent list --all`").
			WithNext("corex agent list --all")
	case errors.Is(err, amq.ErrAmqTooOld):
		return fault.Wrap(err, fault.AMQUnavailable).With("reason", "amq_too_old").With("for", "user").
			WithHint("corex needs amq >= " + amq.MinVersion + ": only the user upgrades it, in their own terminal").
			WithNext("brew update && brew upgrade amq")
	case errors.Is(err, amq.ErrNoBinary):
		return fault.Wrap(err, fault.AMQUnavailable).
			WithHint("install the amq binary on PATH or set COREX_AMQ, then retry")
	case errors.As(err, new(*StaleLeaseError)):
		var stale *StaleLeaseError
		_ = errors.As(err, &stale)
		f := fault.Wrap(err, fault.NoIdentity).With("reason", "stale_lease").
			WithHint("the previous agent process exited before its lease was released; let the next hook take it over, or run `corex agent collect` in the lease's recorded Rex session or outside Rex")
		if stale.RexSession != "" {
			f.With("lease_session", stale.RexSession)
		}
		return f
	case strings.Contains(msg, "no AMQ identity"):
		return fault.Wrap(err, fault.NoIdentity).
			WithHint("run this from an adopted agent's pane in Rex, or inspect live agents with `corex agent list --all`").
			WithNext("corex agent list --all")
	case errors.Is(err, ErrRefused):
		f := fault.Wrap(err, fault.PermissionDenied)
		reason := "refused"
		if m := reasonRe.FindStringSubmatch(msg); m != nil {
			reason = m[1]
		}
		f.With("reason", reason)
		applyRefusalHint(f, reason)
		return f
	case errors.Is(err, context.DeadlineExceeded) && strings.HasPrefix(msg, "lock "):
		return fault.Wrap(err, fault.ResourceLocked).With("retry_after_ms", 1000).
			WithHint("another corex process holds the lock; retry after the wait interval")
	case errors.Is(err, context.DeadlineExceeded):
		return fault.Wrap(err, fault.Timeout).
			WithHint("the operation timed out; retry or increase --timeout")
	case errors.Is(err, context.Canceled):
		return fault.Wrap(err, fault.Interrupted)
	}
	return fault.Wrap(err, fault.Internal)
}

func applyRefusalHint(f *fault.Error, reason string) {
	switch reason {
	case core.ReasonNotLinked:
		f.WithHint("this Epic is not linked to your Hub; run `corex epic list` to see Epics linked to you")
		if f.NextAction == "" {
			f.WithNext("corex epic list")
		}
	case core.ReasonCrossEpic:
		f.WithHint("agents in different Epics cannot message each other directly; coordinate through the Hub's personal agent")
	case core.ReasonPersonalOnly:
		f.WithHint("an Epic agent cannot message a personal agent directly; use `corex epic handback` or the Hub inbox")
	case core.ReasonConsultIsolated:
		f.WithHint("a consultant can only message its Hub's personal agents")
	default:
		f.WithHint("the gateway or policy refused this action; check the reason detail and caller role")
	}
}

// reasonRe finds the gateway's reason, which refused() puts last in
// parentheses.
var reasonRe = regexp.MustCompile(`\(([a-z][a-z_]+)\)\S*$`)

// SummonRefusal is the code of a summon the guards refused, and the reason
// it names in details: a summon refusal has exited 3 since summon on send
// began, except the cap, which is cap_reached.
func SummonRefusal(reason string) *fault.Error {
	code, why := fault.PermissionDenied, "refused"
	switch {
	case strings.Contains(reason, trust.ReasonUnapprovedHooks):
		code, why = fault.UnapprovedHooks, "unapproved_hooks"
	case strings.Contains(reason, trust.ReasonUntrusted):
		code, why = fault.UntrustedFolder, "untrusted_folder"
	case strings.Contains(reason, "the cap"):
		code, why = fault.CapReached, "cap"
	case strings.HasPrefix(reason, "cycle"):
		why = "cycle"
	case strings.HasPrefix(reason, "too deep"):
		why = "too_deep"
	case strings.Contains(reason, "personal agent coordinates Epics"):
		why = "personal_summoner"
	case strings.Contains(reason, "this Rex session is a Hub"):
		why = "hub_session"
	case strings.Contains(reason, "delivers but never summons"):
		why = "kind_not_request"
	}
	f := fault.New(code, "%s", reason).With("reason", why)
	if code == fault.UntrustedFolder {
		untrustedNext(f, reason)
	}
	if code == fault.UnapprovedHooks {
		unapprovedHooksHint(f)
	}
	if why == "personal_summoner" || why == "hub_session" {
		f.WithNext(core.EpicOpenCommand).WithHint("a question the user wants to watch in a pane is a consult (L2): " + core.ConsultOpenCommand)
	}
	return f
}

var grantRe = regexp.MustCompile("corex trust grant ([^`\\s]+)")

// untrustedNext names, as the next action, the trust grant the user runs
// themselves: never an agent.
func untrustedNext(f *fault.Error, msg string) {
	dir := "<dir>"
	if m := grantRe.FindStringSubmatch(msg); m != nil {
		dir = m[1]
	}
	f.WithHint("only the user grants folder trust: ask them to run the next action in their own terminal").
		WithNext("corex trust grant "+dir).With("for", "user")
}

// unapprovedHooksHint says who approves Codex hooks: the user, with /hooks in
// a Codex session. It names no next_action, which is a command to run, and
// /hooks runs inside Codex, not in a shell.
func unapprovedHooksHint(f *fault.Error) *fault.Error {
	return f.WithHint("only the user approves the adapter's hooks: ask them to run /hooks in a Codex session").With("for", "user")
}
