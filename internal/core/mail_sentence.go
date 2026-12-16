package core

import (
	"cmp"
	"fmt"
	"slices"
	"strings"
)

// CodeInvalidDoorbell is the injector failure code when a rendered doorbell
// contains any byte outside printable ASCII (0x20..0x7E), e.g. from a control
// byte in the adapter's install path (S5).
const CodeInvalidDoorbell = "invalid_doorbell"

// SenderVerdict is the gateway's provenance verdict for one admitted message,
// derived from adapter provenance alone (never from any amq header field).
// Committed is true only when an id-bound committed provenance record existed
// for the message's filename id.
type SenderVerdict struct {
	Committed bool
	Op        OpKind
	System    bool
	HasToken  bool
	From      Handle
	To        []Handle
}

type senderClass int

const (
	senderOperator senderClass = iota
	senderHub
	senderAdapter
	senderReminder
	senderHandle
	senderPeer
	senderUnverified
)

// Sender is one provenance-backed sender token for MailSentence. It is
// constructed only by ClassifySender, guaranteeing that every non-empty token
// is either a fixed taxonomy token or a canonical allocator handle (printable
// ASCII, never header text).
type Sender struct {
	class senderClass
	token string
}

// Token returns the rendered sender token ("operator", "hub", "corex",
// "reminder", a canonical handle, "peer", or "unverified").
func (s Sender) Token() string { return s.token }

// ClassifySender maps one admitted message's provenance verdict to its sender
// token (top rule first). A missing, mismatched, or pending-only verdict
// always classifies as unverified.
func ClassifySender(v SenderVerdict) Sender {
	if !v.Committed {
		return Sender{class: senderUnverified, token: "unverified"}
	}
	switch {
	case v.Op == OpOperatorRelay && v.System:
		return Sender{class: senderOperator, token: "operator"}
	case v.Op == OpNotify && v.System:
		return Sender{class: senderHub, token: "hub"}
	case v.System:
		return Sender{class: senderAdapter, token: "corex"}
	case v.Op == OpSend && !v.HasToken && v.From != "" && len(v.To) == 1 && v.To[0] == v.From:
		return Sender{class: senderReminder, token: "reminder"}
	case v.Op == OpSend || v.Op == OpReply:
		if CanonicalHandle(v.From) {
			return Sender{class: senderHandle, token: string(v.From)}
		}
		return Sender{class: senderPeer, token: "peer"}
	default:
		return Sender{class: senderUnverified, token: "unverified"}
	}
}

// MaxMailSenders is the maximum number of distinct sender tokens shown in one
// MailSentence before summarizing the rest as "+K".
const MaxMailSenders = 3

// MailSentence is the one mail notice rendered on every surface (the typed
// doorbell, every harness hook reply, Pi wakeups, and SessionNotice's unread
// tail). count is the number of distinct eligible unread messages; senders are
// their provenance-classified tokens; cmd is the drain command resolved per S7
// ("corex" when PATH resolves to this binary, else absolute SelfBin).
func MailSentence(count int, senders []Sender, cmd string) string {
	if count <= 0 {
		return ""
	}
	var unique []Sender
	for _, s := range senders {
		if s.token == "" {
			continue
		}
		unique = append(unique, s)
	}
	slices.SortFunc(unique, func(a, b Sender) int {
		if c := cmp.Compare(a.class, b.class); c != 0 {
			return c
		}
		return cmp.Compare(a.token, b.token)
	})
	unique = slices.Compact(unique)

	var lead string
	if len(unique) == 0 {
		lead = fmt.Sprintf("AMQ: %d unread.", count)
	} else {
		shown := unique
		extra := 0
		if len(shown) > MaxMailSenders {
			extra = len(shown) - MaxMailSenders
			shown = shown[:MaxMailSenders]
		}
		tokens := make([]string, len(shown))
		for i, s := range shown {
			tokens[i] = s.token
		}
		from := strings.Join(tokens, ", ")
		if extra > 0 {
			from += fmt.Sprintf(" +%d", extra)
		}
		lead = fmt.Sprintf("AMQ: %d unread from %s.", count, from)
	}
	return fmt.Sprintf("%s Run %s mail drain --include-body", lead, shellCommandWord(cmd))
}

// shellCommandWord quotes cmd for POSIX /bin/sh command position only when it
// contains spaces or shell metacharacters (including '=' which at command
// position would be parsed as an assignment). Bare "corex" and
// ordinary slash-delimited install paths stay unquoted verbatim. Any
// non-printable byte stays inside the returned string so PrintableASCII still
// rejects it.
func shellCommandWord(s string) string {
	if s == "" || isSafeShellCommandWord(s) {
		return s
	}
	var b strings.Builder
	b.Grow(len(s) + 2)
	b.WriteByte('\'')
	for i := 0; i < len(s); i++ {
		if s[i] == '\'' {
			b.WriteString(`'\''`)
			continue
		}
		b.WriteByte(s[i])
	}
	b.WriteByte('\'')
	return b.String()
}

func isSafeShellCommandWord(s string) bool {
	for i := 0; i < len(s); i++ {
		c := s[i]
		ok := (c >= 'a' && c <= 'z') ||
			(c >= 'A' && c <= 'Z') ||
			(c >= '0' && c <= '9') ||
			c == '/' || c == '.' || c == '_' || c == '-' ||
			c == '+' || c == ':' || c == '@' || c == ',' || c == '%'
		if !ok {
			return false
		}
	}
	return true
}

// PrintableASCII reports whether every byte of s is printable ASCII (0x20..0x7E).
func PrintableASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] < 0x20 || s[i] > 0x7e {
			return false
		}
	}
	return true
}
