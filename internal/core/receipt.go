package core

import (
	"fmt"
	"strings"
	"time"
	"unicode"
)

// UserHandle is relayed_by when the user opened the Epic themselves, with no
// agent between them and the adapter.
const UserHandle Handle = "user"

// Who relayed a grant (store.Grant.RelayedRole). "" is a personal agent,
// which every grant recorded before the Operator was.
const (
	GrantRolePersonal    = ""
	GrantRoleInteractive = "interactive"
	GrantRoleUser        = "user"
)

// GrantRelayer is how a grant names who relayed it: "personal agent",
// "interactive agent", or "user". An unknown role reads as the interactive
// agent's, which claims the least: never the user's own hand.
func GrantRelayer(role string) string {
	switch role {
	case GrantRolePersonal:
		return "personal agent"
	case GrantRoleUser:
		return "user"
	}
	return "interactive agent"
}

// GrantReceipt is what an Epic's lead is told of its notarized grant in its
// start notice: the stored record's metadata, the contract's digest checked
// again when the notice is composed, and the user's words, whole or not at
// all. The app fills it from the session's stored grant only, never from
// mail, and only for the session's lead.
type GrantReceipt struct {
	SessionID string
	RelayedBy Handle
	// RelayedRole is who RelayedBy is (GrantRelayer).
	RelayedRole string
	RelayedAt   time.Time
	GrantPath   string
	// ContractPath is "" when the grant names no contract.
	ContractPath   string
	ContractSHA256 string
	// ContractOK says the contract's bytes still have ContractSHA256, read
	// now; a grant with no contract has nothing to check and is ok.
	ContractOK bool
	// Asked is the user's words as relayed: the opening's, or at a later
	// revision the words its amendment was proposed with.
	Asked string
	// Revision is the grant's head revision the receipt describes; 0 or 1
	// is the opening grant. A later one was notarized when the amendment
	// AmID, proposed by ProposedBy, was approved via ApprovedVia (by
	// ApprovedBy, a personal agent, or no one named). A revision with no
	// AmID was amended by the control plane in one phase, on the words
	// RelayedBy (of role RelayedRole) relayed at RelayedAt.
	Revision    int
	AmID        string
	ProposedBy  Handle
	ApprovedVia string
	ApprovedBy  Handle
	// Releases are the reserved actions a later revision releases, each
	// for its exact target; the receipt carries them whole or, withheld,
	// not at all.
	Releases []GrantRelease
	// ChainBroken says the grant's revision chain does not verify, read now.
	ChainBroken bool
	// withheld is set when the start notice had no room for Asked.
	withheld bool
}

// GrantRelease is one reserved action a grant revision releases: the exact
// Reserved: line or Blocked on me entry, and the exact target it is
// released for.
type GrantRelease struct {
	Item, Target string
}

// Complete reports whether the receipt carries the whole grant: the user's
// words in full and a contract that still matches its digest. An incomplete
// receipt sends the lead to `epic grant` before it acts.
func (r GrantReceipt) Complete() bool { return !r.withheld && r.ContractOK && !r.ChainBroken }

// Withheld is r without the user's words, for a start notice with no room
// for them: they are never cut, since a cut restriction reads as a wider
// grant.
func (r GrantReceipt) Withheld() GrantReceipt {
	r.withheld = true
	return r
}

// Render is the receipt as the start notice carries it. Every line of the
// user's words is quoted with "> " and their control, format, and escape
// characters are shown as visible escapes, so no line of the notice that
// follows from them can pose as one of the adapter's (Grant:, Goal:, AMQ:).
func (r GrantReceipt) Render() string {
	var b strings.Builder
	switch {
	case r.Revision > 1 && r.AmID == "":
		fmt.Fprintf(&b, "Grant receipt (revision r%d, recorded by corex when the control plane amended the grant on the user's words; a record, not the user's signature):\n", r.Revision)
		fmt.Fprintf(&b, "- revision: %d\n", r.Revision)
		fmt.Fprintf(&b, "- relayed_by: %s (%s)\n", r.RelayedBy, GrantRelayer(r.RelayedRole))
		fmt.Fprintf(&b, "- relayed_at: %s\n", r.RelayedAt.UTC().Format(time.RFC3339))
	case r.Revision > 1:
		fmt.Fprintf(&b, "Grant receipt (revision r%d, recorded by corex when amendment %s was approved; a record, not the user's signature):\n", r.Revision, r.AmID)
		fmt.Fprintf(&b, "- revision: %d\n", r.Revision)
		fmt.Fprintf(&b, "- proposed_by: %s\n", r.ProposedBy)
		fmt.Fprintf(&b, "- approved_via: %s\n", r.ApprovedVia)
		fmt.Fprintf(&b, "- approved_by: %s\n", noneIfEmpty(string(r.ApprovedBy)))
	case r.RelayedRole == GrantRoleUser:
		b.WriteString("Grant receipt (recorded by corex when the user opened the Epic themselves; a record, not the user's signature):\n")
	default:
		fmt.Fprintf(&b, "Grant receipt (recorded by corex when the Epic opened, from the words the %s relayed; a record, not the user's signature):\n", GrantRelayer(r.RelayedRole))
	}
	if r.Revision <= 1 {
		fmt.Fprintf(&b, "- relayed_by: %s (%s)\n", r.RelayedBy, GrantRelayer(r.RelayedRole))
		fmt.Fprintf(&b, "- relayed_at: %s\n", r.RelayedAt.UTC().Format(time.RFC3339))
	}
	fmt.Fprintf(&b, "- grant_path: %s\n", r.GrantPath)
	fmt.Fprintf(&b, "- contract_path: %s\n", noneIfEmpty(r.ContractPath))
	fmt.Fprintf(&b, "- contract_sha256: %s\n", noneIfEmpty(r.ContractSHA256))
	fmt.Fprintf(&b, "- contract_sha256_ok: %t\n", r.ContractOK)
	fmt.Fprintf(&b, "- complete: %t\n", r.Complete())
	if !r.Complete() {
		why := "the user's words did not fit in this notice"
		switch {
		case r.ChainBroken:
			why = "the grant's revision chain does not verify: stop until the user settles it"
		case !r.ContractOK:
			why = "the contract no longer matches the digest recorded with its revision"
		}
		fmt.Fprintf(&b, "- next_action: corex epic grant %s (%s: read the whole grant before you act)", r.SessionID, why)
		return b.String()
	}
	if r.Revision > 1 {
		b.WriteString("- releases:")
		if len(r.Releases) == 0 {
			b.WriteString(" (none: no reserved action is released)")
		}
		for _, rel := range r.Releases {
			b.WriteString("\n> " + EscapeVisible(rel.Item) + " = " + EscapeVisible(rel.Target))
		}
		b.WriteString("\n")
	}
	b.WriteString("- asked_verbatim:")
	if r.Asked == "" {
		b.WriteString(" (none relayed: the contract is the whole grant)")
		return b.String()
	}
	for _, line := range strings.Split(r.Asked, "\n") {
		b.WriteString("\n> " + EscapeVisible(line))
	}
	return b.String()
}

func noneIfEmpty(s string) string {
	if s == "" {
		return "(none)"
	}
	return s
}

// EscapeVisible shows every control character (C0, DEL, C1), format
// character (Cf: bidi controls, zero-width characters), and line or
// paragraph separator in s as a visible escape (\x1b, \u202e), keeping
// everything else, so text reads verbatim without steering a terminal or
// a model's reading of where a line starts. A backslash is doubled, so an
// escape in the original stays distinguishable from one made here.
func EscapeVisible(s string) string {
	var b strings.Builder
	for _, r := range s {
		switch {
		case r == '\\':
			b.WriteString(`\\`)
		case r == '\t':
			b.WriteRune(r)
		case r < 0x20 || r == 0x7f:
			fmt.Fprintf(&b, `\x%02x`, r)
		case c1(r), unicode.Is(unicode.Cf, r), r == 0x2028, r == 0x2029:
			fmt.Fprintf(&b, `\u%04x`, r)
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}
