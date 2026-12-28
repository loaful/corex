package app

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/detect"
	"github.com/loaful/corex/internal/rex"
)

// ScreenPolicy controls whether assessActivity captures the terminal screen.
type ScreenPolicy int

const (
	// NoScreen skips VT capture; used when only external status is needed.
	NoScreen ScreenPolicy = iota
	// LazyScreen captures VT only when the status matches one of the harness
	// profile's status overrides (agy's "Approve plan"), or when an idle turn
	// ledger contradicts a status that is not at rest, keeping polling cheap.
	LazyScreen
	// FullScreen always captures VT and has detect judge it.
	FullScreen
)

type activityRequest struct {
	Terminal Terminal  // optional; defaults to e.Rex
	Block    string    // required when Agent is nil; defaults to Agent.BlockID
	Agent    *agent    // nil before adoption
	Kind     core.Kind // the harness when Agent is nil (its launcher names it); "" for unknown
	Policy   ScreenPolicy
	Ours     string // optional expected doorbell text for Verdict.OursInBox
}

type activitySnapshot struct {
	Activity core.AgentActivity
	External core.ExternalSignal
	Turn     *core.TurnLedger
	// Verdict is detect's judgement; Verdict.Screen is false when nothing was
	// captured.
	Verdict detect.Verdict
	VT      string
}

// statusWorking reports whether the external status reports a turn: working,
// and not merely the background work of a turn that is over. A doorbell is
// confirmed by its rise, so work left by the last turn never hides it.
func (s activitySnapshot) statusWorking() bool {
	return s.External.Present() && s.External.State == core.StateWorking && !s.Verdict.BackgroundWork
}

// jobStateError marks a failure reading Claude Code's local supervisor files,
// distinct from a Rex terminal error.
type jobStateError struct{ err error }

func (e jobStateError) Error() string { return e.err.Error() }
func (e jobStateError) Unwrap() error { return e.err }

// leftRunning is what an agent at its prompt left running, "" for nothing: the
// commands its status names, quoted, or else its status's own words. Claude
// Code lists each command for as long as it runs. The words of the pane's own
// record come and go: they count what the last turn started, so after a later
// turn that started nothing they say only that it is done.
func (s activitySnapshot) leftRunning() string {
	switch {
	case len(s.External.Running) > 0:
		return quotedNames(s.External.Running)
	case s.Verdict.BackgroundWork:
		return strconv.Quote(oneLine(s.External.Msg, 120))
	}
	return ""
}

// runsOn is leftRunning as a refusal to end the agent says it: in its status's
// own words, when it has any.
func (s activitySnapshot) runsOn() string {
	if s.Verdict.BackgroundWork {
		return s.External.Msg
	}
	if runs := s.leftRunning(); runs != "" {
		return "still running: " + runs
	}
	return ""
}

// assessActivity is the sole production boundary that reads Rex.ProgramStatus
// and Claude background-job supervisor status, has detect judge them with the
// screen, and feeds the verdict into core.AssessActivity. Before adoption the
// harness is the one its launcher names (req.Kind), else the one whose profile
// claims the status's app; with neither, nothing on screen is read as a box
// or dialog.
func (e Env) assessActivity(ctx context.Context, req activityRequest) (activitySnapshot, error) {
	term := req.Terminal
	if term == nil {
		term = e.Rex
	}
	block := req.Block
	kind := req.Kind
	if req.Agent != nil {
		if block == "" {
			block = req.Agent.BlockID
		}
		kind = req.Agent.Kind
	}

	var sig core.ExternalSignal
	isJob := false
	if req.Agent != nil && (req.Agent.Server == "" || localServer(req.Agent.Server)) {
		var err error
		sig, isJob, err = e.jobStatus(*req.Agent)
		if err != nil {
			return activitySnapshot{}, jobStateError{err: err}
		}
	}
	if !isJob {
		st, ok, err := term.ProgramStatus(ctx, block)
		if err != nil {
			return activitySnapshot{}, err
		}
		if ok {
			sig = core.ExternalSignal{
				Source:       core.SignalRexStatus,
				State:        core.AgentState(st.State),
				Kind:         st.Kind,
				App:          st.App,
				EffectiveApp: st.EffectiveApp,
				Msg:          st.Msg,
				UpdatedAt:    st.UpdatedAt,
				OwnerPID:     st.Owner.PID,
				Running:      st.Running,
			}
		}
	}

	st := detect.Status{State: string(sig.State), Kind: sig.Kind, Msg: sig.Msg, App: sig.App, EffectiveApp: sig.EffectiveApp}
	if kind == "" {
		kind = core.Kind(detect.Identify(st))
	}
	var turn *core.TurnLedger
	if req.Agent != nil {
		turn = e.readTurn(*req.Agent)
	}
	in := detect.Input{Status: st, Doorbell: req.Ours}
	switch req.Policy {
	case FullScreen:
		vt, err := term.CaptureVT(ctx, block)
		if err != nil {
			return activitySnapshot{}, err
		}
		in.Captured, in.VT = true, vt
	case LazyScreen:
		if detect.NeedsScreen(string(kind), st) || (turn != nil && turn.Phase == core.TurnIdle && !sig.State.AtRest()) {
			if vt, err := term.CaptureVT(ctx, block); err == nil {
				in.Captured, in.VT = true, vt
			}
		}
	}
	verdict, err := detect.Evaluate(string(kind), in)
	if err != nil {
		return activitySnapshot{}, err
	}

	now := time.Now()
	if e.Now != nil {
		now = e.Now()
	}
	act := core.AssessActivity(detect.TuningFor(string(kind)), core.ActivityEvidence{
		External: sig,
		Turn:     turn,
		Verdict:  verdict,
		Now:      now,
	})
	return activitySnapshot{
		Activity: act,
		External: sig,
		Turn:     turn,
		Verdict:  verdict,
		VT:       in.VT,
	}, nil
}

// readTurn reads rec's hook turn ledger without locking and discards any
// record whose Incarnation does not match rec's live lease incarnation.
func (e Env) readTurn(rec agent) *core.TurnLedger {
	if rec.lease == nil {
		return nil
	}
	tr, ok, err := e.Store.Turn(rec.Handle)
	if err != nil {
		fmt.Fprintf(Diagnostics, "read turn ledger of %s: %v\n", rec.Handle, err)
		return nil
	}
	if !ok || !tr.Incarnation.Same(rec.lease.Incarnation) {
		return nil
	}
	return &core.TurnLedger{Seq: tr.Seq, Phase: tr.Phase, At: tr.At}
}

// inspectBox captures block's screen and has detect judge it for kind,
// without querying status (post-write checks, erase, cleanup).
func (e Env) inspectBox(ctx context.Context, term Terminal, kind core.Kind, block, ours string) (detect.Verdict, error) {
	if term == nil {
		term = e.Rex
	}
	vt, err := term.CaptureVT(ctx, block)
	if err != nil {
		return detect.Verdict{}, err
	}
	return detect.Evaluate(string(kind), detect.Input{Captured: true, VT: vt, Doorbell: ours})
}

// screenLines is the last lines of rec's screen for a report (health
// findings), nil when the capture fails. Display only: no decision reads it.
func (e Env) screenLines(ctx context.Context, term Terminal, rec agent) []string {
	vt, err := term.CaptureVT(ctx, rec.BlockID)
	if err != nil {
		return nil
	}
	return lastLines(vt, core.ReportLines)
}

// lastLines are the last n non-empty plain lines of a screen, for reports.
func lastLines(vt string, n int) []string {
	var out []string
	for _, l := range strings.Split(detect.PlainText(vt), "\n") {
		if l = strings.TrimSpace(l); l != "" {
			out = append(out, l)
		}
	}
	if len(out) > n {
		out = out[len(out)-n:]
	}
	return out
}

// The stream's per-look bound (lookTerm, stream_look.go) and the watcher's
// glance (glanceTerm, glance.go) on the two pane reads: they stay in this
// file, the one that reads panes.

type programStatus struct {
	st rex.Status
	ok bool
}

func (t *lookTerm) ProgramStatus(ctx context.Context, block string) (rex.Status, bool, error) {
	a, err := bounded(ctx, t, t.look, func(ctx context.Context) (programStatus, error) {
		st, ok, err := t.Terminal.ProgramStatus(ctx, block)
		return programStatus{st, ok}, err
	})
	return a.st, a.ok, err
}

func (t *lookTerm) CaptureVT(ctx context.Context, block string) (string, error) {
	return bounded(ctx, t, t.look, func(ctx context.Context) (string, error) { return t.Terminal.CaptureVT(ctx, block) })
}

func (t glanceTerm) ProgramStatus(ctx context.Context, block string) (rex.Status, bool, error) {
	return seenOrNone(t.seen.Panes[block].Status, func() (rex.Status, bool, error) { return t.Terminal.ProgramStatus(ctx, block) })
}

func (t glanceTerm) CaptureVT(ctx context.Context, block string) (string, error) {
	return seenOr(t.seen.Panes[block].Screen, func() (string, error) { return t.Terminal.CaptureVT(ctx, block) })
}
