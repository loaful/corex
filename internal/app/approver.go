package app

import (
	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/fault"
	"github.com/loaful/corex/internal/store"
)

// GuardApprover is the guard on `epic amend approve`. It admits a caller in
// exactly two cases, failing closed:
//
//  1. An attended personal agent: a live personal agent the Operator
//     allowlist admits (rule 1, so no live agent of another role runs above
//     it), whose record is not delegated. A delegated-lane marker the
//     personal agent's environment inherited (ME_LANE, which the
//     environment can never use to claim personal) does not refuse it: the
//     record and the process tree decide who it is. Its approval also needs
//     the user's words (--asked), which the approval checks: the guard
//     cannot read flags.
//  2. A caller past the hardened human gate (HumanGate): the user's shell,
//     or a program the user runs (the WeChat bridge), with no agent or
//     harness above it.
//
// Every other caller is refused: every agent of an Epic (by role, launch,
// or session), a top-level agent of no role, every delegated run with no
// live personal agent's record behind it, and a
// harness's tool shell, recorded or not. The route that admitted the
// caller is what the revision records (Approver.Via); no flag chooses it.

// Approver is a caller GuardApprover admits.
type Approver struct {
	// Via is store.ApprovedAttendedPersonal or store.ApprovedHumanGate.
	Via string
	// Agent is the attended personal agent; nil past the human gate.
	Agent *agent
	Loc   Location
}

// Operator is the approver as the Operator it also is, whose Hub scopes
// the amendments it may approve.
func (a Approver) Operator() Operator { return Operator{Agent: a.Agent, Loc: a.Loc} }

// By is the approving personal agent's handle; nil past the human gate.
func (a Approver) By() *core.Handle {
	if a.Agent == nil {
		return nil
	}
	h := a.Agent.Handle
	return &h
}

// ResolveApprover is the caller of the command whose environment getenv
// reads, when GuardApprover admits it; otherwise the guard_denied refusal
// (exit 6). It reads the records and the process tree only.
func (e Env) ResolveApprover(getenv func(string) string) (Approver, error) {
	if err := e.fenceConsult(); err != nil {
		return Approver{}, err
	}
	r, err := e.whoRuns(getenv)
	if err != nil {
		return Approver{}, err
	}
	if r.rec == nil {
		if err := e.HumanGate(getenv); err != nil {
			return Approver{}, err
		}
		return Approver{Via: store.ApprovedHumanGate, Loc: r.loc}, nil
	}
	op, err := e.operatorOf(r, getenv)
	if err != nil {
		return Approver{}, err
	}
	rec := *op.Agent
	switch {
	case !op.Personal():
		return Approver{}, approverRefused(GuardHumanOnly, "%s is %s; an amendment is approved by an attended personal agent on the user's words, or by the user", rec.Handle, whoIs(rec))
	case rec.Delegated:
		return Approver{}, approverRefused(GuardDelegated, "an approver is in the personal lane, and %s is recorded in the delegated lane", rec.Handle)
	}
	return Approver{Via: store.ApprovedAttendedPersonal, Agent: &rec, Loc: op.Loc}, nil
}

// ApproverGate is GuardApprover on the default state directory, for the
// command registry. Like HumanGate it needs no Rex or amq binary.
func ApproverGate(getenv func(string) string) error {
	e, err := guardEnv(GuardHumanOnly, humanGuardHint)
	if err != nil {
		return err
	}
	_, err = e.ResolveApprover(getenv)
	return err
}

const approverGuardHint = "an amendment is approved by the user's attended personal agent on their words (--asked), by the WeChat bridge on their challenge reply, or by the user in a terminal of their own"

func approverRefused(reason, format string, a ...any) *fault.Error {
	return guardRefused(reason, approverGuardHint, format, a...)
}
