package app

import (
	"bytes"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/fault"
	"github.com/loaful/corex/internal/out"
)

func TestNonMailGuardsMatchErrRefusedWithoutGatewayPrefix(t *testing.T) {
	cases := []struct {
		name       string
		err        error
		wantCode   fault.Code
		wantReason string
	}{
		{
			name:       "humanRefused",
			err:        humanRefused(GuardHumanOnly, "only the user runs this"),
			wantCode:   fault.GuardDenied,
			wantReason: GuardHumanOnly,
		},
		{
			name:       "operatorRefused",
			err:        operatorRefused(GuardOperatorOnly, "epic member cannot operate epics"),
			wantCode:   fault.GuardDenied,
			wantReason: GuardOperatorOnly,
		},
		{
			name:       "approverRefused",
			err:        approverRefused(GuardUnattended, "cannot approve amendments"),
			wantCode:   fault.GuardDenied,
			wantReason: GuardUnattended,
		},
		{
			name:       "consultFenceRefused",
			err:        consultFenceRefused("consultants cannot run this command"),
			wantCode:   fault.GuardDenied,
			wantReason: GuardConsult,
		},
		{
			name:       "admissionRefused_session_pure",
			err:        admissionRefused(core.SessionFacts{}, "codex-01", "", "", core.ReasonSessionPure),
			wantCode:   fault.GuardDenied,
			wantReason: core.ReasonSessionPure,
		},
		{
			name:       "refusal_helper",
			err:        refusal(fault.PermissionDenied, "refused", "only the Epic's lead can write its view"),
			wantCode:   fault.PermissionDenied,
			wantReason: "refused",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if !errors.Is(tc.err, ErrRefused) {
				t.Fatalf("errors.Is(%v, ErrRefused) = false, want true", tc.err)
			}
			if strings.Contains(tc.err.Error(), ErrRefused.Error()) {
				t.Errorf("error message %q contains gateway prefix %q", tc.err.Error(), ErrRefused.Error())
			}
			f, ok := fault.As(tc.err)
			if !ok {
				t.Fatalf("fault.As(%v) = false, want true", tc.err)
			}
			if f.Code != tc.wantCode {
				t.Errorf("code = %q, want %q", f.Code, tc.wantCode)
			}
			if f.Details["reason"] != tc.wantReason {
				t.Errorf("details.reason = %v, want %q", f.Details["reason"], tc.wantReason)
			}
			for _, forbidden := range []string{"(L2)", "(L3)"} {
				if strings.Contains(f.Message, forbidden) || strings.Contains(f.Hint, forbidden) {
					t.Errorf("message/hint contains %q: msg=%q hint=%q", forbidden, f.Message, f.Hint)
				}
			}
		})
	}
}

func TestGatewayRefusedUsesPlainLanguageAndPreservesReasonDetail(t *testing.T) {
	reasons := []string{
		core.ReasonConsultIsolated,
		core.ReasonFenced,
		core.ReasonPersonalOnly,
		core.ReasonNotLinked,
		core.ReasonUnplaced,
		core.ReasonCrossEpic,
		core.ReasonUnverified,
		core.ReasonRelayNotLinked,
		core.ReasonUnreadableHeader,
	}

	for _, reason := range reasons {
		err := refused("send from claude-01 to codex-02", core.Decision{Reason: reason})
		if !errors.Is(err, ErrRefused) {
			t.Errorf("reason %s: errors.Is(err, ErrRefused) = false", reason)
		}
		if strings.Contains(err.Error(), reason) {
			t.Errorf("reason %s: visible message %q contains raw snake_case token", reason, err.Error())
		}
		if strings.Contains(err.Error(), ErrRefused.Error()) {
			t.Errorf("reason %s: visible message %q contains gateway prefix", reason, err.Error())
		}
		f, ok := fault.As(err)
		if !ok {
			t.Fatalf("reason %s: fault.As = false", reason)
		}
		if f.Code != fault.PermissionDenied {
			t.Errorf("reason %s: code = %q, want %q", reason, f.Code, fault.PermissionDenied)
		}
		if f.Details["reason"] != reason {
			t.Errorf("reason %s: details.reason = %v, want %q", reason, f.Details["reason"], reason)
		}
		if !strings.Contains(f.Message, core.DescribeReason(reason)) {
			t.Errorf("reason %s: message %q does not include DescribeReason %q", reason, f.Message, core.DescribeReason(reason))
		}
	}
}

func TestSummonRefusalPreservesClassificationWithoutTierLabels(t *testing.T) {
	for _, tc := range []struct {
		name       string
		check      core.SummonCheck
		wantReason string
	}{
		{"personal", core.GuardSummoner(core.PersonalRole), "personal_summoner"},
		{"hub", core.GuardHubSummoner(true), "hub_session"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := SummonRefusal(tc.check.Reason)
			if f.Code != fault.PermissionDenied {
				t.Errorf("code = %q, want %q", f.Code, fault.PermissionDenied)
			}
			if f.Details["reason"] != tc.wantReason {
				t.Errorf("details.reason = %v, want %q", f.Details["reason"], tc.wantReason)
			}
			if f.NextAction != core.EpicOpenCommand {
				t.Errorf("next_action = %q, want %q", f.NextAction, core.EpicOpenCommand)
			}
			for _, forbidden := range []string{"(L2)", "(L3)"} {
				if strings.Contains(f.Message, forbidden) || strings.Contains(f.Hint, forbidden) {
					t.Errorf("SummonRefusal contains %q: msg=%q hint=%q", forbidden, f.Message, f.Hint)
				}
			}
		})
	}
}

func TestLifecycleAndEnvironmentErrorsPlainLanguage(t *testing.T) {
	t.Run("ErrNotInRex", func(t *testing.T) {
		f := Classify(ErrNotInRex)
		if f.Code != fault.FailedPrecondition {
			t.Errorf("code = %q, want %q", f.Code, fault.FailedPrecondition)
		}
		if f.Details["reason"] != "not_in_rex" {
			t.Errorf("details.reason = %v, want not_in_rex", f.Details["reason"])
		}
		if strings.Contains(f.Message, "REX_BLOCK is unset") {
			t.Errorf("message %q still contains REX_BLOCK is unset", f.Message)
		}
		if !strings.Contains(f.Message, "Rex terminal pane") {
			t.Errorf("message %q should explain running inside a Rex terminal pane", f.Message)
		}
	})

	t.Run("StaleLeaseError", func(t *testing.T) {
		for _, reason := range []string{"agent_gone", "incarnation_gone"} {
			se := &StaleLeaseError{
				Session:    "conv-1",
				Handle:     "codex-01",
				Block:      "block:1",
				RexSession: "session:hub",
				PID:        4242,
				Reason:     reason,
			}
			f := Classify(se)
			if f.Code != fault.NoIdentity {
				t.Errorf("code = %q, want %q", f.Code, fault.NoIdentity)
			}
			if f.Details["reason"] != "stale_lease" {
				t.Errorf("details.reason = %v, want stale_lease", f.Details["reason"])
			}
			if f.Details["lease_session"] != "session:hub" {
				t.Errorf("details.lease_session = %v, want session:hub", f.Details["lease_session"])
			}
			for _, forbidden := range []string{"stale lease", "agent_gone", "incarnation_gone"} {
				if strings.Contains(strings.ToLower(f.Message), forbidden) || strings.Contains(strings.ToLower(f.Hint), forbidden) {
					t.Errorf("StaleLeaseError(%s) leaks %q: msg=%q hint=%q", reason, forbidden, f.Message, f.Hint)
				}
			}
		}
	})

	t.Run("validateReminderSend_wakerless_harness", func(t *testing.T) {
		code, err := validateReminderSend(agent{Handle: "pi-01", Kind: core.Pi, Role: core.PersonalRole}, []core.Handle{"claude-02"}, true)
		if code != 1 || err == nil {
			t.Fatalf("validateReminderSend = %d, %v; want error", code, err)
		}
		f, ok := fault.As(err)
		if !ok {
			t.Fatalf("fault.As(%v) = false", err)
		}
		if f.Code != fault.FailedPrecondition {
			t.Errorf("code = %q, want %q", f.Code, fault.FailedPrecondition)
		}
		if f.Details["reason"] != "wakerless_harness" {
			t.Errorf("details.reason = %v, want wakerless_harness", f.Details["reason"])
		}
		for _, forbidden := range []string{"amq wake daemon", "promoted"} {
			if strings.Contains(strings.ToLower(f.Message), forbidden) {
				t.Errorf("message %q contains forbidden jargon %q", f.Message, forbidden)
			}
		}
	})

	t.Run("validateReminderSend_consultant", func(t *testing.T) {
		code, err := validateReminderSend(agent{Handle: "codex-09", Kind: core.Codex, Role: core.ConsultantRole}, []core.Handle{"claude-02"}, true)
		if code != 1 || !errors.Is(err, ErrRefused) {
			t.Fatalf("validateReminderSend = %d, %v; want ErrRefused", code, err)
		}
		f, ok := fault.As(err)
		if !ok || f.Details["reason"] != core.ReasonConsultIsolated {
			t.Fatalf("details = %v, want reason %s", f, core.ReasonConsultIsolated)
		}
		if strings.Contains(f.Message, core.ReasonConsultIsolated) || strings.Contains(f.Message, ErrRefused.Error()) {
			t.Errorf("message %q leaks raw token or gateway prefix", f.Message)
		}
	})
}

func TestHumanAndMachineOutputSharePlainLanguageCopy(t *testing.T) {
	f := operatorRefused(GuardOperatorOnly, "an Epic member cannot close Epics")

	var machineOut, machineErr bytes.Buffer
	mCode := out.Printer{
		Streams: out.Streams{Stdout: &machineOut, Stderr: &machineErr},
		Mode:    out.Machine,
		Verb:    "epic close",
	}.Emit(out.Response{Err: f})

	var humanOut, humanErr bytes.Buffer
	hCode := out.Printer{
		Streams: out.Streams{Stdout: &humanOut, Stderr: &humanErr},
		Mode:    out.Human,
		Verb:    "epic close",
	}.Emit(out.Response{Err: f})

	if mCode != fault.ExitCode(fault.GuardDenied) || hCode != mCode {
		t.Fatalf("exit codes machine=%d human=%d, want %d", mCode, hCode, fault.ExitCode(fault.GuardDenied))
	}

	var env struct {
		OK    bool `json:"ok"`
		V     int  `json:"v"`
		Error struct {
			Code    string         `json:"code"`
			Message string         `json:"message"`
			Hint    string         `json:"hint"`
			Details map[string]any `json:"details"`
		} `json:"error"`
	}
	if err := json.Unmarshal(machineOut.Bytes(), &env); err != nil {
		t.Fatalf("unmarshal machine JSON %q: %v", machineOut.String(), err)
	}
	if env.OK || env.V != out.Version {
		t.Fatalf("envelope ok=%v v=%d, want false/%d", env.OK, env.V, out.Version)
	}
	if env.Error.Message != f.Message || env.Error.Hint != f.Hint {
		t.Errorf("machine error msg/hint = %q / %q, want %q / %q", env.Error.Message, env.Error.Hint, f.Message, f.Hint)
	}
	if strings.Contains(env.Error.Message, ErrRefused.Error()) {
		t.Errorf("machine error message %q contains gateway prefix", env.Error.Message)
	}
	if !strings.Contains(humanErr.String(), f.Message) || !strings.Contains(humanErr.String(), f.Hint) {
		t.Errorf("human stderr %q does not contain message %q and hint %q", humanErr.String(), f.Message, f.Hint)
	}
	if strings.Contains(humanErr.String(), ErrRefused.Error()) {
		t.Errorf("human stderr %q contains gateway prefix", humanErr.String())
	}
}
