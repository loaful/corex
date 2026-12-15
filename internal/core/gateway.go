package core

import (
	"slices"
	"time"
)

// The gateway policy decides which agents may exchange mail on the one AMQ
// root every agent shares. Rex sessions are Epics: an Epic's members work
// together and nothing crosses between Epics. The user reaches an Epic only
// through its Hub: the Operator's message (`hub send`, `hub reply`) goes to
// the lead of an Epic linked to that Hub, in the lead's own name
// (OpOperatorRelay), and what the Epic tells the user is kept in the Hub's
// inbox, which rings a personal agent in its own name (OpNotify). The
// Personal agents of one Hub (one Rex session, or sessions of the same Hub)
// also mail each other, to hand work over between the user's assistants.
//
// A message the adapter has no provenance record of (written with amq
// directly) names a sender it cannot vouch for, so it never reaches a
// Personal agent, whichever handle it names. The one way an outside producer
// reaches a Personal agent is `hub notify`: the adapter sends it in the
// Personal agent's own name, as a system notice.
//
// The policy holds for every supported path (the adapter's managed mail
// commands and its arrival gate). Any process of the same UNIX user can still
// write the mailbox files directly: the gateway is not a sandbox.

// PersonalRole is the role the gateway treats specially. Every other role
// but a consultant's (none, implementer, reviewer, ...) is an ordinary
// member of its Epic.
const PersonalRole = "personal"

// SessionKey names a Rex session (an Epic, or a Personal agent's session)
// across servers.
type SessionKey struct {
	Server    string `json:"server"`
	SessionID string `json:"session_id"`
}

// Endpoint is an agent as the gateway sees it at one moment: its handle and
// role, and where it is. Generation counts the moves of the handle between
// sessions (store.Fence.Generation), so mail addressed to it before a move
// is told from mail addressed to it now. Lead marks the agent that runs its
// Epic's goal (the app layer knows which).
type Endpoint struct {
	Handle     Handle `json:"handle"`
	Role       string `json:"role,omitempty"`
	Server     string `json:"server,omitempty"`
	SessionID  string `json:"session_id,omitempty"`
	Generation int    `json:"generation,omitempty"`
	Lead       bool   `json:"lead,omitempty"`
	// Hub is the Hub a personal agent or a consultant is a member of: set
	// by the app only for a live one with a valid lease in a session whose
	// policy is that Hub's (LinkMatchesPersonal), and for a consultant only
	// while its launch receipt is open.
	Hub HubKey `json:"hub,omitempty"`
}

// Session is the session e is in.
func (e Endpoint) Session() SessionKey { return SessionKey{Server: e.Server, SessionID: e.SessionID} }

// Placed reports whether e is known to be in a Rex session.
func (e Endpoint) Placed() bool { return e.Server != "" && e.SessionID != "" }

// Link is a grant the user made: the Operator of Hub (or, for a link without
// one, the personal agents of Personal's session) may write to Epic's lead
// and read Epic (LinkMatchesPersonal). Personal is the session of the
// personal agent that made it; PreferredPersonal is the personal agent that
// made it, a preference and never a permission.
type Link struct {
	Hub               HubKey     `json:"hub,omitempty"`
	Personal          SessionKey `json:"personal"`
	PreferredPersonal Handle     `json:"preferred_personal,omitempty"`
	Epic              SessionKey `json:"epic"`
	CreatedBy         Handle     `json:"created_by,omitempty"`
	CreatedAt         time.Time  `json:"created_at,omitzero"`
}

// SameGrant reports whether l and o grant the same channel: the same Epic
// to the same Hub, or, for links without a Hub, to the same session.
func (l Link) SameGrant(o Link) bool {
	if l.Epic != o.Epic || l.Hub != o.Hub {
		return false
	}
	return l.Hub != "" || l.Personal == o.Personal
}

// OpKind is what a message was sent as.
type OpKind string

const (
	OpSend  OpKind = "send"
	OpReply OpKind = "reply"
	// OpNotify is hub notify's doorbell: the adapter mails a Personal
	// agent in its own name for an outside producer (an Inbox or Timer
	// entry).
	OpNotify OpKind = "notify"
	// OpOperatorRelay carries the Operator's message (`hub send`, `hub
	// reply`) to an Epic's lead as a control directive: the adapter mails the
	// lead in its own name, under the Hub (Operation.Hub) the Epic is linked
	// to, with the directive's request id (ControlRequestID, hub:<seq>).
	OpOperatorRelay OpKind = "operator_relay"
)

// OpKinds lists every OpKind, so a test can require that each is exercised.
func OpKinds() []OpKind { return []OpKind{OpSend, OpReply, OpNotify, OpOperatorRelay} }

// Operation is a message as it was sent. System is true only when the
// adapter's own provenance record says the adapter sent it; a header label or
// a "system" sender name never sets it. Addressed, for a message already
// sent, is the recipient as it was when the message was sent: a reader that
// has moved since is no longer it. Unverified marks a message the adapter has
// no provenance record of: its sender is only the name in its header.
type Operation struct {
	Kind             OpKind `json:"op"`
	ControlRequestID string `json:"control_request_id,omitempty"`
	System           bool   `json:"system,omitempty"`
	// Hub is the Hub an OpOperatorRelay was sent for.
	Hub        HubKey    `json:"hub,omitempty"`
	Addressed  *Endpoint `json:"-"`
	Unverified bool      `json:"-"`
}

// Decision is the gateway's answer; Reason names the rule that decided.
type Decision struct {
	Allow  bool   `json:"allow"`
	Reason string `json:"reason"`
}

// Reasons a decision gives.
const (
	ReasonSelf            = "self"
	ReasonSameEpic        = "same_epic"
	ReasonPersonalPeer    = "personal_peer_same_hub"
	ReasonPersonalConsult = "personal_consultant_same_hub"
	ReasonConsultIsolated = "consultant_reaches_only_its_hubs_personal_agents"
	ReasonOutside         = "sender_outside_rex"
	ReasonFenced          = "addressed_to_prior_placement"
	ReasonPersonalOnly    = "personal_reaches_only_its_hubs_personal_agents"
	// ReasonNotLinked: an Epic not linked to the caller's Hub or session,
	// whose view, grant, or inbox it may not read.
	ReasonNotLinked      = "epic_not_linked"
	ReasonUnplaced       = "endpoint_not_in_a_session"
	ReasonCrossEpic      = "cross_epic"
	ReasonUnverified     = "unverified_sender"
	ReasonNotify         = "adapter_notify_personal"
	ReasonOperatorRelay  = "adapter_operator_relay"
	ReasonRelayNotLinked = "operator_relay_not_linked"
	// ReasonUnreadableHeader: a file in an inbox whose header cannot be read
	// names no sender to judge, so it is refused (the gate fails closed).
	ReasonUnreadableHeader = "unreadable_header"
)

// DescribeReason returns a plain-language explanation of a gateway decision
// reason while leaving the machine-readable snake_case constant unchanged.
func DescribeReason(reason string) string {
	switch reason {
	case ReasonSelf:
		return "self-addressed mail"
	case ReasonSameEpic:
		return "both agents are in the same Epic"
	case ReasonPersonalPeer:
		return "both personal agents belong to the same Hub"
	case ReasonPersonalConsult:
		return "the consultant and personal agent belong to the same Hub"
	case ReasonConsultIsolated:
		return "a consultant can only exchange mail with personal agents in its own Hub"
	case ReasonOutside:
		return "sender is outside Rex"
	case ReasonFenced:
		return "this message belongs to an earlier session or pane placement"
	case ReasonPersonalOnly:
		return "a personal agent can only exchange direct mail with other personal agents or consultants in its own Hub or session"
	case ReasonNotLinked:
		return "this Epic is not linked to your Hub or session"
	case ReasonUnplaced:
		return "one of the agents is not currently active in a Rex session"
	case ReasonCrossEpic:
		return "agents in different Epics cannot exchange mail or read each other's views"
	case ReasonUnverified:
		return "the sender could not be verified by the adapter"
	case ReasonNotify:
		return "adapter notification to a personal agent"
	case ReasonOperatorRelay:
		return "operator relay to a linked Epic's lead"
	case ReasonRelayNotLinked:
		return "an operator can only relay messages to the lead of an Epic linked to its Hub"
	case ReasonUnreadableHeader:
		return "the message header could not be read"
	default:
		return "blocked by mail gateway policy"
	}
}

func allow(reason string) Decision { return Decision{Allow: true, Reason: reason} }
func deny(reason string) Decision  { return Decision{Reason: reason} }

// CanExchange decides whether sender may send op to recipient, or, for a
// message already sent (op.Addressed set), whether recipient may see it now.
// For a sent message, sender is the sender as it was at sending.
func CanExchange(sender, recipient Endpoint, op Operation, links []Link) Decision {
	if a := op.Addressed; a != nil && (a.Server != recipient.Server || a.SessionID != recipient.SessionID || a.Generation != recipient.Generation) {
		return deny(ReasonFenced)
	}
	if op.Unverified && (recipient.Role == PersonalRole || recipient.Role == ConsultantRole) {
		return deny(ReasonUnverified)
	}
	// Before every generic allow (self, outside, same session): a
	// consultant is the user's collaborator in a Hub tab, never a peer of
	// anything else there.
	if sender.Role == ConsultantRole || recipient.Role == ConsultantRole {
		return consultant(sender, recipient, op)
	}
	if op.Kind == OpNotify && op.System && sender.Handle == recipient.Handle && recipient.Role == PersonalRole {
		if !recipient.Placed() {
			return deny(ReasonUnplaced)
		}
		return allow(ReasonNotify)
	}
	if op.Kind == OpOperatorRelay {
		// The Operator's message reaches only a lead, in its own name, of an
		// Epic linked to the Hub it was sent for.
		if op.System && sender.Handle == recipient.Handle && recipient.Lead && recipient.Placed() && op.Hub != "" &&
			slices.ContainsFunc(links, func(l Link) bool { return l.Epic == recipient.Session() && l.Hub == op.Hub }) {
			return allow(ReasonOperatorRelay)
		}
		return deny(ReasonRelayNotLinked)
	}
	if sender.Handle == recipient.Handle {
		return allow(ReasonSelf)
	}
	if sender.Role == PersonalRole && recipient.Role == PersonalRole {
		return personalPeers(sender, recipient, op)
	}
	if sender.Role == PersonalRole || recipient.Role == PersonalRole {
		return deny(ReasonPersonalOnly)
	}
	if !recipient.Placed() {
		return deny(ReasonUnplaced)
	}
	if !sender.Placed() {
		// A handle the adapter never adopted (the user, a script on the
		// queue) reaches the members it mails, as it always has.
		return allow(ReasonOutside)
	}
	if sender.Session() != recipient.Session() {
		return deny(ReasonCrossEpic)
	}
	return allow(ReasonSameEpic)
}

// personalPeers decides an exchange between two Personal agents: the user's
// own assistants of one Hub hand each other work, so ordinary mail (a send
// or a reply, never the adapter's own) passes between two placed ones in the
// same Rex session or in sessions of the same Hub. Nothing else does: a
// notify stays self-only.
func personalPeers(sender, recipient Endpoint, op Operation) Decision {
	if (op.Kind != OpSend && op.Kind != OpReply) || op.System {
		return deny(ReasonPersonalOnly)
	}
	if !sender.Placed() || !recipient.Placed() {
		return deny(ReasonUnplaced)
	}
	if sender.Session() == recipient.Session() || (sender.Hub != "" && sender.Hub == recipient.Hub) {
		return allow(ReasonPersonalPeer)
	}
	return deny(ReasonPersonalOnly)
}

// consultant decides an exchange with a consultant on either side: only
// verified ordinary mail (a send or a reply, never the adapter's own)
// between a placed consultant and a placed personal agent, in the same Rex
// session or of the same nonempty Hub. A consultant mails no other
// consultant, worker, or itself; an unplaced endpoint (one
// departed or closed) takes and sends nothing new.
func consultant(sender, recipient Endpoint, op Operation) Decision {
	c, other := sender, recipient
	if recipient.Role == ConsultantRole {
		c, other = recipient, sender
	}
	if sender.Role == ConsultantRole && recipient.Role == ConsultantRole || other.Role != PersonalRole {
		return deny(ReasonConsultIsolated)
	}
	if (op.Kind != OpSend && op.Kind != OpReply) || op.System || op.Unverified {
		return deny(ReasonConsultIsolated)
	}
	if !c.Placed() || !other.Placed() {
		return deny(ReasonUnplaced)
	}
	if c.Session() == other.Session() || (c.Hub != "" && c.Hub == other.Hub) {
		return allow(ReasonPersonalConsult)
	}
	return deny(ReasonConsultIsolated)
}
