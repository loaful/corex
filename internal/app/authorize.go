package app

import (
	"github.com/loaful/corex/internal/fault"
	"github.com/loaful/corex/internal/fsutil"
)

// The control plane's authorization is derived, not stored: a capability is
// exercised on a target by a seat the gate resolved (operator.go), and
// Authorize says whether that seat has it on that target. There is no ACL and
// no authority enum: the seat is the user's shell, a pane's personal agent
// linked to a Hub (pane:<handle>), or a registered endpoint of a Hub
// (channel:<id>), and a pane's seat and an endpoint's seat of the same Hub
// answer alike.

// Cap is what a command does, in the closed set Authorize decides.
type Cap string

const (
	// CapEpicOpen opens an Epic of a Hub.
	CapEpicOpen Cap = "epic.open"
	// CapEpicClose closes or revives an Epic of a Hub.
	CapEpicClose Cap = "epic.close"
	// CapEpicRead reads an Epic's records: its grant, its state, its artifacts.
	CapEpicRead Cap = "epic.read"
	// CapEpicTake takes an Epic of a Hub over from its owner.
	CapEpicTake Cap = "epic.take"
	// CapEpicAmend commits a new grant revision of an Epic of a Hub.
	CapEpicAmend Cap = "epic.amend"
	// CapDeliveryClaim claims the delivery of an Epic of a Hub.
	CapDeliveryClaim Cap = "epic.delivery_claim"
	// CapProject reads a Hub's projects, sends to one, and appoints or
	// dismisses its Coordinator.
	CapProject Cap = "project"
	// CapHub works the Hub itself: its inbox, its session, its consults.
	CapHub Cap = "hub"
	// CapIntervention disposes of an occurrence of the human queue: claiming
	// it for the caller's seat and escalating it. A seat of the Hub's alone
	// (and the user's): an agent no seat of a Hub speaks for holds no
	// occurrence.
	CapIntervention Cap = "intervention"
	// CapObserve reads what corex recorded: its logs and its streams.
	CapObserve Cap = "observe"
	// CapEndpointBind opens or closes a seat binding of a Hub's endpoint.
	CapEndpointBind Cap = "endpoint.bind"
	// CapTierUser is the user's own settings (cli.TierUser): the user's shell
	// alone (policy P-L4).
	CapTierUser Cap = "tier_user"
)

// Caps is the closed set Authorize decides, and the only capabilities a
// command may name. CapDeliveryClaim is in the set and no command names it
// yet: `epic delivery-claim` is the command that will.
func Caps() []Cap {
	return []Cap{CapEpicOpen, CapEpicClose, CapEpicRead, CapEpicAmend, CapEpicTake, CapHub, CapIntervention, CapProject, CapObserve, CapEndpointBind, CapTierUser}
}

// Target is what a capability is exercised on: the Hub whose records the
// command changes, and the Epic when it names one. An empty HubDir is a
// target of no Hub (an Epic linked nowhere, a command that names none). Which
// project of a Hub an Epic belongs to, and who may act on it, is the
// coordinated rule's (refuseCoordinatedEpic), asked after this one.
type Target struct {
	HubDir  string
	Session string
}

// Authorize reports whether op may exercise cap on t, or the refusal. It is
// derived from the seat alone:
//
//   - the user's shell: every capability;
//   - a seat of a Hub (a pane's personal agent linked to it, or a registered
//     endpoint): the capability on that Hub's targets alone, an endpoint's
//     seat and a pane's answering alike; a target of no Hub is no seat's;
//   - any other Operator the gate admits (a personal agent linked to no Hub,
//     a standalone agent the user started, a harness no hook adopted): the
//     coordination writes, never the control plane's own (amending an Epic,
//     taking one over, delivering one, binding an endpoint).
func (e Env) Authorize(op Operator, cap Cap, t Target) error {
	if op.User() || cap == CapObserve {
		return nil
	}
	if dir, ok := op.seatHub(); ok {
		if t.HubDir == "" || !sameHubDir(t.HubDir, dir) {
			where := t.HubDir
			if where == "" {
				where = "a target of no Hub"
			}
			return refusal(fault.PermissionDenied, "refused", "%s speaks for the Hub %s, not for %s", op.Seat(), dir, where)
		}
		return nil
	}
	switch cap {
	case CapEpicOpen, CapEpicClose, CapEpicRead, CapProject, CapHub:
		return nil
	}
	return refusal(fault.PermissionDenied, "refused", "%s is no seat of a Hub: %s needs the user, a personal agent or endpoint of the Hub, or its Coordinator", op.Seat(), cap)
}

// authorizeHub is Authorize for a command whose Hub the --hub flag names: a
// seat of a Hub is refused a flag naming another Hub, and takes its own Hub
// when the flag names none. The Hub directory the command runs on comes back.
func (e Env) authorizeHub(op Operator, cap Cap, flag string) (string, error) {
	dir, err := hubFlagDir(flag)
	if err != nil {
		return "", err
	}
	if own, ok := op.seatHub(); ok && !op.User() {
		if dir == "" {
			return own, nil
		}
		if !sameHubDir(dir, own) {
			return "", e.Authorize(op, cap, Target{HubDir: dir})
		}
		return dir, nil
	}
	if !op.User() {
		if err := e.Authorize(op, cap, Target{HubDir: dir}); err != nil {
			return "", err
		}
	}
	return dir, nil
}

// authorizeSeat is Authorize for a seat of a Hub: any other Operator keeps the
// admission its own checks make, and none of them is a seat's to widen.
func (e Env) authorizeSeat(op Operator, cap Cap, dir string) error {
	if _, ok := op.seatHub(); !ok {
		return nil
	}
	return e.Authorize(op, cap, Target{HubDir: dir})
}

// authorizeEpic is Authorize on the Hub an Epic's lifecycle records, for the
// commands that name an Epic: a seat of a Hub acts on its own Hub's Epics
// alone. A pane's personal agent keeps the link checks its own paths make.
func (e Env) authorizeEpic(op Operator, cap Cap, session string) error {
	if op.User() {
		return nil
	}
	if _, ok := op.seatHub(); ok && op.Agent != nil {
		// A pane personal agent of a Hub keeps the link checks its own paths
		// make (linkTo, personalLinked, mayReadGrant).
		return nil
	}
	lc, has, err := e.Store.EpicLifecycle(session)
	if err != nil {
		return err
	}
	var dir string
	if has {
		dir = lc.Hub.Dir()
	}
	return e.Authorize(op, cap, Target{HubDir: dir, Session: session})
}

// sameHubDir reports whether a and b name the same Hub directory, by physical
// path when either is a symlink.
func sameHubDir(a, b string) bool {
	if a == b {
		return true
	}
	ra, err := fsutil.ResolvePath(a)
	if err != nil {
		return false
	}
	rb, err := fsutil.ResolvePath(b)
	return err == nil && ra == rb
}
