package app

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/detect"
)

// probeConcurrency bounds concurrent read-only subprocess spawns in watcher
// passes so large sessions do not overwhelm OS process limits or the Rex server.
const probeConcurrency = 8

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

// watchdogObservation holds the shared read-only probe results for one live
// supervised agent so health and blocked derive their verdicts from a single
// ProgramStatus (or jobStatus) and CaptureVT pair.
type watchdogObservation struct {
	NoScreen    activitySnapshot
	NoScreenErr error
	Full        activitySnapshot
	FullErr     error
	VT          string
	VTOk        bool
}

// observeWatchdog fetches status (jobStatus or ProgramStatus) and CaptureVT
// once in parallel for rec (respecting sem when non-nil) and derives both the
// NoScreen snapshot for health and the FullScreen snapshot plus VT buffer for
// blocked and stalled/hung health reports.
func (e Env) observeWatchdog(ctx context.Context, rec agent, sem chan struct{}, turn *core.TurnLedger, now time.Time) watchdogObservation {
	term := e.Rex
	block := rec.BlockID
	kind := rec.Kind

	var (
		sig    core.ExternalSignal
		sigErr error
		vt     string
		vtErr  error
	)
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		if sem != nil {
			sem <- struct{}{}
			defer func() { <-sem }()
		}
		isJob := false
		if rec.Server == "" || localServer(rec.Server) {
			var err error
			sig, isJob, err = e.jobStatus(rec)
			if err != nil {
				sigErr = jobStateError{err: err}
				return
			}
		}
		if !isJob {
			st, ok, err := term.ProgramStatus(ctx, block)
			if err != nil {
				sigErr = err
				return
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
	}()
	go func() {
		defer wg.Done()
		if sem != nil {
			sem <- struct{}{}
			defer func() { <-sem }()
		}
		vt, vtErr = term.CaptureVT(ctx, block)
	}()
	wg.Wait()

	var obs watchdogObservation
	if vtErr == nil {
		obs.VT, obs.VTOk = vt, true
	}
	if sigErr != nil {
		obs.NoScreenErr = sigErr
		obs.FullErr = sigErr
		return obs
	}

	st := detect.Status{State: string(sig.State), Kind: sig.Kind, Msg: sig.Msg, App: sig.App, EffectiveApp: sig.EffectiveApp}
	if kind == "" {
		kind = core.Kind(detect.Identify(st))
	}
	tuning := detect.TuningFor(string(kind))

	vNo, err := detect.Evaluate(string(kind), detect.Input{Status: st})
	if err != nil {
		obs.NoScreenErr = err
	} else {
		obs.NoScreen = activitySnapshot{
			Activity: core.AssessActivity(tuning, core.ActivityEvidence{
				External: sig,
				Turn:     turn,
				Verdict:  vNo,
				Now:      now,
			}),
			External: sig,
			Turn:     turn,
			Verdict:  vNo,
		}
	}

	if vtErr != nil {
		obs.FullErr = vtErr
	} else {
		vFull, err := detect.Evaluate(string(kind), detect.Input{Status: st, Captured: true, VT: vt})
		if err != nil {
			obs.FullErr = err
		} else {
			obs.Full = activitySnapshot{
				Activity: core.AssessActivity(tuning, core.ActivityEvidence{
					External: sig,
					Turn:     turn,
					Verdict:  vFull,
					Now:      now,
				}),
				External: sig,
				Turn:     turn,
				Verdict:  vFull,
				VT:       vt,
			}
		}
	}
	return obs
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
