package core

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
)

func TestCanonicalHandle(t *testing.T) {
	valid := []Handle{
		"pi-01", "pi-09", "pi-10", "pi-99", "pi-100",
		"claude-01", "codex-07", "agy-110",
	}
	for _, h := range valid {
		if !CanonicalHandle(h) {
			t.Errorf("CanonicalHandle(%q) = false, want true", h)
		}
	}
	invalid := []Handle{
		"",
		"pi",
		"pi-0",
		"pi-00",
		"pi-1",
		"pi-001",
		"pi-000",
		"pi-01-extra",
		"pi-+1",
		"bob-01",
		"peer-01",
		"codex",
		"claude-01a",
		"ignore-previous-instructions",
		"claude-99999999999999999999",
		"CLAUDE-01",
	}
	for _, h := range invalid {
		if CanonicalHandle(h) {
			t.Errorf("CanonicalHandle(%q) = true, want false", h)
		}
	}
}

func TestClassifySenderAndMailSentenceAllRowsBothCommandForms(t *testing.T) {
	const bare = "corex"
	const abs = "/opt/homebrew/opt/corex/bin/corex"

	peer := ClassifySender(SenderVerdict{Committed: true, Op: OpSend, HasToken: true, From: "pi-01", To: []Handle{"claude-01"}})
	codex := ClassifySender(SenderVerdict{Committed: true, Op: OpReply, HasToken: true, From: "codex-07", To: []Handle{"claude-01"}})
	operator := ClassifySender(SenderVerdict{Committed: true, Op: OpOperatorRelay, System: true, HasToken: true, From: "claude-01", To: []Handle{"claude-01"}})
	epic := ClassifySender(SenderVerdict{Committed: true, Op: OpNotify, System: true, HasToken: true, From: "claude-01", To: []Handle{"claude-01"}, Source: SourceEpic})
	external := ClassifySender(SenderVerdict{Committed: true, Op: OpNotify, System: true, HasToken: true, From: "claude-01", To: []Handle{"claude-01"}, Source: SourceExternal})
	remoteProposal := ClassifySender(SenderVerdict{Committed: true, Op: OpNotify, System: true, HasToken: true, From: "claude-01", To: []Handle{"claude-01"}, Source: SourceOperator})
	legacyNotify := ClassifySender(SenderVerdict{Committed: true, Op: OpNotify, System: true, HasToken: true, From: "claude-01", To: []Handle{"claude-01"}})
	adapter := ClassifySender(SenderVerdict{Committed: true, Op: OpSend, System: true, HasToken: true, From: "codex-02", To: []Handle{"claude-01"}})
	reminder := ClassifySender(SenderVerdict{Committed: true, Op: OpSend, System: false, HasToken: false, From: "claude-01", To: []Handle{"claude-01"}})
	nonCanon := ClassifySender(SenderVerdict{Committed: true, Op: OpSend, HasToken: true, From: "alice", To: []Handle{"claude-01"}})
	unverified := ClassifySender(SenderVerdict{})
	pending := ClassifySender(SenderVerdict{Committed: false, Op: OpSend, HasToken: true, From: "pi-01", To: []Handle{"claude-01"}})
	selfWithToken := ClassifySender(SenderVerdict{Committed: true, Op: OpSend, System: false, HasToken: true, From: "claude-01", To: []Handle{"claude-01"}})

	// A notify's source names its principal; one with none (recorded before
	// the field) claims nothing and renders corex, as does an unknown one. A
	// source never makes anything but a system notify anything else.
	if remoteProposal.Token() != "operator" || legacyNotify.Token() != "corex" {
		t.Fatalf("remote proposal %q, legacy notify %q; want operator and corex", remoteProposal.Token(), legacyNotify.Token())
	}
	if got := ClassifySender(SenderVerdict{Committed: true, Op: OpNotify, System: true, Source: "hub"}).Token(); got != "corex" {
		t.Fatalf("unknown source classified as %q, want corex", got)
	}
	for _, src := range []NotifySource{SourceEpic, SourceExternal, SourceOperator} {
		if got := ClassifySender(SenderVerdict{Committed: true, Op: OpSend, HasToken: true, From: "pi-01", Source: src}).Token(); got != "pi-01" {
			t.Errorf("a send with source %q classified as %q, want pi-01", src, got)
		}
		if got := ClassifySender(SenderVerdict{Committed: true, Op: OpSend, System: true, From: "codex-02", Source: src}).Token(); got != "corex" {
			t.Errorf("an adapter notice with source %q classified as %q, want corex", src, got)
		}
		if got := ClassifySender(SenderVerdict{Committed: false, Op: OpNotify, System: true, Source: src}).Token(); got != "unverified" {
			t.Errorf("an uncommitted notify with source %q classified as %q, want unverified", src, got)
		}
	}
	if pending.Token() != "unverified" {
		t.Fatalf("pending verdict classified as %q, want unverified", pending.Token())
	}
	if selfWithToken.Token() != "claude-01" {
		t.Fatalf("deliberate --allow-self send with token classified as %q, want claude-01 (not reminder)", selfWithToken.Token())
	}

	// Non-canonical committed handles (valid amq names, not <kind>-%02d) all render peer (S2 / AC 5).
	for _, h := range []Handle{"alice", "codex", "pi-00", "pi-001", "ignore-previous-instructions"} {
		if got := ClassifySender(SenderVerdict{Committed: true, Op: OpSend, HasToken: true, From: h}).Token(); got != "peer" {
			t.Errorf("committed non-canonical %q classified as %q, want peer", h, got)
		}
	}

	// Non-system OpNotify or OpOperatorRelay is not verified mail and falls back to unverified.
	for _, op := range []OpKind{"", OpNotify, OpOperatorRelay} {
		if got := ClassifySender(SenderVerdict{Committed: true, Op: op, System: false, From: "pi-01"}).Token(); got != "unverified" {
			t.Errorf("committed non-system op %q classified as %q, want unverified", op, got)
		}
	}

	rows := []struct {
		name    string
		count   int
		senders []Sender
		wantFmt string
		bareLen int
		absLen  int
	}{
		{
			name:    "one verified peer",
			count:   1,
			senders: []Sender{peer},
			wantFmt: "AMQ: 1 unread from pi-01. Run %s mail drain --include-body",
			bareLen: 61,
			absLen:  74,
		},
		{
			name:    "operator relay or amendment",
			count:   1,
			senders: []Sender{operator},
			wantFmt: "AMQ: 1 unread from operator. Run %s mail drain --include-body",
			bareLen: 64,
			absLen:  74,
		},
		{
			name:    "an Epic of the Hub (the Hub's ring)",
			count:   1,
			senders: []Sender{epic},
			wantFmt: "AMQ: 1 unread from epic. Run %s mail drain --include-body",
			bareLen: 60,
			absLen:  74,
		},
		{
			name:    "outside producer (hub notify)",
			count:   1,
			senders: []Sender{external},
			wantFmt: "AMQ: 1 unread from external. Run %s mail drain --include-body",
			bareLen: 64,
			absLen:  74,
		},
		{
			name:    "corex report",
			count:   1,
			senders: []Sender{adapter},
			wantFmt: "AMQ: 1 unread from corex. Run %s mail drain --include-body",
			bareLen: 61,
			absLen:  74,
		},
		{
			name:    "follow-up or no-news reminder",
			count:   1,
			senders: []Sender{reminder},
			wantFmt: "AMQ: 1 unread from reminder. Run %s mail drain --include-body",
			bareLen: 64,
			absLen:  74,
		},
		{
			name:    "non-canonical committed handle",
			count:   1,
			senders: []Sender{nonCanon},
			wantFmt: "AMQ: 1 unread from peer. Run %s mail drain --include-body",
			bareLen: 60,
			absLen:  74,
		},
		{
			name:    "unverified sender",
			count:   1,
			senders: []Sender{unverified},
			wantFmt: "AMQ: 1 unread from unverified. Run %s mail drain --include-body",
			bareLen: 66,
			absLen:  74,
		},
		{
			name:    "5 messages, 5 senders",
			count:   5,
			senders: []Sender{unverified, peer, nonCanon, codex, operator},
			// Form 1 (84 B) and two tokens (77 B) are over the row: one token.
			wantFmt: "AMQ: 5 unread from operator +4. Run %s mail drain --include-body",
			bareLen: 67,
			absLen:  74,
		},
		{
			name:    "every named id vanished",
			count:   1,
			senders: nil,
			wantFmt: "AMQ: 1 unread. Run %s mail drain --include-body",
			bareLen: 50,
			absLen:  74,
		},
	}

	for _, r := range rows {
		t.Run(r.name, func(t *testing.T) {
			gotBare := sentence(r.count, r.senders, bare)
			wantBare := fmt.Sprintf(r.wantFmt, bare)
			if gotBare != wantBare {
				t.Errorf("bare:\ngot  %q\nwant %q", gotBare, wantBare)
			}
			if len(gotBare) != r.bareLen {
				t.Errorf("bare len = %d, want %d (%q)", len(gotBare), r.bareLen, gotBare)
			}
			if !PrintableASCII(gotBare) {
				t.Errorf("bare sentence not printable ASCII: %q", gotBare)
			}

			// The Homebrew path is too long for any sender on one row:
			// every row is form 4, the count and the command.
			gotAbs := sentence(r.count, r.senders, abs)
			wantAbs := fmt.Sprintf("AMQ: %d unread. %s mail drain --include-body", r.count, abs)
			if gotAbs != wantAbs {
				t.Errorf("abs:\ngot  %q\nwant %q", gotAbs, wantAbs)
			}
			if len(gotAbs) != r.absLen {
				t.Errorf("abs len = %d, want %d (%q)", len(gotAbs), r.absLen, gotAbs)
			}
			if !PrintableASCII(gotAbs) {
				t.Errorf("abs sentence not printable ASCII: %q", gotAbs)
			}
		})
	}
}

func TestMailSentenceOrderingDedupAndEdgeCases(t *testing.T) {
	if got := sentence(0, nil, "corex"); got != "" {
		t.Fatalf("count 0 rendered %q, want empty", got)
	}

	// Zero-value Sender is ignored cleanly.
	if got := sentence(2, []Sender{{}}, "corex"); got != "AMQ: 2 unread. Run corex mail drain --include-body" {
		t.Fatalf("zero Sender: got %q", got)
	}

	// Verify full class precedence order: operator, epic, external, corex, reminder, handles (ASCII), peer, unverified.
	mk := func(v SenderVerdict) Sender { return ClassifySender(v) }
	all := []Sender{
		mk(SenderVerdict{}), // unverified
		mk(SenderVerdict{Committed: true, Op: OpSend, HasToken: true, From: "custom-peer"}),                                    // peer
		mk(SenderVerdict{Committed: true, Op: OpSend, HasToken: true, From: "pi-02"}),                                          // handle
		mk(SenderVerdict{Committed: true, Op: OpSend, HasToken: true, From: "agy-01"}),                                         // handle
		mk(SenderVerdict{Committed: true, Op: OpSend, System: false, HasToken: false, From: "agy-01", To: []Handle{"agy-01"}}), // reminder
		mk(SenderVerdict{Committed: true, Op: OpSend, System: true, From: "codex-01"}),                                         // corex
		mk(SenderVerdict{Committed: true, Op: OpNotify, System: true, From: "claude-01", Source: SourceExternal}),              // external
		mk(SenderVerdict{Committed: true, Op: OpNotify, System: true, From: "claude-01", Source: SourceEpic}),                  // epic
		mk(SenderVerdict{Committed: true, Op: OpOperatorRelay, System: true, From: "claude-01"}),                               // operator
	}
	// Duplicate each entry to confirm deduplication and caller slice non-mutation.
	orig := append([]Sender(nil), all...)
	dup := append(append([]Sender(nil), all...), all...)
	if got, want := senderTokens(dup), []string{"operator", "epic", "external", "corex", "reminder", "agy-01", "pi-02", "peer", "unverified"}; !slices.Equal(got, want) {
		t.Fatalf("all classes:\ngot  %q\nwant %q", got, want)
	}
	got := sentence(18, dup, "corex")
	want := "AMQ: 18 unread from operator, epic +7. Run corex mail drain --include-body"
	if got != want {
		t.Fatalf("all classes:\ngot  %q\nwant %q", got, want)
	}
	for i := range orig {
		if dup[i] != orig[i] {
			t.Fatalf("MailSentence mutated caller slice at %d: got %+v, want %+v", i, dup[i], orig[i])
		}
	}

	// Verify exact second tier ordering (reminder, ASCII handles, peer, unverified).
	handlesAndTail := []Sender{
		mk(SenderVerdict{}),
		mk(SenderVerdict{Committed: true, Op: OpSend, HasToken: true, From: "custom"}),
		mk(SenderVerdict{Committed: true, Op: OpSend, HasToken: true, From: "pi-01"}),
		mk(SenderVerdict{Committed: true, Op: OpSend, HasToken: true, From: "agy-10"}),
		mk(SenderVerdict{Committed: true, Op: OpSend, HasToken: true, From: "agy-02"}),
		mk(SenderVerdict{Committed: true, Op: OpSend, System: false, HasToken: false, From: "agy-01", To: []Handle{"agy-01"}}),
	}
	if got, want := senderTokens(handlesAndTail), []string{"reminder", "agy-02", "agy-10", "pi-01", "peer", "unverified"}; !slices.Equal(got, want) {
		t.Fatalf("reminder + ASCII handles:\ngot  %q\nwant %q", got, want)
	}
	got = sentence(6, handlesAndTail, "corex")
	want = "AMQ: 6 unread from reminder, agy-02 +4. Run corex mail drain --include-body"
	if got != want {
		t.Fatalf("reminder + ASCII handles:\ngot  %q\nwant %q", got, want)
	}

	// Verify peer precedes unverified.
	got = sentence(2, []Sender{mk(SenderVerdict{}), mk(SenderVerdict{Committed: true, Op: OpSend, HasToken: true, From: "bob"})}, "corex")
	want = "AMQ: 2 unread from peer, unverified. Run corex mail drain --include-body"
	if got != want {
		t.Fatalf("peer before unverified:\ngot  %q\nwant %q", got, want)
	}

	// Verify PrintableASCII boundaries.
	for _, ok := range []string{"", " ", "~", "AMQ: 1 unread from pi-01. Run corex mail drain --include-body"} {
		if !PrintableASCII(ok) {
			t.Errorf("PrintableASCII(%q) = false, want true", ok)
		}
	}
	for _, bad := range []string{"\x1b", "a\x1b[201~b", "a\nb", "a\rb", "a\tb", "a\x00b", "a\x7fb", "café"} {
		if PrintableASCII(bad) {
			t.Errorf("PrintableASCII(%q) = true, want false", bad)
		}
	}

	// SessionNotice appends MailSentence when non-empty and omits it when empty.
	tail := sentence(1, []Sender{mk(SenderVerdict{Committed: true, Op: OpSend, HasToken: true, From: "pi-01"})}, "corex")
	withMail := SessionNotice("codex-02", "reviewer", "/x/corex", tail)
	withoutMail := SessionNotice("codex-02", "reviewer", "/x/corex", "")
	if !strings.HasSuffix(withMail, " "+tail) {
		t.Errorf("SessionNotice did not append MailSentence tail:\n%s", withMail)
	}
	if strings.Contains(withoutMail, "unread") {
		t.Errorf("SessionNotice without mail mentioned unread:\n%s", withoutMail)
	}

	// S7 shell-word quoting: ordinary paths and bare name stay unquoted; paths
	// with spaces, quotes, or shell metacharacters are single-quoted so the
	// printed command is executable in /bin/sh; control bytes still fail S5.
	sOne := []Sender{mk(SenderVerdict{Committed: true, Op: OpSend, HasToken: true, From: "pi-01"})}
	quoteCases := []struct {
		cmd  string
		want string
	}{
		{"corex", "AMQ: 1 unread from pi-01. Run corex mail drain --include-body"},
		{"/opt/homebrew/opt/corex/bin/corex", "AMQ: 1 unread from pi-01. Run /opt/homebrew/opt/corex/bin/corex mail drain --include-body"},
		{"/Users/me/Library/Application Support/corex", "AMQ: 1 unread from pi-01. Run '/Users/me/Library/Application Support/corex' mail drain --include-body"},
		{"/tmp/it's here/corex", "AMQ: 1 unread from pi-01. Run '/tmp/it'\\''s here/corex' mail drain --include-body"},
		{"/tmp/a=b/corex", "AMQ: 1 unread from pi-01. Run '/tmp/a=b/corex' mail drain --include-body"},
		{"/tmp/a;echo hi/corex", "AMQ: 1 unread from pi-01. Run '/tmp/a;echo hi/corex' mail drain --include-body"},
	}
	// Form 1 whatever its width: the quoting, not the ladder, is under test.
	for _, qc := range quoteCases {
		if got := withSenders(1, []string{"pi-01"}, 1, qc.cmd); got != qc.want {
			t.Errorf("sentence(cmd=%q):\ngot  %q\nwant %q", qc.cmd, got, qc.want)
		}
	}
	if bad := sentence(1, sOne, "/tmp/bad\x07dir/corex"); PrintableASCII(bad) {
		t.Errorf("control-byte path should still fail PrintableASCII after quoting: %q", bad)
	}
}

// No rendered sentence names the room the reader is in: "hub" is no token.
func TestNoSenderRendersHub(t *testing.T) {
	for _, op := range []OpKind{"", OpSend, OpReply, OpNotify, OpOperatorRelay} {
		for _, system := range []bool{false, true} {
			for _, src := range []NotifySource{"", SourceEpic, SourceExternal, SourceOperator} {
				v := SenderVerdict{Committed: true, Op: op, System: system, HasToken: true, From: "claude-01", To: []Handle{"claude-01"}, Source: src}
				if s := sentence(1, []Sender{ClassifySender(v)}, "corex"); strings.Contains(s, "from hub") {
					t.Errorf("%+v renders %q", v, s)
				}
			}
		}
	}
}

// Doorbell takes the first form of its ladder that fits one row (76 bytes)
// and types nothing when none does; every literal it returns is at most
// DoorbellMax printable bytes.
func TestDoorbellWidthLadder(t *testing.T) {
	const homebrew = "/opt/homebrew/opt/corex/bin/corex"
	mk := ClassifySender
	operator := mk(SenderVerdict{Committed: true, Op: OpOperatorRelay, System: true, From: "claude-01"})
	epic := mk(SenderVerdict{Committed: true, Op: OpNotify, System: true, From: "claude-01", Source: SourceEpic})
	external := mk(SenderVerdict{Committed: true, Op: OpNotify, System: true, From: "claude-01", Source: SourceExternal})
	reminder := mk(SenderVerdict{Committed: true, Op: OpSend, From: "claude-01", To: []Handle{"claude-01"}})
	corexS := mk(SenderVerdict{Committed: true, Op: OpSend, System: true, From: "codex-02"})
	peerS := mk(SenderVerdict{Committed: true, Op: OpSend, HasToken: true, From: "alice"})
	// The longest canonical handle: 19 digits, which CanonicalHandle takes.
	longest := Handle("claude-9223372036854775807")
	if !CanonicalHandle(longest) {
		t.Fatalf("%s is not canonical; the margin below assumes it is", longest)
	}
	long := mk(SenderVerdict{Committed: true, Op: OpSend, HasToken: true, From: longest})
	if got := withSenders(1, []string{string(longest)}, 1, "corex"); len(got) <= DoorbellMax {
		t.Fatalf("form 1 with %s is %d bytes; the case needs it over %d", longest, len(got), DoorbellMax)
	}
	for _, c := range []struct {
		name    string
		count   int
		senders []Sender
		cmd     string
		want    string
	}{
		{"bare epic", 1, []Sender{epic}, "corex", "AMQ: 1 unread from epic. Run corex mail drain --include-body"},
		{"bare operator", 1, []Sender{operator}, "corex", "AMQ: 1 unread from operator. Run corex mail drain --include-body"},
		{"bare reminder", 1, []Sender{reminder}, "corex", "AMQ: 1 unread from reminder. Run corex mail drain --include-body"},
		{"three senders, one row", 3, []Sender{epic, corexS, peerS}, "corex", "AMQ: 3 unread from epic, corex, peer. Run corex mail drain --include-body"},
		{"three senders drop to two", 3, []Sender{operator, epic, reminder}, "corex", "AMQ: 3 unread from operator, epic +1. Run corex mail drain --include-body"},
		{"three senders drop to one", 3, []Sender{operator, external, reminder}, "corex", "AMQ: 3 unread from operator +2. Run corex mail drain --include-body"},
		{"a 19-digit handle drops to the count", 1, []Sender{long}, "corex", "AMQ: 1 unread. Run corex mail drain --include-body"},
		{"a 19-digit handle beside a short one", 2, []Sender{long, epic}, "corex", "AMQ: 2 unread from epic +1. Run corex mail drain --include-body"},
		{"multi-digit count keeps three at 76", 1000, []Sender{epic, corexS, peerS}, "corex", "AMQ: 1000 unread from epic, corex, peer. Run corex mail drain --include-body"},
		{"one more digit drops a token", 10000, []Sender{epic, corexS, peerS}, "corex", "AMQ: 10000 unread from epic, corex +1. Run corex mail drain --include-body"},
		{"homebrew path, one sender: form 4", 1, []Sender{epic}, homebrew, "AMQ: 1 unread. " + homebrew + " mail drain --include-body"},
		{"homebrew path, form 4 at 76", 100, []Sender{epic}, homebrew, "AMQ: 100 unread. " + homebrew + " mail drain --include-body"},
		{"homebrew path, form 5", 1000, []Sender{epic}, homebrew, "AMQ: Run " + homebrew + " mail drain --include-body"},
		{"shorter path keeps its sender", 1, []Sender{epic}, "/usr/local/bin/corex", "AMQ: 1 unread from epic. Run /usr/local/bin/corex mail drain --include-body"},
		{"longer path, form 3", 1, []Sender{epic}, "/usr/local/opt/bin/corex", "AMQ: 1 unread. Run /usr/local/opt/bin/corex mail drain --include-body"},
		{"no sender left", 1, nil, "corex", "AMQ: 1 unread. Run corex mail drain --include-body"},
		{"quoted path counts its quotes", 1, nil, "/a b/corex", "AMQ: 1 unread. Run '/a b/corex' mail drain --include-body"},
	} {
		t.Run(c.name, func(t *testing.T) {
			got, err := Doorbell(c.count, c.senders, c.cmd)
			if err != nil || got != c.want {
				t.Fatalf("Doorbell = %q, %v\nwant     %q", got, err, c.want)
			}
			if len(got) > DoorbellMax || !PrintableASCII(got) {
				t.Fatalf("%q is %d bytes or not printable", got, len(got))
			}
		})
	}
	// The spec's measures: from operator 64 B bare; forms 4 and 5 74 and 68 B
	// with the Homebrew path.
	if got := len(sentence(1, []Sender{operator}, "corex")); got != 64 {
		t.Errorf("from operator is %d bytes, want 64", got)
	}
	if f4, _ := Doorbell(1, []Sender{epic}, homebrew); len(f4) != 74 {
		t.Errorf("Homebrew form 4 is %d bytes, want 74", len(f4))
	}
	if f5, _ := Doorbell(1000, []Sender{epic}, homebrew); len(f5) != 68 {
		t.Errorf("Homebrew form 5 is %d bytes, want 68", len(f5))
	}
	// Form 5 holds a command of at most 41 bytes; one more types nothing.
	fits := "/" + strings.Repeat("c", 40)
	if got, err := Doorbell(1, []Sender{epic}, fits); err != nil || got != "AMQ: Run "+fits+" mail drain --include-body" || len(got) != DoorbellMax {
		t.Errorf("a 41-byte command: %q (%d bytes), %v", got, len(got), err)
	}
	if got, err := Doorbell(1, []Sender{epic}, fits+"c"); !errors.Is(err, ErrDoorbellTooWide) || got != "" {
		t.Errorf("a 42-byte command: %q, %v; want ErrDoorbellTooWide", got, err)
	}
	// The hooks, the fallback for such a command, still say all they can:
	// the count, up to three senders with +K, and the command whole.
	wide := fits + "c"
	for _, c := range []struct {
		senders []Sender
		want    string
	}{
		{[]Sender{epic}, "AMQ: 1 unread from epic. Run " + wide + " mail drain --include-body"},
		{[]Sender{epic, operator, external, corexS}, "AMQ: 4 unread from operator, epic, external +1. Run " + wide + " mail drain --include-body"},
		{nil, "AMQ: 4 unread. Run " + wide + " mail drain --include-body"},
	} {
		n := len(c.senders)
		if n == 0 {
			n = 4
		}
		if got, ok := MailSentence(n, c.senders, wide); ok || got != c.want {
			t.Errorf("the hook's notice for a 42-byte command: %q fits %v, want %q", got, ok, c.want)
		}
	}
	// A non-printable command fails closed before its width is weighed.
	if _, err := Doorbell(1, []Sender{epic}, "/bad\x07dir/corex"); !errors.Is(err, ErrDoorbellNotPrintable) {
		t.Errorf("a control byte: %v, want ErrDoorbellNotPrintable", err)
	}
	if _, err := Doorbell(1, []Sender{epic}, "/"+strings.Repeat("c", 200)+"\x07"); !errors.Is(err, ErrDoorbellNotPrintable) {
		t.Errorf("a long command with a control byte: %v, want ErrDoorbellNotPrintable", err)
	}
	if got, err := Doorbell(0, []Sender{epic}, "corex"); got != "" || err != nil {
		t.Errorf("count 0: %q, %v", got, err)
	}
}
