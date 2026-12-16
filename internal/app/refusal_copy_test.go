package app

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/fault"
)

// Every refusal says what was refused without the "refused by the gateway"
// prefix, which named the mail gateway for guards, busy agents, and
// confirmations alike; each still matches ErrRefused and keeps its code
// and details.reason.
func TestRefusalsMatchErrRefusedWithoutTheGatewayPrefix(t *testing.T) {
	for _, c := range []struct {
		name   string
		err    error
		code   fault.Code
		reason string
	}{
		{"humanRefused", humanRefused(GuardHumanOnly, "only the user runs this"), fault.GuardDenied, GuardHumanOnly},
		{"operatorRefused", operatorRefused(GuardOperatorOnly, "an Epic member operates no Epic"), fault.GuardDenied, GuardOperatorOnly},
		{"approverRefused", approverRefused(GuardUnattended, "cannot approve amendments"), fault.GuardDenied, GuardUnattended},
		{"consultFenceRefused", consultFenceRefused("a consultant runs no %s", "trust grant"), fault.GuardDenied, GuardConsult},
		{"admissionRefused", admissionRefused(core.SessionFacts{}, "codex-01", "", "", core.ReasonSessionPure), fault.GuardDenied, core.ReasonSessionPure},
		{"refusal", refusal(fault.PermissionDenied, "refused", "only the Epic's lead writes its view"), fault.PermissionDenied, "refused"},
		{"refused", refused("claude-01 to codex-02", core.Decision{Reason: core.ReasonCrossEpic}), fault.PermissionDenied, core.ReasonCrossEpic},
	} {
		if !errors.Is(c.err, ErrRefused) {
			t.Errorf("%s: %v does not match ErrRefused", c.name, c.err)
		}
		if strings.Contains(c.err.Error(), ErrRefused.Error()) {
			t.Errorf("%s: %q carries the gateway prefix", c.name, c.err.Error())
		}
		f, ok := fault.As(c.err)
		if !ok || f.Code != c.code || f.Details["reason"] != c.reason {
			t.Errorf("%s: %+v, want %s %s", c.name, f, c.code, c.reason)
		}
	}
}

// A gateway decision keeps its snake_case reason in the message a person
// reads, the code docs/design.md cites refusals by.
func TestGatewayRefusalKeepsItsReasonInTheMessage(t *testing.T) {
	for _, reason := range []string{core.ReasonConsultIsolated, core.ReasonFenced, core.ReasonPersonalOnly, core.ReasonNotLinked, core.ReasonUnplaced, core.ReasonCrossEpic, core.ReasonUnverified, core.ReasonRelayNotLinked, core.ReasonUnreadableHeader} {
		err := refused("claude-01 to codex-02", core.Decision{Reason: reason})
		if got := err.Error(); got != "claude-01 to codex-02 ("+reason+")" {
			t.Errorf("%s: %q", reason, got)
		}
		if f := Classify(err); f.Code != fault.PermissionDenied || f.Details["reason"] != reason {
			t.Errorf("%s: classified %+v", reason, f)
		}
	}
}

// A refusal used to reach Classify as text, so a message that happened to
// hold "no AMQ identity" (here, the goal file's name) classified as
// no_identity. Typed, it is permission_denied with reason refused.
func TestARefusalIsNotClassifiedByItsText(t *testing.T) {
	e, _, _, goal := openEpicWorld(t)
	missing := filepath.Join(filepath.Dir(goal), "no AMQ identity.md")
	if _, err := os.Stat(missing); err == nil {
		t.Fatal("the goal exists")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, err := e.OpenEpicFor(ctx, theUser, EpicRequest{Name: "x", Dir: filepath.Dir(goal), Goal: missing, DryRun: true})
	f := Classify(err)
	if f.Code != fault.PermissionDenied || f.Details["reason"] != "refused" || !errors.Is(err, ErrRefused) || strings.Contains(f.Message, ErrRefused.Error()) {
		t.Fatalf("%v: %+v", err, f)
	}
}
