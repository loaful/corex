package core

import (
	"strings"
	"testing"
)

func TestDescribeReasonCoversAllConstantsInPlainLanguage(t *testing.T) {
	reasons := []string{
		ReasonSelf,
		ReasonSameEpic,
		ReasonPersonalPeer,
		ReasonPersonalConsult,
		ReasonConsultIsolated,
		ReasonOutside,
		ReasonFenced,
		ReasonPersonalOnly,
		ReasonNotLinked,
		ReasonUnplaced,
		ReasonCrossEpic,
		ReasonUnverified,
		ReasonNotify,
		ReasonOperatorRelay,
		ReasonRelayNotLinked,
		ReasonUnreadableHeader,
	}

	fallback := DescribeReason("unknown_policy_token")
	if fallback == "" || strings.Contains(fallback, "_") {
		t.Fatalf("fallback DescribeReason = %q, want non-empty plain language", fallback)
	}

	for _, reason := range reasons {
		desc := DescribeReason(reason)
		if desc == "" {
			t.Errorf("DescribeReason(%q) returned empty string", reason)
		}
		if desc == fallback {
			t.Errorf("DescribeReason(%q) fell through to default %q", reason, fallback)
		}
		if desc == reason || (strings.Contains(reason, "_") && strings.Contains(desc, reason)) {
			t.Errorf("DescribeReason(%q) = %q leaks raw reason token", reason, desc)
		}
		if strings.Contains(desc, "_") {
			t.Errorf("DescribeReason(%q) = %q contains snake_case token", reason, desc)
		}
	}
}

func TestTierLabelsAbsentFromSummonAndAdmissionCopy(t *testing.T) {
	copies := []struct {
		name string
		text string
	}{
		{"GuardSummoner(personal)", GuardSummoner(PersonalRole).Reason},
		{"GuardSummoner(consultant)", GuardSummoner(ConsultantRole).Reason},
		{"GuardHubSummoner(true)", GuardHubSummoner(true).Reason},
		{"HubRefusalNotice", HubRefusalNotice},
	}

	for _, c := range copies {
		if c.text == "" {
			t.Errorf("%s is empty", c.name)
		}
		for _, forbidden := range []string{"(L2)", "(L3)"} {
			if strings.Contains(c.text, forbidden) {
				t.Errorf("%s = %q contains forbidden tier label %q", c.name, c.text, forbidden)
			}
		}
	}
}
