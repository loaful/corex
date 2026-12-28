package core

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/loaful/corex/internal/detect"
)

func deferral(at time.Time, r Reason) Attempt {
	return Attempt{At: at, Outcome: Outcome{Progress: Deferred, Code: r.Code, Why: r.Why}}
}

// A report says the cause in words beside its code, which it leaves alone.
func TestAReportSaysTheCauseBesideItsCode(t *testing.T) {
	now := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	for r, words := range reasonWords {
		h := []Attempt{deferral(now.Add(-40*time.Second), r), deferral(now.Add(-12*time.Second), r)}
		c := CauseOf(h, now.Add(-40*time.Second))
		if !c.Known || c.Codes() != r.Code || c.Sentence() != words {
			t.Errorf("%v: known %v codes %q sentence %q", r, c.Known, c.Codes(), c.Sentence())
		}
		subject, body := WatchdogReport(Peer{Handle: "codex-02", Kind: Codex}, Episode{}, ReportUndelivered, "", c, nil, now)
		if subject != "watchdog: codex-02 undelivered" || !strings.Contains(body, "stuck: undelivered.") {
			t.Errorf("%v: the report code changed: %q\n%s", r, subject, body)
		}
		if !strings.Contains(body, "Cause: "+r.name()+". "+words) || !strings.Contains(body, "12s ago") {
			t.Errorf("%v: the report does not say the cause:\n%s", r, body)
		}
	}
}

func TestAnUnknownCauseIsSaidToBeUnknown(t *testing.T) {
	now := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	for name, h := range map[string][]Attempt{
		"a code with no words":              {deferral(now, Reason{Code: "from_a_later_corex"})},
		"an unknown state with no reason":   {deferral(now, Reason{Code: CodeAgentStateUnknown})},
		"no doorbell on record":             nil,
		"one known and one unknown in turn": {deferral(now, Reason{Code: CodeRexError}), deferral(now, Reason{Code: "from_a_later_corex"})},
	} {
		c := CauseOf(h, now)
		_, body := WatchdogReport(Peer{Handle: "codex-02", Kind: Codex}, Episode{}, ReportUndelivered, "", c, nil, now)
		if c.Known || !strings.Contains(strings.ToLower(c.Sentence()), "the cause is unknown") || !strings.Contains(strings.ToLower(body), "the cause is unknown") {
			t.Errorf("%s: known %v, sentence %q, report:\n%s", name, c.Known, c.Sentence(), body)
		}
	}
}

// Doorbells that failed for alternating reasons name each once, latest
// first, and none from before the run.
func TestAlternatingReasonsAreEachNamed(t *testing.T) {
	now := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	ago := func(s int) time.Time { return now.Add(-time.Duration(s) * time.Second) }
	h := []Attempt{
		{At: ago(300), Outcome: Outcome{Progress: Accepted, Basis: ByStatusEdge}},
		deferral(ago(200), Reason{Code: CodeDraftInBox}),
		deferral(ago(40), Reason{Code: CodeNotSubmitted}),
		deferral(ago(20), Reason{Code: CodeUnconfirmed}),
		deferral(ago(5), Reason{Code: CodeNotSubmitted}),
	}
	c := CauseOf(h, ago(40))
	if c.Codes() != "not_submitted, unconfirmed" || !c.Known {
		t.Fatalf("codes %q known %v", c.Codes(), c.Known)
	}
	if c.Accepted == nil || c.Accepted.Basis != ByStatusEdge || !c.Accepted.At.Equal(ago(300)) {
		t.Fatalf("last accepted %+v", c.Accepted)
	}
	_, body := WatchdogReport(Peer{Handle: "codex-02", Kind: Codex}, Episode{}, ReportUndelivered, "", c, nil, now)
	for _, want := range []string{"- not_submitted. ", "- unconfirmed. ", "Last accepted doorbell: 5m ago; its status then rose to working."} {
		if strings.Count(body, want) != 1 {
			t.Errorf("want one %q in:\n%s", want, body)
		}
	}
}

// What an acceptance rests on is recorded, and only a turn or status edge is
// worded as a delivery.
func TestEachAcceptanceBasis(t *testing.T) {
	for _, tc := range []struct {
		basis     AcceptBasis
		confirm   *Confirmation
		delivered bool
	}{
		{ByTurnLedger, &Confirmation{PreOSCReports: true, PreTurnSeq: 1, PostTurnSeq: 2}, true},
		{ByStatusEdge, &Confirmation{PreOSCReports: true, PostOSCWorking: true}, true},
		{ByBoxEmptied, &Confirmation{EmptiedTwice: true}, false},
		{ByBoxEmptied, &Confirmation{PreOSCReports: true, PreOSCWorking: true, EmptiedTwice: true}, false},
		{ByNothingUnread, nil, false},
		{"", nil, false}, // a line written before the basis was recorded
	} {
		o := Outcome{Progress: Accepted, Basis: tc.basis}
		if tc.confirm != nil {
			if o, _ = DecideConfirm(*tc.confirm); o.Progress != Accepted || o.Basis != tc.basis {
				t.Errorf("DecideConfirm(%+v) = %+v, want accepted on %s", *tc.confirm, o, tc.basis)
			}
		}
		why, over := EpisodeEnd(1, []Attempt{{Outcome: o}})
		if !over || strings.Contains(why, "delivered") != tc.delivered || !strings.Contains(why, string(tc.basis)) {
			t.Errorf("basis %q ends the episode (%v) as %q, want delivered %v", tc.basis, over, why, tc.delivered)
		}
		c := CauseOf([]Attempt{{Outcome: o}, deferral(time.Time{}, Reason{Code: CodeRexError})}, time.Time{})
		_, body := WatchdogReport(Peer{Handle: "codex-02", Kind: Codex}, Episode{}, ReportUndelivered, "", c, nil, time.Time{})
		if !strings.Contains(body, "Last accepted doorbell: 0s ago; "+tc.basis.words()+".") || strings.Contains(body, "delivered (") {
			t.Errorf("basis %q in a report:\n%s", tc.basis, body)
		}
	}
	if why, over := EpisodeEnd(0, nil); !over || strings.Contains(why, "delivered") {
		t.Errorf("a drained inbox ends the episode (%v) as %q", over, why)
	}
	if why, over := EpisodeEnd(1, []Attempt{deferral(time.Time{}, Reason{Code: CodeRexError})}); over {
		t.Errorf("a deferral ended the episode: %q", why)
	}
}

// Who owns the status record is told as a fact, and text the program chose
// never gets into the record.
func TestSeenTellsTheStatusOwnerAndTheScreen(t *testing.T) {
	const agent = 100
	screen := func(v detect.Verdict) detect.Verdict { v.Screen = true; return v }
	for _, tc := range []struct {
		sig  ExternalSignal
		v    detect.Verdict
		want string
	}{
		{ExternalSignal{Source: SignalRexStatus, State: StateWorking, OwnerPID: agent}, screen(detect.Verdict{Box: detect.BoxEmpty, RuleID: "codex.box"}),
			"its status was working, from its own process (pid 100); its screen showed an empty input box (rule codex.box)"},
		{ExternalSignal{Source: SignalRexStatus, State: StateError, OwnerPID: 77}, screen(detect.Verdict{RuleID: detect.RuleNoBox}),
			"its status was error, from process 77, not its own (pid 100); its screen showed no input box and no dialog corex recognises (rule no_box)"},
		{ExternalSignal{Source: SignalRexStatus, State: StateDone}, screen(detect.Verdict{Box: detect.BoxDraft}),
			"its status was done, from a process Rex did not name; its screen showed an input box holding unsent text"},
		{ExternalSignal{Source: SignalSupervisor, State: StateIdle}, screen(detect.Verdict{Dialog: detect.Dialog{Kind: detect.DialogTrust, Text: "MARKER"}}),
			"Claude Code's supervisor reported it idle; its screen showed a trust dialog"},
		{ExternalSignal{Source: SignalRexStatus, State: "MARKER", Kind: "MARKER", Msg: "MARKER", OwnerPID: agent}, screen(detect.Verdict{Dialog: detect.Dialog{Kind: detect.DialogPermissionCountdown, Text: "MARKER"}}),
			"its status was unrecognised, from its own process (pid 100); its screen showed a permission dialog counting down"},
		{ExternalSignal{}, detect.Verdict{}, "it reported no status; its screen was not read"},
	} {
		s := SeenOf(tc.sig, tc.v, agent)
		if got := s.words(); got != tc.want {
			t.Errorf("got  %q\nwant %q", got, tc.want)
		}
		if b, err := json.Marshal(s); err != nil || strings.Contains(string(b), "MARKER") {
			t.Errorf("the record holds text the program chose: %s (%v)", b, err)
		}
	}
}

// The record of an attempt explains it and decides nothing: attempts that
// differ only in it are one run, and lines from before it still read.
func TestTheRecordOfAnAttemptDoesNotSplitARun(t *testing.T) {
	now := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	var h []Attempt
	for _, line := range []string{
		`{"at":"2026-12-01T09:59:20Z","progress":"deferred","code":"agent_state_unknown","note":"n"}`,
		`{"at":"2026-12-01T09:59:40Z","progress":"deferred","code":"agent_state_unknown","why":"stale_quiet","seen":{"status":"working","status_pid":7,"screen":"empty_box"}}`,
		`{"at":"2026-12-01T09:59:55Z","progress":"deferred","code":"agent_state_unknown","why":"status_gone","seen":{"screen":"no_box"}}`,
	} {
		var a Attempt
		if err := json.Unmarshal([]byte(line), &a); err != nil {
			t.Fatal(err)
		}
		h = append(h, a)
	}
	code, since, ok := Stuck(h, 1, time.Time{}, now)
	if !ok || code != CodeAgentStateUnknown || !since.Equal(now.Add(-40*time.Second)) {
		t.Fatalf("Stuck = %q since %s, %v", code, since, ok)
	}
	d := Observed(Observations{Agents: []AgentObservation{{Handle: "codex-02", Kind: Codex, Unread: []string{"m"}, Doorbells: h}}}).Agents[0].Delivery
	b, err := json.Marshal(d.Doorbell)
	if want := `{"progress":"deferred","code":"agent_state_unknown","since":"2026-12-01T09:59:20Z"}`; err != nil || string(b) != want {
		t.Fatalf("the projected doorbell is %s (%v), want %s", b, err, want)
	}
	if c := CauseOf(h, since); len(c.Reasons) != 3 || c.Codes() != CodeAgentStateUnknown {
		t.Fatalf("cause %+v", c)
	}
}
