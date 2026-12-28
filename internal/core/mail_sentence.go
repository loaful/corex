package core

import (
	"cmp"
	"errors"
	"fmt"
	"slices"
	"strings"
)

// CodeInvalidDoorbell is the injector failure code when a rendered doorbell
// contains any byte outside printable ASCII (0x20..0x7E), e.g. from a control
// byte in the adapter's install path (S5).
const CodeInvalidDoorbell = "invalid_doorbell"

// CodeDoorbellTooWide is the injector failure code when no form of the
// doorbell fits DoorbellMax (a drain command too long for even the shortest
// form): nothing is typed, and the mail stays unread for the hooks.
const CodeDoorbellTooWide = "doorbell_too_wide"

// DoorbellMax is the most bytes a typed doorbell may take: one row at 80
// columns in every harness's input box (76 cells on claude and agy, 77 on
// codex).
const DoorbellMax = 76

// Doorbell refusals: the drain command holds a byte outside printable
// ASCII, or no form fits DoorbellMax.
var (
	ErrDoorbellNotPrintable = errors.New("the doorbell's drain command contains bytes outside printable ASCII")
	ErrDoorbellTooWide      = fmt.Errorf("no form of the doorbell fits %d bytes", DoorbellMax)
)

// NotifySource is the principal behind a system notify (OpNotify), as the
// adapter records it in the message's provenance when it posts: an Epic of
// the reader's Hub wrote its Hub inbox (the Hub's ring), an Operator outside
// Rex proposed an amendment (that ring), or, in mail of up to v1.7.0, an
// outside producer called `hub notify`. It is written only by the adapter, read only by
// ClassifySender, never taken from a header, ref, label, or body, and grants
// nothing. "" (a record from before it existed) renders corex.
type NotifySource string

const (
	SourceEpic     NotifySource = "epic"
	SourceOperator NotifySource = "operator"
	SourceExternal NotifySource = "external"
)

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
	// Source is the provenance's NotifySource; only an OpNotify reads it.
	Source NotifySource
}

type senderClass int

const (
	senderOperator senderClass = iota
	senderEpic
	senderExternal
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

// Token returns the rendered sender token ("operator", "epic", "external",
// "corex", "reminder", a canonical handle, "peer", or "unverified").
func (s Sender) Token() string { return s.token }

// ClassifySender maps one admitted message's provenance verdict to its sender
// token, the principal that caused the mail (top rule first): the Operator
// (its relayed words, or a remote Operator's proposal rung to a personal
// agent), an Epic of the reader's Hub, an outside producer, the adapter
// itself (any other system mail, a notify with no source included), the
// reader's own reminder, a peer. A missing, mismatched, or pending-only
// verdict always classifies as unverified.
func ClassifySender(v SenderVerdict) Sender {
	if !v.Committed {
		return Sender{class: senderUnverified, token: "unverified"}
	}
	notify := v.Op == OpNotify && v.System
	switch {
	case v.Op == OpOperatorRelay && v.System, notify && v.Source == SourceOperator:
		return Sender{class: senderOperator, token: "operator"}
	case notify && v.Source == SourceEpic:
		return Sender{class: senderEpic, token: "epic"}
	case notify && v.Source == SourceExternal:
		return Sender{class: senderExternal, token: "external"}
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
// tail). count is the number of distinct eligible unread messages; senders
// are their provenance-classified tokens; cmd is the drain command resolved
// per S7 ("corex" when PATH resolves to this binary, else absolute SelfBin).
//
// It is the first of these forms that fits one row (DoorbellMax bytes, after
// POSIX quoting of cmd):
//
//  1. AMQ: <n> unread from <t1>, <t2>, <t3> [+K]. Run <cmd> mail drain --include-body
//  2. the same with 2 tokens, then 1, +K counting the tokens left out
//  3. AMQ: <n> unread. Run <cmd> mail drain --include-body
//  4. AMQ: <n> unread. <cmd> mail drain --include-body
//  5. AMQ: Run <cmd> mail drain --include-body
//
// fits is false when none does, and s is then form 1 with every token it
// shows (up to three): dropping the count and senders buys no fit, and a
// hook, which is the fallback for such a command, still says all it can. It
// is never typed (ErrDoorbellTooWide). "" for count <= 0.
func MailSentence(count int, senders []Sender, cmd string) (s string, fits bool) {
	if count <= 0 {
		return "", true
	}
	tokens := senderTokens(senders)
	for shown := min(len(tokens), MaxMailSenders); shown > 0; shown-- {
		if s := withSenders(count, tokens, shown, cmd); len(s) <= DoorbellMax {
			return s, true
		}
	}
	word := shellCommandWord(cmd)
	for _, s := range []string{
		fmt.Sprintf("AMQ: %d unread. Run %s mail drain --include-body", count, word),
		fmt.Sprintf("AMQ: %d unread. %s mail drain --include-body", count, word),
	} {
		if len(s) <= DoorbellMax {
			return s, true
		}
	}
	if s := fmt.Sprintf("AMQ: Run %s mail drain --include-body", word); len(s) <= DoorbellMax {
		return s, true
	}
	return withSenders(count, tokens, min(len(tokens), MaxMailSenders), cmd), false
}

// Doorbell is MailSentence for typing into an agent's box: cmd is checked
// first, so an install path with a non-printable byte fails closed
// (ErrDoorbellNotPrintable) whatever its length, and a sentence no form of
// which fits one row is ErrDoorbellTooWide, with nothing to type.
func Doorbell(count int, senders []Sender, cmd string) (string, error) {
	if !PrintableASCII(cmd) {
		return "", ErrDoorbellNotPrintable
	}
	s, fits := MailSentence(count, senders, cmd)
	if !fits {
		return "", ErrDoorbellTooWide
	}
	return s, nil
}

// IsDoorbell reports whether prompt is a doorbell typed into an agent's box and
// not the user's words: every form of MailSentence begins alike.
func IsDoorbell(prompt string) bool { return strings.HasPrefix(strings.TrimSpace(prompt), "AMQ: ") }

// coordinatorOpening begins the prompt in every version: a Coordinator that
// one version opened runs the hooks of the next.
const coordinatorOpening = "corex opened you as the Coordinator of the project whose folder this is"

// IsCoordinatorPrompt reports whether prompt is CoordinatorPrompt, of this
// version or an earlier one, and not the user's words.
func IsCoordinatorPrompt(prompt string) bool { return strings.HasPrefix(prompt, coordinatorOpening) }

// CoordinatorPrompt starts the first turn of a Coordinator corex opens. It is
// always this text: what waits is read from the inbox, where it says who wrote
// it, and never typed here as if the user had said it.
const CoordinatorPrompt = coordinatorOpening + ", on the user's standing word. Read what waits for it (your start notice names it; `corex project list` shows it again, `corex hub inbox` whole) and do it now. If nothing waits, say so in one line and stop."

// senderTokens is senders' distinct non-empty tokens in rendering order:
// by class, then by token.
func senderTokens(senders []Sender) []string {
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
	tokens := make([]string, len(unique))
	for i, s := range unique {
		tokens[i] = s.token
	}
	return tokens
}

// withSenders renders form 1 with the first shown tokens, "+K" counting the
// rest; with no token shown it is form 3.
func withSenders(count int, tokens []string, shown int, cmd string) string {
	lead := fmt.Sprintf("AMQ: %d unread.", count)
	if shown > 0 {
		from := strings.Join(tokens[:shown], ", ")
		if extra := len(tokens) - shown; extra > 0 {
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
