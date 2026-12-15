package app

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/detect"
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

// jobStateError marks a failure reading Claude Code's local supervisor files,
// distinct from a Rex terminal error.
type jobStateError struct{ err error }

func (e jobStateError) Error() string { return e.err.Error() }
func (e jobStateError) Unwrap() error { return e.err }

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

// inspectShellPrompt reports whether block's screen shows an idle empty shell
// prompt — either on a fresh screen or on its last non-empty visible line with
// prior scrollback above it.
func (e Env) inspectShellPrompt(ctx context.Context, block string) (bool, error) {
	vt, err := e.Rex.CaptureVT(ctx, block)
	if err != nil {
		return false, err
	}
	shell, err := detect.Evaluate(string(shellProfile), detect.Input{Captured: true, VT: vt})
	if err != nil {
		return false, err
	}
	if shell.Box == detect.BoxEmpty {
		return true, nil
	}
	return idleBottomShellPrompt(vt), nil
}

// idleBottomShellPrompt reports whether vt ends with a recognized empty shell
// prompt on its last non-empty visible line, even when prior scrollback exists
// above it. Indented lines (e.g. multi-line edits) and bare ">" (bash/sh PS2
// continuation prompts) are rejected so unsent input is never clobbered.
func idleBottomShellPrompt(vt string) bool {
	lines := strings.Split(detect.PlainText(vt), "\n")
	rawLast := ""
	for i := len(lines) - 1; i >= 0; i-- {
		if strings.TrimSpace(lines[i]) != "" {
			rawLast = lines[i]
			break
		}
	}
	if rawLast == "" || rawLast[0] == ' ' || rawLast[0] == '\t' {
		return false
	}
	if strings.TrimSpace(rawLast) == ">" {
		return false
	}
	v, err := detect.Evaluate(string(shellProfile), detect.Input{Captured: true, VT: rawLast})
	return err == nil && v.Box == detect.BoxEmpty
}

// screenLines is the last lines of rec's screen for a report (health
// findings), nil when the capture fails. Display only: no decision reads it.
func (e Env) screenLines(ctx context.Context, rec agent) []string {
	vt, err := e.Rex.CaptureVT(ctx, rec.BlockID)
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
