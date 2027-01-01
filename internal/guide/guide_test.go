package guide_test

import (
	"fmt"
	"strings"
	"testing"

	"github.com/loaful/corex/internal/blob"
	"github.com/loaful/corex/internal/cli"
	"github.com/loaful/corex/internal/guide"
)

// The mail topic must keep the 16 KiB lossless read-side preview
// threshold distinct from the 256 KiB send limit, forbid compressing bodies
// to dodge the 16 KiB default, and document per-message same-thread fallback
// when combined verbatim relays exceed 256 KiB.
func TestMailTopicPayloadLimitsAndLosslessPreview(t *testing.T) {
	tp, ok := guide.Find("mail")
	if !ok {
		t.Fatal("missing mail topic")
	}
	if tp.Size > guide.MaxTopic {
		t.Errorf("mail topic is %d bytes, over MaxTopic (%d)", tp.Size, guide.MaxTopic)
	}

	flat := strings.Join(strings.Fields(tp.Markdown), " ")
	for _, want := range []string{
		fmt.Sprintf("`--max-body-bytes` (default %d, %d KiB; max %d) is only the lossless read-side inline preview threshold, not a send limit", blob.DefaultMax, blob.DefaultMax>>10, cli.BodyMax),
		"spills intact to the 0600 file in `full_path`",
		fmt.Sprintf("the send limit is %d KiB (%d bytes, `BodyMax`)", cli.BodyMax>>10, cli.BodyMax),
		"prefer `--body @FILE` for large bodies",
		"Send full bodies rather than compressing them to avoid the 16 KiB read-side preview default; recipients read `full_path` or pass `--max-body-bytes 262144`",
		fmt.Sprintf("corex mail read <id> --max-body-bytes %d --json", cli.BodyMax),
		"If combining several relayed bodies exceeds 256 KiB, send each verbatim on the same `--thread` with a subject part count (1/N)",
		// Agents that parsed data.messages drained their mail and printed
		// nothing.
		"Draining takes them; its JSON lists them in `data.items` (not `data.messages`)",
		"corex mail list --new # unread mail, not taken",
	} {
		if !strings.Contains(flat, want) {
			t.Errorf("mail topic lacks %q", want)
		}
	}
}

// The session topic must separate live delivery, departed handle
// resume, and --cwd/--council always-new semantics, and the epic topic must
// tell design leads to keep council seats alive after hand-back and resume
// departed ones by handle in revision rounds.
func TestSessionAndEpicTopicsSeatRetentionAndSummonResolution(t *testing.T) {
	session, ok := guide.Find("session")
	if !ok {
		t.Fatal("missing session topic")
	}
	if session.Size > guide.MaxTopic {
		t.Errorf("session topic is %d bytes, over MaxTopic (%d)", session.Size, guide.MaxTopic)
	}
	flatSession := strings.Join(strings.Fields(session.Markdown), " ")
	for _, want := range []string{
		"Departed handle of this session (`corex agent summon <handle>`), or role with no live peer and no `--cwd`: resumes it in its own directory",
		"Otherwise (role only; missing handle or 2+ live peers is refused): starts a new agent",
		"`--cwd <dir>` (role only) always starts a new agent in `<dir>`, never delivering or resuming.",
		"`--council --cwd <dir>` never resumes departed seats (starts new ones); resume a departed seat by handle (`corex agent summon <handle>`).",
	} {
		if !strings.Contains(flatSession, want) {
			t.Errorf("session topic lacks %q", want)
		}
	}

	epic, ok := guide.Find("epic")
	if !ok {
		t.Fatal("missing epic topic")
	}
	if epic.Size > guide.MaxTopic {
		t.Errorf("epic topic is %d bytes, over MaxTopic (%d)", epic.Size, guide.MaxTopic)
	}
	flatEpic := strings.Join(strings.Fields(epic.Markdown), " ")
	for _, want := range []string{
		"Keep council seats alive after hand-back (no `corex agent retire`; `epic close` cleans up)",
		"in revision rounds mail live seats or resume departed ones by handle (`corex agent summon <handle>`), never `--council --cwd` or `--cwd`, which start fresh seats.",
	} {
		if !strings.Contains(flatEpic, want) {
			t.Errorf("epic topic lacks %q", want)
		}
	}
}

// The client topic tells a lead that runs a contract which reserved call is a
// question and which waits for the hand-back, so a contract that says to ask
// and the topic never disagree; the epic topic points there.
func TestClientTopicSaysWhenALeadAsks(t *testing.T) {
	for topic, wants := range map[string][]string{
		"client": {
			"It tells you to ask something (`corex epic ask`, or \"ask the user\"): ask it then, whether or not a `Reserved:` line names it too.",
			"It reserves a call and does not tell you to ask: no question.",
			"list it under Blocked on me in the hand-back",
			"releases no reserved action, such as a merge or a release: that takes an amendment",
		},
		"epic": {"`corex epic ask` what the contract says to ask (topic `client`)"},
	} {
		tp, ok := guide.Find(topic)
		if !ok {
			t.Fatalf("missing %s topic", topic)
		}
		flat := strings.Join(strings.Fields(tp.Markdown), " ")
		for _, want := range wants {
			if !strings.Contains(flat, want) {
				t.Errorf("%s topic lacks %q", topic, want)
			}
		}
	}
}

// The topic says which replies wake nobody (the 53-minute passive stall), and
// asks for no --notify where the default is right.
func TestMailTopicReplyNotifyRules(t *testing.T) {
	tp, ok := guide.Find("mail")
	if !ok {
		t.Fatal("missing mail topic")
	}
	flat := strings.Join(strings.Fields(tp.Markdown), " ")
	if strings.Contains(flat, "(or --labels done)") {
		t.Error("the mail topic's wake example still says (or --labels done)")
	}
	for _, want := range []string{
		"the reply wakes its reader. A `status` that answers a `status` does not, nor does `--labels done` to mail that asked for nothing",
	} {
		if !strings.Contains(flat, want) {
			t.Errorf("mail topic lacks %q", want)
		}
	}
}

// The epic topic documents frozen stopped/turn_error mail in epic close and
// Operator --force after epic diff, stays within MaxTopic, and keeps
// user-word --force gates on hub take and agent retire.
func TestEpicAndSessionTopicsCloseForceAndPreservedGates(t *testing.T) {
	epic, ok := guide.Find("epic")
	if !ok {
		t.Fatal("missing epic topic")
	}
	if epic.Size > guide.MaxTopic {
		t.Errorf("epic topic is %d bytes, over MaxTopic (%d)", epic.Size, guide.MaxTopic)
	}
	flatEpic := strings.Join(strings.Fields(epic.Markdown), " ")
	if strings.Contains(flatEpic, "unless the user says `--force`, it refuses while an agent works or holds unread mail") {
		t.Error("epic topic still restricts epic close --force to user-only wording")
	}
	for _, want := range []string{
		"Close per the Hub's standing instruction or the user's words (`--asked`)",
		"except stopped/`turn_error` close overrides",
		"Once closing is authorized, no separate `--force` approval is needed for stopped, wedged, or superseded Epics after `epic diff` (kept slots stay on `epic list`; fences hold)",
		"a live owner's needs `--force`, only on the user's word",
	} {
		if !strings.Contains(flatEpic, want) {
			t.Errorf("epic topic lacks %q", want)
		}
	}

	session, ok := guide.Find("session")
	if !ok {
		t.Fatal("missing session topic")
	}
	flatSession := strings.Join(strings.Fields(session.Markdown), " ")
	if !strings.Contains(flatSession, "unless the user says `--force`. It never retires a personal agent") {
		t.Error("session topic lost user-word --force gate on agent retire")
	}
}
