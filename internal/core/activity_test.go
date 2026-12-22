package core

import (
	"testing"
	"time"

	"github.com/loaful/corex/internal/detect"
)

func TestAssessActivity(t *testing.T) {
	t0 := time.Date(2026, 11, 26, 12, 0, 0, 0, time.UTC)
	approvePlan := ExternalSignal{
		Source: SignalRexStatus, State: StateBlocked, Kind: "permission",
		App: "antigravity", EffectiveApp: "antigravity", Msg: "Approve plan",
	}

	t.Run("an at-rest override resolves a blocked status to AtPrompt for empty and draft boxes", func(t *testing.T) {
		for _, box := range []detect.Box{detect.BoxEmpty, detect.BoxDraft} {
			got := AssessActivity(detect.TuningFor("agy"), ActivityEvidence{
				External: approvePlan,
				Verdict:  detect.Verdict{Screen: true, Box: box, Override: detect.OverrideAtRest},
			})
			ap, ok := got.(AtPrompt)
			if !ok || ap.Box != box || ap.RawState != StateIdle {
				t.Errorf("box=%s: got %#v, want AtPrompt{Box:%s, RawState:idle}", box, got, box)
			}
		}
	})

	t.Run("a blocked status with no override stays AwaitingUser", func(t *testing.T) {
		for name, v := range map[string]detect.Verdict{
			"artifact viewer (missing box)": {Screen: true, Box: detect.BoxMissing},
			"empty box, no override":        {Screen: true, Box: detect.BoxEmpty},
			"trust dialog":                  {Screen: true, Box: detect.BoxMissing, Dialog: detect.Dialog{Kind: detect.DialogTrust, Trust: detect.TrustFolder, Text: "Trust this folder?"}},
			"no screen captured":            {},
		} {
			got := AssessActivity(detect.TuningFor("agy"), ActivityEvidence{External: approvePlan, Verdict: v})
			au, ok := got.(AwaitingUser)
			if !ok || au.Kind != "permission" {
				t.Errorf("%s: got %#v, want AwaitingUser(permission)", name, got)
			}
		}
	})

	t.Run("a self-denying countdown is AwaitingUser{SelfDenying}", func(t *testing.T) {
		sig := ExternalSignal{Source: SignalRexStatus, State: StateBlocked, Kind: "permission"}
		got := AssessActivity(detect.TuningFor("claude"), ActivityEvidence{External: sig, Verdict: countdown(detect.BoxMissing)})
		if au, ok := got.(AwaitingUser); !ok || !au.SelfDenying {
			t.Fatalf("got %#v, want AwaitingUser{SelfDenying:true}", got)
		}
	})

	t.Run("claude self-denying countdown blocks DecideWrite even when OSC is absent, idle, done, or working", func(t *testing.T) {
		cases := []struct {
			name string
			ev   ActivityEvidence
		}{
			{
				name: "OSC absent with BoxMissing",
				ev:   ActivityEvidence{Verdict: countdown(detect.BoxMissing)},
			},
			{
				name: "OSC absent with defensive BoxEmpty",
				ev:   ActivityEvidence{Verdict: countdown(detect.BoxEmpty)},
			},
			{
				name: "OSC idle with TurnIdle",
				ev: ActivityEvidence{
					External: ExternalSignal{Source: SignalRexStatus, State: StateIdle, UpdatedAt: t0},
					Turn:     &TurnLedger{Seq: 1, Phase: TurnIdle, At: t0},
					Verdict:  countdown(detect.BoxEmpty),
				},
			},
			{
				name: "OSC done",
				ev: ActivityEvidence{
					External: ExternalSignal{Source: SignalRexStatus, State: StateDone, UpdatedAt: t0},
					Verdict:  countdown(detect.BoxEmpty),
				},
			},
			{
				name: "OSC working with TurnWorking",
				ev: ActivityEvidence{
					External: ExternalSignal{Source: SignalRexStatus, State: StateWorking, UpdatedAt: t0},
					Turn:     &TurnLedger{Seq: 1, Phase: TurnWorking, At: t0},
					Verdict:  countdown(detect.BoxMissing),
				},
			},
			{
				name: "supervisor at-rest",
				ev: ActivityEvidence{
					External: ExternalSignal{Source: SignalSupervisor, State: StateIdle, UpdatedAt: t0},
					Verdict:  countdown(detect.BoxEmpty),
				},
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				got := AssessActivity(detect.TuningFor(string(Claude)), tc.ev)
				au, ok := got.(AwaitingUser)
				if !ok || !au.SelfDenying {
					t.Fatalf("AssessActivity = %#v, want AwaitingUser{SelfDenying:true}", got)
				}
				if out, writeOK := DecideWrite(got); writeOK || out.Progress != Deferred || out.Code != "agent_blocked" {
					t.Fatalf("DecideWrite = (%+v, %v), want (deferred/agent_blocked, false)", out, writeOK)
				}
			})
		}
	})

	t.Run("supervisor signal is backed and authoritative", func(t *testing.T) {
		working := AssessActivity(detect.TuningFor(string(Claude)), ActivityEvidence{
			External: ExternalSignal{Source: SignalSupervisor, State: StateWorking, UpdatedAt: t0},
		})
		if it, ok := working.(InTurn); !ok || !it.Backed || it.Source != SignalSupervisor {
			t.Fatalf("supervisor working: got %#v", working)
		}
		idle := AssessActivity(detect.TuningFor(string(Claude)), ActivityEvidence{
			External: ExternalSignal{Source: SignalSupervisor, State: StateIdle},
			Verdict:  detect.Verdict{Screen: true, Box: detect.BoxEmpty},
		})
		if ap, ok := idle.(AtPrompt); !ok || ap.Box != detect.BoxEmpty || ap.Source != SignalSupervisor {
			t.Fatalf("supervisor idle: got %#v", idle)
		}
	})

	t.Run("trust dialog outranks working and absent status", func(t *testing.T) {
		for _, st := range []AgentState{StateWorking, StateIdle, StateAbsent} {
			sig := ExternalSignal{State: st}
			if st != StateAbsent {
				sig.Source = SignalRexStatus
			}
			got := AssessActivity(detect.TuningFor(string(Codex)), ActivityEvidence{
				External: sig,
				Verdict:  detect.Verdict{Screen: true, Box: detect.BoxMissing, Dialog: detect.Dialog{Kind: detect.DialogTrust, Trust: detect.TrustHooks, Text: "Hooks need review"}},
			})
			au, ok := got.(AwaitingUser)
			if !ok || au.Cause != AwaitTrust || au.Trust != detect.TrustHooks || au.TrustText != "Hooks need review" || ActivityObservationFrom(au, time.Time{}).Kind != TrustScreenKind {
				t.Errorf("state=%q: got %#v, want AwaitingUser(trust_screen)", st, got)
			}
		}
	})

	t.Run("absent and unrecognized states yield Unknown", func(t *testing.T) {
		absent := AssessActivity(detect.TuningFor(string(Codex)), ActivityEvidence{
			Verdict: detect.Verdict{Screen: true, Box: detect.BoxEmpty},
		})
		if u, ok := absent.(Unknown); !ok || u.Why != "no_signal" || u.Box != detect.BoxEmpty {
			t.Fatalf("absent: got %#v", absent)
		}
		weird := AssessActivity(detect.TuningFor(string(Codex)), ActivityEvidence{
			External: ExternalSignal{Source: SignalRexStatus, State: "thinking"},
		})
		if u, ok := weird.(Unknown); !ok || u.Unrecognized != "thinking" {
			t.Fatalf("unrecognized: got %#v", weird)
		}
	})

	t.Run("ActivityObservationFrom keeps wire states backwards-compatible", func(t *testing.T) {
		for _, tc := range []struct {
			act      AgentActivity
			wantSt   AgentState
			wantKind string
			wantSrc  string
		}{
			{InTurn{Source: SignalRexStatus}, StateWorking, "", "rex_status"},
			{InTurn{Backed: true, Source: SignalTurnLedger}, StateWorking, "", "turn_ledger"},
			{InTurn{Backed: true, Source: SignalSupervisor}, StateWorking, "", "supervisor"},
			{AtPrompt{Source: SignalRexStatus, RawState: StateDone}, StateDone, "", "rex_status"},
			{AtPrompt{Source: SignalSupervisor, RawState: StateIdle}, StateIdle, "", "supervisor"},
			{AtPrompt{Source: SignalTurnLedger, RawState: StateIdle}, StateIdle, "", "turn_ledger"},
			{AwaitingUser{Kind: "permission", Source: SignalRexStatus}, StateBlocked, "permission", "rex_status"},
			{Unknown{Why: "no_signal"}, StateAbsent, "", "rex_status"},
			{Unknown{Why: "unknown_state:thinking", Unrecognized: "thinking", Source: SignalRexStatus}, "thinking", "", "rex_status"},
		} {
			obs := ActivityObservationFrom(tc.act, t0)
			if obs.State != tc.wantSt || obs.Kind != tc.wantKind || obs.Source != tc.wantSrc {
				t.Errorf("%#v -> %+v, want state=%q kind=%q src=%q", tc.act, obs, tc.wantSt, tc.wantKind, tc.wantSrc)
			}
		}
	})

	t.Run("TurnLedger precedence rules", func(t *testing.T) {
		t1 := t0.Add(10 * time.Second)
		t2 := t0.Add(20 * time.Second)

		// Rule 1: supervisor and modal blocked / trust outrank TurnWorking and TurnIdle.
		if got := AssessActivity(detect.TuningFor(string(Claude)), ActivityEvidence{
			External: ExternalSignal{Source: SignalSupervisor, State: StateWorking, UpdatedAt: t1},
			Turn:     &TurnLedger{Seq: 1, Phase: TurnIdle, At: t2},
		}); func() bool { it, ok := got.(InTurn); return !ok || !it.Backed || it.Source != SignalSupervisor }() {
			t.Errorf("supervisor must outrank TurnIdle: got %#v", got)
		}
		if got := AssessActivity(detect.TuningFor(string(Agy)), ActivityEvidence{
			External: ExternalSignal{Source: SignalRexStatus, State: StateBlocked, Kind: "permission", Msg: "Approve bash"},
			Turn:     &TurnLedger{Seq: 1, Phase: TurnWorking, At: t1},
			Verdict:  detect.Verdict{Screen: true, Box: detect.BoxEmpty},
		}); func() bool { _, ok := got.(AwaitingUser); return !ok }() {
			t.Errorf("modal blocked must outrank TurnWorking: got %#v", got)
		}
		if got := AssessActivity(detect.TuningFor(string(Agy)), ActivityEvidence{
			External: ExternalSignal{Source: SignalRexStatus, State: StateWorking, UpdatedAt: t0},
			Turn:     &TurnLedger{Seq: 1, Phase: TurnWorking, At: t1},
			Verdict:  detect.Verdict{Screen: true, Box: detect.BoxMissing, Dialog: detect.Dialog{Kind: detect.DialogTrust, Trust: detect.TrustFolder, Text: "Trust this folder?"}},
		}); func() bool { _, ok := got.(AwaitingUser); return !ok }() {
			t.Errorf("trust screen must outrank TurnWorking: got %#v", got)
		}

		// Rule 2: TurnWorking -> InTurn{Backed:true}, healed to AtPrompt only by newer at-rest OSC.
		if got := AssessActivity(detect.TuningFor(string(Agy)), ActivityEvidence{
			External: ExternalSignal{Source: SignalRexStatus, State: StateIdle, UpdatedAt: t0},
			Turn:     &TurnLedger{Seq: 1, Phase: TurnWorking, At: t1},
			Verdict:  detect.Verdict{Screen: true, Box: detect.BoxEmpty},
		}); func() bool { it, ok := got.(InTurn); return !ok || !it.Backed || it.Source != SignalTurnLedger }() {
			t.Errorf("older OSC idle must not heal TurnWorking: got %#v", got)
		}
		if got := AssessActivity(detect.TuningFor(string(Agy)), ActivityEvidence{
			External: ExternalSignal{Source: SignalRexStatus, State: StateIdle, UpdatedAt: t2},
			Turn:     &TurnLedger{Seq: 1, Phase: TurnWorking, At: t1},
			Verdict:  detect.Verdict{Screen: true, Box: detect.BoxEmpty},
		}); func() bool { ap, ok := got.(AtPrompt); return !ok || ap.Box != detect.BoxEmpty }() {
			t.Errorf("newer OSC idle must heal TurnWorking to AtPrompt: got %#v", got)
		}

		// Rule 3: TurnIdle -> AtPrompt for agy even with newer OSC working; for Codex/Claude newer OSC working yields unbacked InTurn.
		if got := AssessActivity(detect.TuningFor(string(Agy)), ActivityEvidence{
			External: ExternalSignal{Source: SignalRexStatus, State: StateWorking, UpdatedAt: t2},
			Turn:     &TurnLedger{Seq: 1, Phase: TurnIdle, At: t1},
			Verdict:  detect.Verdict{Screen: true, Box: detect.BoxEmpty},
		}); func() bool { ap, ok := got.(AtPrompt); return !ok || ap.Box != detect.BoxEmpty }() {
			t.Errorf("agy TurnIdle must ignore OSC working (OSCWorkingIsTurn=false): got %#v", got)
		}
		if got := AssessActivity(detect.TuningFor(string(Codex)), ActivityEvidence{
			External: ExternalSignal{Source: SignalRexStatus, State: StateWorking, UpdatedAt: t2},
			Turn:     &TurnLedger{Seq: 1, Phase: TurnIdle, At: t1},
			Verdict:  detect.Verdict{Screen: true, Box: detect.BoxEmpty},
		}); func() bool { it, ok := got.(InTurn); return !ok || it.Backed || it.Source != SignalRexStatus }() {
			t.Errorf("codex TurnIdle with newer OSC working must return unbacked InTurn: got %#v", got)
		}
		if got := AssessActivity(detect.TuningFor(string(Codex)), ActivityEvidence{
			External: ExternalSignal{Source: SignalRexStatus, State: StateWorking, UpdatedAt: t0},
			Turn:     &TurnLedger{Seq: 1, Phase: TurnIdle, At: t1},
			Verdict:  detect.Verdict{Screen: true, Box: detect.BoxEmpty},
		}); func() bool { ap, ok := got.(AtPrompt); return !ok || ap.Box != detect.BoxEmpty }() {
			t.Errorf("codex TurnIdle with older OSC working must remain AtPrompt: got %#v", got)
		}

		// Rule 3b: background work of a settled turn leaves the agent at its
		// prompt, opens no turn of its own, and ends none that is open.
		background := func(turn *TurnLedger) AgentActivity {
			return AssessActivity(detect.TuningFor(string(Claude)), ActivityEvidence{
				External: ExternalSignal{Source: SignalRexStatus, State: StateWorking, UpdatedAt: t2},
				Turn:     turn,
				Verdict:  detect.Verdict{Screen: true, Box: detect.BoxEmpty, BackgroundWork: true},
			})
		}
		if got := background(&TurnLedger{Seq: 1, Phase: TurnIdle, At: t1}); got != (AtPrompt{Box: detect.BoxEmpty, Source: SignalTurnLedger, RawState: StateIdle}) {
			t.Errorf("background work after TurnIdle must be AtPrompt: got %#v", got)
		}
		if got, ok := background(&TurnLedger{Seq: 1, Phase: TurnWorking, At: t1}).(InTurn); !ok || !got.Backed {
			t.Errorf("background work must not end TurnWorking: got %#v", got)
		}
		if got, ok := background(nil).(InTurn); !ok || got.Backed {
			t.Errorf("background work with no ledger backs no prompt: got %#v", got)
		}

		// Rule 2b (MaxQuiet): TurnWorking quiet past the tuning's MaxQuiet degrades
		// to Unknown{Why:"stale_quiet"} and projects to backwards-compatible absent.
		agyProf := detect.TuningFor(string(Agy))
		if got := AssessActivity(agyProf, ActivityEvidence{
			External: ExternalSignal{Source: SignalRexStatus, State: StateWorking, UpdatedAt: t0},
			Turn:     &TurnLedger{Seq: 1, Phase: TurnWorking, At: t1},
			Verdict:  detect.Verdict{Screen: true, Box: detect.BoxEmpty},
			Now:      t1.Add(agyProf.MaxQuiet - time.Second),
		}); func() bool { it, ok := got.(InTurn); return !ok || !it.Backed }() {
			t.Errorf("TurnWorking before MaxQuiet must stay backed InTurn: got %#v", got)
		}
		stale := AssessActivity(agyProf, ActivityEvidence{
			External: ExternalSignal{Source: SignalRexStatus, State: StateWorking, UpdatedAt: t0},
			Turn:     &TurnLedger{Seq: 1, Phase: TurnWorking, At: t1},
			Verdict:  detect.Verdict{Screen: true, Box: detect.BoxEmpty},
			Now:      t1.Add(agyProf.MaxQuiet),
		})
		if u, ok := stale.(Unknown); !ok || u.Why != "stale_quiet" || u.Source != SignalTurnLedger {
			t.Errorf("TurnWorking at MaxQuiet must degrade to Unknown(stale_quiet): got %#v", stale)
		}
		if obs := ActivityObservationFrom(stale, t1.Add(agyProf.MaxQuiet)); obs.State != StateAbsent {
			t.Errorf("stale_quiet wire state=%q, want StateAbsent", obs.State)
		}
	})
}

// countdown is a verdict holding a self-denying permission countdown.
func countdown(box detect.Box) detect.Verdict {
	return detect.Verdict{Screen: true, Box: box, Dialog: detect.Dialog{Kind: detect.DialogPermissionCountdown, SelfDenying: true}}
}
