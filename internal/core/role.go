package core

// A role answers several independent questions about its agent: where it
// is in its session (Standing, which admission reads), whether the
// ordinary roster lists it, whether its session-mates hear of it, whether a
// crew's watchdog supervises it, whether closing an Epic waits for it, what
// it may do, and whom it may mail. Capabilities is that row; RoleCaps is the
// one table of rows, so a new role is one entry and no caller asks "is it a
// personal agent" for a question that is about something else.

// Standing is what an agent of a role is in its Rex session (its placement
// category), which is what the session's host facts (SessionFacts) are
// derived from.
type Standing uint8

const (
	// StandCrew: a member of the session's work (an Epic's crew), which
	// makes the session an Epic's.
	StandCrew Standing = iota
	// StandPersonal: the user's own agent, which makes the session a Hub's.
	StandPersonal
	// StandConsultant: an agent consult open launched in a tab of a Hub
	// session; it neither makes the session an Epic's nor keeps a personal
	// agent from starting there.
	StandConsultant
)

// MailScope is whom an agent of a role writes to, as its start notice
// (SessionNotice) teaches it. It is guidance: the gateway (CanExchange)
// decides each exchange from the endpoints' roles.
type MailScope uint8

const (
	// MailSession: the members of its session, by handle.
	MailSession MailScope = iota
	// MailNamed: only the agents its role prompt names.
	MailNamed
	// MailHubPersonal: only the personal agents of its Hub, by handle.
	MailHubPersonal
)

// Capabilities is one role's row.
type Capabilities struct {
	Standing Standing
	// Listed: the ordinary roster (agent list without --all) shows it.
	Listed bool
	// Announced: its session-mates hear when it joins or leaves, its
	// departure is mailed to a lead, it is told of its mates and of who
	// stands for the human, and it hears of theirs.
	Announced bool
	// Supervised: its Epic's watcher looks after it, and its turn errors are
	// routed among its session's agents.
	Supervised bool
	// Unrest: closing its Epic waits until it is at rest.
	Unrest bool
	// Summons: it may summon a peer (GuardSummoner).
	Summons bool
	// Retirable: agent retire closes it.
	Retirable bool
	Mail      MailScope
}

// Crew reports whether the agent takes part in its session's crew work: it
// is briefed with the crew's conventions, holds a crew's claim, counts
// toward the summon cap, shares a worker's tab, can take over a stalled
// goal, and is a member as its Epic's view and panels see it.
func (c Capabilities) Crew() bool { return c.Standing == StandCrew }

// RetiresPeers reports whether an agent of the row may retire a peer (agent
// retire): one that may start peers may also close them.
func (c Capabilities) RetiresPeers() bool { return c.Summons }

// StartsPeers reports whether its start notice points it at starting peers:
// a crew member that may summon.
func (c Capabilities) StartsPeers() bool { return c.Crew() && c.Summons }

var (
	crewRow = Capabilities{Standing: StandCrew, Listed: true, Announced: true, Supervised: true, Unrest: true, Summons: true, Retirable: true, Mail: MailSession}
	// A personal agent talks to the user and its Hub's personal agents; it
	// coordinates Epics through its Hub and summons nothing.
	personalRow = Capabilities{Standing: StandPersonal, Mail: MailNamed}
	// A consultant is the user's collaborator in a tab of the Hub: listed
	// beside the personal agents, no crew peer, supervised by no watchdog,
	// in no Epic a close waits on, and it starts or retires nobody.
	consultantRow = Capabilities{Standing: StandConsultant, Listed: true, Mail: MailHubPersonal}
)

// ConsultantRole is the role of an agent consult open launched.
const ConsultantRole = "consultant"

// CoordinatorRole is what the personal agent that holds the project of an
// appointed project is called: in its record, its pane head, and by its role
// prompt and routing. It names an agent and permits nothing: what a personal
// agent may do for a project is read from the project's appointment and from
// who holds its project.
const CoordinatorRole = "coordinator"

// IsPersonal reports whether role is one of the personal class: a personal
// agent, or one called a Coordinator. Every question about the user's own
// agents asks this, never which of the two names it has.
func IsPersonal(role string) bool { return ClassOf(role) == ClassPersonal }

// StandingRole is what an agent of role is called while it coordinates its
// project (coordinates), or does not: the two names of the personal class are
// one role, and any other role is itself. A name read from a record or a pane
// head is an earlier moment's, or an earlier agent's, so it is settled here.
func StandingRole(role string, coordinates bool) string {
	switch {
	case !IsPersonal(role):
		return role
	case coordinates:
		return CoordinatorRole
	}
	return PersonalRole
}

// RoleClass is a class of roles that RoleCaps gives one row and the gateway
// (CanExchange) treats alike. The classes are enumerable (RoleClasses), so a
// test can require a witness of each one instead of keeping its own list.
type RoleClass uint8

const (
	// ClassMember: every role but the two below, an ordinary crew member:
	// none (RoleNone), a crew role, a custom one.
	ClassMember RoleClass = iota
	// ClassPersonal: PersonalRole and CoordinatorRole (IsPersonal).
	ClassPersonal
	// ClassConsultant: ConsultantRole.
	ClassConsultant
	roleClasses // the number of classes
)

func (c RoleClass) String() string {
	switch c {
	case ClassMember:
		return "member"
	case ClassPersonal:
		return "personal"
	case ClassConsultant:
		return "consultant"
	}
	return "unknown"
}

// RoleClasses lists every role class.
func RoleClasses() []RoleClass {
	out := make([]RoleClass, roleClasses)
	for i := range out {
		out[i] = RoleClass(i)
	}
	return out
}

// ClassOf is role's class.
func ClassOf(role string) RoleClass {
	switch role {
	case PersonalRole, CoordinatorRole:
		return ClassPersonal
	case ConsultantRole:
		return ClassConsultant
	}
	return ClassMember
}

// roleRows is the one table of rows, one per class.
var roleRows = [roleClasses]Capabilities{
	ClassMember:     crewRow,
	ClassPersonal:   personalRow,
	ClassConsultant: consultantRow,
}

// RoleCaps is the row of role. Every role but a personal agent's and a
// consultant's (none, a crew role, a custom one) is an ordinary crew member.
func RoleCaps(role string) Capabilities { return roleRows[ClassOf(role)] }

// Stealth reports whether an agent of role takes no part in its session's
// crew work (RoleCaps(role).Crew is false). Callers ask the dimension their
// question is about instead.
func Stealth(role string) bool { return !RoleCaps(role).Crew() }

// Standings is a set of placements: the ones a session's live agents hold.
type Standings uint8

// Add puts p in the set.
func (s *Standings) Add(p Standing) { *s |= 1 << p }

// Has reports whether p is in the set.
func (s Standings) Has(p Standing) bool { return s&(1<<p) != 0 }

// SelfReads is which of an Epic's own agents the gate that admits the
// Operator also admits, each to read its own Epic's session only.
type SelfReads int

const (
	// NoSelfReads admits the Operator alone.
	NoSelfReads SelfReads = iota
	// LeadSelfReads also admits the Epic's lead (its view, `epic show`).
	LeadSelfReads
	// MemberSelfReads also admits every live agent of the Epic, its lead
	// included (its grant, `epic grant`, which each of them runs under).
	MemberSelfReads
)
