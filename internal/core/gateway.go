package core

import (
	"encoding/json/jsontext"
	"reflect"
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

// PersonalRole is the role whose class (IsPersonal) the gateway treats
// specially. Every role of another class but a consultant's (none, implementer, reviewer, ...) is an ordinary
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
	// OffProject marks a personal agent that has a project and does not hold it:
	// what the adapter rings its project for is not its to hear. It is so at the
	// moment of the decision, and no record keeps it.
	OffProject bool `json:"-"`
}

// Session is the session e is in.
func (e Endpoint) Session() SessionKey { return SessionKey{Server: e.Server, SessionID: e.SessionID} }

// Placed reports whether e is known to be in a Rex session.
func (e Endpoint) Placed() bool { return e.Server != "" && e.SessionID != "" }

// Link is a grant the user made: the Operator of Hub (or, for a link without
// one, the personal agents of Personal's session) may write to Epic's lead
// and read Epic (LinkMatchesPersonal). Personal is the session of the
// personal agent that made it; Project, the project that agent held, or else
// PreferredPersonal, that agent again, is set when the link made it the
// Epic's owner, which holds while the Epic's lifecycle names none: it is who
// its reports ring, never a permission.
type Link struct {
	Hub               HubKey     `json:"hub,omitempty"`
	Personal          SessionKey `json:"personal"`
	Project           string     `json:"desk,omitempty"`
	PreferredPersonal Handle     `json:"preferred_personal,omitempty"`
	// Seat is the seat that owns the Epic in this Hub, when one is not the
	// PreferredPersonal's pane agent: channel:<id> for a registered endpoint
	// (which has no handle), pane:<handle> beside it when a record names
	// both. Empty for a link an earlier version wrote.
	Seat      Seat       `json:"seat,omitempty"`
	Epic      SessionKey `json:"epic"`
	CreatedBy Handle     `json:"created_by,omitempty"`
	CreatedAt time.Time  `json:"created_at,omitzero"`
	// OwnedAt is when the owner took the Epic over; zero for the one that
	// made the link.
	OwnedAt time.Time `json:"owned_at,omitzero"`
	// OwnerRev counts the changes of owner this link recorded: each transfer
	// of the Epic is a note of its own, and the recovery of one transfer's
	// note is the same note.
	OwnerRev int64 `json:"owner_rev,omitempty"`
	// Unknown is what a later corex wrote here (internal/store/unknown.go).
	Unknown jsontext.Value `json:",embed"`
}

// Equal reports whether l and o are the same record, whole.
func (l Link) Equal(o Link) bool { return reflect.DeepEqual(l, o) }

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
	// OpNotify is the Hub's ring: the adapter mails the Personal agent that
	// owns an Epic in its own name for an entry of the Hub's inbox. (Up to
	// v1.7.0 also hub notify's, for an outside producer.)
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
	ReasonNotLinked  = "epic_not_linked"
	ReasonUnplaced   = "endpoint_not_in_a_session"
	ReasonCrossEpic  = "cross_epic"
	ReasonUnverified = "unverified_sender"
	ReasonNotify     = "corex_notify_personal"
	// ReasonOffProject: a ring for a project, at an agent that no longer holds it.
	ReasonOffProject     = "project_not_held"
	ReasonOperatorRelay  = "corex_operator_relay"
	ReasonRelayNotLinked = "operator_relay_not_linked"
	// ReasonUnreadableHeader: a file in an inbox whose header cannot be read
	// names no sender to judge, so it is refused (the gate fails closed).
	ReasonUnreadableHeader = "unreadable_header"
)

func allow(reason string) Decision { return Decision{Allow: true, Reason: reason} }
func deny(reason string) Decision  { return Decision{Reason: reason} }

// CanExchange decides whether sender may send op to recipient, or, for a
// message already sent (op.Addressed set), whether recipient may see it now.
// For a sent message, sender is the sender as it was at sending.
func CanExchange(sender, recipient Endpoint, op Operation, links []Link) Decision {
	if a := op.Addressed; a != nil && (a.Server != recipient.Server || a.SessionID != recipient.SessionID || a.Generation != recipient.Generation) {
		return deny(ReasonFenced)
	}
	if op.Unverified && (IsPersonal(recipient.Role) || recipient.Role == ConsultantRole) {
		return deny(ReasonUnverified)
	}
	// Before every generic allow (self, outside, same session): a
	// consultant is the user's collaborator in a Hub tab, never a peer of
	// anything else there.
	if sender.Role == ConsultantRole || recipient.Role == ConsultantRole {
		return consultant(sender, recipient, op)
	}
	if op.Kind == OpNotify && op.System && sender.Handle == recipient.Handle && IsPersonal(recipient.Role) {
		if !recipient.Placed() {
			return deny(ReasonUnplaced)
		}
		if recipient.OffProject {
			return deny(ReasonOffProject)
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
	if IsPersonal(sender.Role) && IsPersonal(recipient.Role) {
		return personalPeers(sender, recipient, op)
	}
	if IsPersonal(sender.Role) || IsPersonal(recipient.Role) {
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
	if sender.Role == ConsultantRole && recipient.Role == ConsultantRole || !IsPersonal(other.Role) {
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
