package core

import "testing"

func TestCanExchangeMatrix(t *testing.T) {
	const srv = "unix:///rex.sock"
	at := func(h Handle, role, session string) Endpoint {
		return Endpoint{Handle: h, Role: role, Server: srv, SessionID: session}
	}
	personalS, epicA, epicB := "session:personal", "session:a", "session:b"
	me := at("claude-01", PersonalRole, personalS)
	leadA := at("claude-03", "implementer", epicA)
	leadA.Lead = true
	implA := at("claude-04", "implementer", epicA)
	revA := at("codex-05", "reviewer", epicA)
	plainA := at("pi-06", "", epicA)
	leadB := at("claude-08", "architect", epicB)
	leadB.Lead = true
	linkA := []Link{{Personal: me.Session(), Epic: leadA.Session()}}
	send := Operation{Kind: OpSend}
	system := Operation{Kind: OpSend, System: true}

	for _, c := range []struct {
		name     string
		from, to Endpoint
		op       Operation
		links    []Link
		allow    bool
		reason   string
	}{
		{"personal to linked epic's lead", me, leadA, send, linkA, false, ReasonPersonalOnly},
		{"personal to linked epic's worker", me, implA, send, linkA, false, ReasonPersonalOnly},
		{"lead to personal", leadA, me, send, linkA, false, ReasonPersonalOnly},
		{"worker to personal", implA, me, send, linkA, false, ReasonPersonalOnly},
		{"personal system mail to a lead", me, leadA, system, linkA, false, ReasonPersonalOnly},
		{"cross-epic leads", leadA, leadB, send, linkA, false, ReasonCrossEpic},
		{"cross-epic system mail", implA, leadB, system, linkA, false, ReasonCrossEpic},
		{"lead to implementer", leadA, implA, send, nil, true, ReasonSameEpic},
		{"worker to its lead", implA, leadA, send, nil, true, ReasonSameEpic},
		{"implementer to reviewer", implA, revA, send, nil, true, ReasonSameEpic},
		{"reviewer replies to implementer", revA, implA, Operation{Kind: OpReply}, nil, true, ReasonSameEpic},
		{"adapter system mail to a lead", implA, leadA, system, nil, true, ReasonSameEpic},
		{"roleless peers", plainA, implA, send, nil, true, ReasonSameEpic},
		{"self", implA, implA, send, nil, true, ReasonSelf},
		{"sender outside rex to a member", Endpoint{Handle: "alice"}, implA, send, nil, true, ReasonOutside},
		{"sender outside rex to a lead", Endpoint{Handle: "alice"}, leadA, send, nil, true, ReasonOutside},
		{"sender outside rex to personal", Endpoint{Handle: "alice"}, me, send, nil, false, ReasonPersonalOnly},
		{"member to a recipient outside rex", implA, Endpoint{Handle: "alice"}, send, nil, false, ReasonUnplaced},
	} {
		t.Run(c.name, func(t *testing.T) {
			d := CanExchange(c.from, c.to, c.op, c.links)
			if d.Allow != c.allow || d.Reason != c.reason {
				t.Errorf("CanExchange = %+v, want allow=%v reason=%s", d, c.allow, c.reason)
			}
		})
	}
}

// A message already sent is seen only by the recipient where it was when
// the message was sent: not after its handle moved to another session, and
// not after it came back (a new generation).
func TestCanExchangeFencesPriorPlacements(t *testing.T) {
	const srv = "unix:///rex.sock"
	sender := Endpoint{Handle: "claude-01", Server: srv, SessionID: "session:a"}
	then := Endpoint{Handle: "codex-02", Server: srv, SessionID: "session:a", Generation: 1}
	sent := Operation{Kind: OpSend, Addressed: &then}
	for _, c := range []struct {
		name   string
		now    Endpoint
		allow  bool
		reason string
	}{
		{"unmoved", then, true, ReasonSameEpic},
		{"moved to another session", Endpoint{Handle: "codex-02", Server: srv, SessionID: "session:b", Generation: 2}, false, ReasonFenced},
		{"came back to the session", Endpoint{Handle: "codex-02", Server: srv, SessionID: "session:a", Generation: 3}, false, ReasonFenced},
		{"on another server", Endpoint{Handle: "codex-02", Server: "unix:///other.sock", SessionID: "session:a", Generation: 1}, false, ReasonFenced},
	} {
		t.Run(c.name, func(t *testing.T) {
			d := CanExchange(sender, c.now, sent, nil)
			if d.Allow != c.allow || d.Reason != c.reason {
				t.Errorf("CanExchange = %+v, want allow=%v reason=%s", d, c.allow, c.reason)
			}
		})
	}
	// The sender's own copy is never fenced by where a recipient went.
	if d := CanExchange(sender, sender, Operation{Kind: OpSend}, nil); !d.Allow {
		t.Errorf("own copy: %+v", d)
	}
}

// Linking takes effect on the next decision and unlinking revokes it: the
// policy reads the grants it is given and keeps none.
func TestCanExchangeFollowsLinks(t *testing.T) {
	const srv = "unix:///rex.sock"
	hub := NewHubKey(srv, "/hub")
	lead := Endpoint{Handle: "claude-02", Role: "implementer", Server: srv, SessionID: "session:a", Lead: true}
	relay := Operation{Kind: OpOperatorRelay, System: true, Hub: hub}
	other := Link{Hub: hub, Epic: SessionKey{Server: srv, SessionID: "session:z"}}
	links := []Link{other}
	if CanExchange(lead, lead, relay, links).Allow {
		t.Fatal("relayed before link")
	}
	links = append(links, Link{Hub: hub, Epic: lead.Session()})
	if d := CanExchange(lead, lead, relay, links); !d.Allow {
		t.Fatalf("after link: %+v", d)
	}
	links = links[:1]
	if CanExchange(lead, lead, relay, links).Allow {
		t.Fatal("relayed after unlink")
	}
	// A link is to the Epic on its server: the same session id elsewhere is
	// another Epic.
	elsewhere := lead
	elsewhere.Server = "unix:///other.sock"
	if CanExchange(elsewhere, elsewhere, relay, []Link{{Hub: hub, Epic: lead.Session()}}).Allow {
		t.Fatal("link matched another server")
	}
}

// Mail without adapter provenance (Unverified) never reaches a Personal
// agent, even under its own handle; a worker still
// takes it as before. notify-personal's doorbell (OpNotify, System, the
// Personal agent's own name) reaches a placed Personal agent and nothing
// else; the fence of prior placements still comes first.
func TestGatewayUnverifiedAndNotifyRules(t *testing.T) {
	const srv = "unix:///rex.sock"
	at := func(h Handle, role, session string) Endpoint {
		return Endpoint{Handle: h, Role: role, Server: srv, SessionID: session}
	}
	me := at("claude-01", PersonalRole, "session:personal")
	implA := at("claude-04", "implementer", "session:a")
	orchA := at("claude-03", "implementer", "session:a")
	orchA.Lead = true
	linkA := []Link{{Personal: me.Session(), Epic: orchA.Session()}}
	raw := Operation{Kind: OpSend, Unverified: true}
	notify := Operation{Kind: OpNotify, System: true}
	offProject := me
	offProject.OffProject = true
	moved := me
	moved.Generation = 1

	for _, c := range []struct {
		name     string
		from, to Endpoint
		op       Operation
		links    []Link
		allow    bool
		reason   string
	}{
		{"raw personal to itself", me, me, raw, linkA, false, ReasonUnverified},
		{"raw linked lead to personal", orchA, me, raw, linkA, false, ReasonUnverified},
		{"raw outsider to personal", Endpoint{Handle: "alice"}, me, raw, nil, false, ReasonUnverified},
		{"raw worker to its lead", implA, orchA, raw, nil, true, ReasonSameEpic},
		{"raw outsider to a worker", Endpoint{Handle: "alice"}, implA, raw, nil, true, ReasonOutside},
		{"raw worker to itself", implA, implA, raw, nil, true, ReasonSelf},
		{"raw peer to a worker", orchA, implA, raw, nil, true, ReasonSameEpic},
		{"adapter-sent personal to itself", me, me, Operation{Kind: OpSend}, nil, true, ReasonSelf},
		{"lead's own system notice", orchA, orchA, Operation{Kind: OpSend, System: true}, nil, true, ReasonSelf},
		{"notify to a placed personal", me, me, notify, nil, true, ReasonNotify},
		{"notify to an unplaced personal", Endpoint{Handle: "claude-01", Role: PersonalRole}, Endpoint{Handle: "claude-01", Role: PersonalRole}, notify, nil, false, ReasonUnplaced},
		{"notify not marked system", me, me, Operation{Kind: OpNotify}, nil, true, ReasonSelf},
		{"notify to another personal", me, at("claude-09", PersonalRole, "session:q"), notify, nil, false, ReasonPersonalOnly},
		{"notify to a worker under its own name", implA, implA, notify, nil, true, ReasonSelf},
		{"notify to a linked lead", me, orchA, notify, linkA, false, ReasonPersonalOnly},
		{"notify of an agent that does not hold its project", offProject, offProject, notify, nil, false, ReasonOffProject},
		{"notify addressed to a prior placement", me, moved, Operation{Kind: OpNotify, System: true, Addressed: &me}, nil, false, ReasonFenced},
	} {
		t.Run(c.name, func(t *testing.T) {
			d := CanExchange(c.from, c.to, c.op, c.links)
			if d.Allow != c.allow || d.Reason != c.reason {
				t.Errorf("CanExchange = %+v, want allow=%v reason=%s", d, c.allow, c.reason)
			}
		})
	}
}

// The Operator's relay (OpOperatorRelay, System, in the lead's own name,
// under a Hub) reaches only the placed lead of an Epic linked to that Hub; anything else it is sent as, or to, is refused, never
// admitted as a self-send, and the fence still comes first.
func TestGatewayOperatorRelayRule(t *testing.T) {
	const srv = "unix:///rex.sock"
	at := func(h Handle, role, session string) Endpoint {
		return Endpoint{Handle: h, Role: role, Server: srv, SessionID: session}
	}
	hub, other := NewHubKey(srv, "/hub"), NewHubKey(srv, "/other")
	leadA := at("claude-03", "implementer", "session:a")
	leadA.Lead = true
	archA := at("claude-06", "architect", "session:a")
	archA.Lead = true
	leadB := at("agy-05", "implementer", "session:b")
	leadB.Lead = true
	implA := at("codex-07", "implementer", "session:a")
	me := at("claude-01", PersonalRole, "session:personal")
	links := []Link{{Hub: hub, Epic: leadA.Session()}, {Personal: me.Session(), Epic: leadB.Session()}}
	relay := func(h HubKey) Operation { return Operation{Kind: OpOperatorRelay, System: true, Hub: h} }
	unplaced := Endpoint{Handle: "claude-03", Role: "implementer", Lead: true}
	moved := leadA
	moved.Generation = 1
	for _, c := range []struct {
		name     string
		from, to Endpoint
		op       Operation
		allow    bool
		reason   string
	}{
		{"to the lead of an Epic of the Hub", leadA, leadA, relay(hub), true, ReasonOperatorRelay},
		{"to a design Epic's architect lead", archA, archA, relay(hub), true, ReasonOperatorRelay},
		{"under another Hub", leadA, leadA, relay(other), false, ReasonRelayNotLinked},
		{"under no Hub", leadA, leadA, relay(""), false, ReasonRelayNotLinked},
		{"to a lead linked only to a personal session", leadB, leadB, relay(hub), false, ReasonRelayNotLinked},
		{"not marked system", leadA, leadA, Operation{Kind: OpOperatorRelay, Hub: hub}, false, ReasonRelayNotLinked},
		{"to the lead in another member's name", implA, leadA, relay(hub), false, ReasonRelayNotLinked},
		{"to a member that does not lead", implA, implA, relay(hub), false, ReasonRelayNotLinked},
		{"to a personal agent", me, me, relay(hub), false, ReasonRelayNotLinked},
		{"to an unplaced lead", unplaced, unplaced, relay(hub), false, ReasonRelayNotLinked},
		{"addressed to a prior placement", leadA, moved, Operation{Kind: OpOperatorRelay, System: true, Hub: hub, Addressed: &leadA}, false, ReasonFenced},
	} {
		t.Run(c.name, func(t *testing.T) {
			d := CanExchange(c.from, c.to, c.op, links)
			if d.Allow != c.allow || d.Reason != c.reason {
				t.Errorf("CanExchange = %+v, want allow=%v reason=%s", d, c.allow, c.reason)
			}
		})
	}
}

// Two placed personal agents of one Hub (the same Rex session, or sessions
// whose policy is the same Hub) exchange ordinary verified mail; nothing
// else passes between personal agents, and the fence and the unverified
// rule still come first.
func TestCanExchangePersonalPeers(t *testing.T) {
	const srv = "unix:///rex.sock"
	hub, other := NewHubKey(srv, "/me"), NewHubKey(srv, "/other")
	at := func(h Handle, session string, k HubKey) Endpoint {
		return Endpoint{Handle: h, Role: PersonalRole, Server: srv, SessionID: session, Hub: k}
	}
	me := at("agy-20", "session:hub", hub)
	mate := at("agy-15", "session:hub", hub)
	mateNoHub := at("agy-15", "session:hub", "")
	meNoHub := at("agy-20", "session:hub", "")
	away := at("claude-30", "session:hub-2", hub)
	elsewhere := at("claude-31", "session:other", other)
	stranger := at("claude-32", "session:loose", "")
	unplaced := Endpoint{Handle: "agy-15", Role: PersonalRole}
	unplacedMe := Endpoint{Handle: "agy-20", Role: PersonalRole}
	lead := Endpoint{Handle: "agy-02", Role: "implementer", Server: srv, SessionID: "session:a", Lead: true}
	links := []Link{{Hub: hub, Epic: lead.Session()}}
	send, reply := Operation{Kind: OpSend}, Operation{Kind: OpReply}
	moved := mate
	moved.Generation = 1
	for _, c := range []struct {
		name     string
		from, to Endpoint
		op       Operation
		allow    bool
		reason   string
	}{
		{"same session send", me, mate, send, true, ReasonPersonalPeer},
		{"same session reply", mate, me, reply, true, ReasonPersonalPeer},
		{"same session without a Hub", meNoHub, mateNoHub, send, true, ReasonPersonalPeer},
		{"same Hub across sessions send", me, away, send, true, ReasonPersonalPeer},
		{"same Hub across sessions reply", away, me, reply, true, ReasonPersonalPeer},
		{"another Hub", me, elsewhere, send, false, ReasonPersonalOnly},
		{"another Hub reply", elsewhere, me, reply, false, ReasonPersonalOnly},
		{"another session of no Hub", me, stranger, send, false, ReasonPersonalOnly},
		{"both of no Hub across sessions", meNoHub, stranger, send, false, ReasonPersonalOnly},
		{"to an unplaced personal", me, unplaced, send, false, ReasonUnplaced},
		{"from an unplaced personal", unplaced, me, send, false, ReasonUnplaced},
		{"both unplaced", unplacedMe, unplaced, send, false, ReasonUnplaced},
		{"unverified raw mail", me, mate, Operation{Kind: OpSend, Unverified: true}, false, ReasonUnverified},
		{"unverified raw reply", me, mate, Operation{Kind: OpReply, Unverified: true}, false, ReasonUnverified},
		{"notify to a peer", me, mate, Operation{Kind: OpNotify, System: true}, false, ReasonPersonalOnly},
		{"notify not marked system to a peer", me, mate, Operation{Kind: OpNotify}, false, ReasonPersonalOnly},
		{"operator relay to a peer", me, mate, Operation{Kind: OpOperatorRelay, System: true, Hub: hub}, false, ReasonRelayNotLinked},
		{"adapter system send to a peer", me, mate, Operation{Kind: OpSend, System: true}, false, ReasonPersonalOnly},
		{"addressed to the peer's prior placement", me, moved, Operation{Kind: OpSend, Addressed: &mate}, false, ReasonFenced},
		{"addressed to the peer as placed now", me, mate, Operation{Kind: OpReply, Addressed: &mate}, true, ReasonPersonalPeer},
		{"a Hub's personal does not mail its linked Epic's lead", me, lead, send, false, ReasonPersonalOnly},
	} {
		t.Run(c.name, func(t *testing.T) {
			d := CanExchange(c.from, c.to, c.op, links)
			if d.Allow != c.allow || d.Reason != c.reason {
				t.Errorf("CanExchange = %+v, want allow=%v reason=%s", d, c.allow, c.reason)
			}
		})
	}
}

// The two system allow reasons are named in README.md and docs/design.md;
// they carry corex's name, not the pre-rename adapter's.
func TestSystemAllowReasonsNameCorex(t *testing.T) {
	for got, want := range map[string]string{
		ReasonNotify:        "corex_notify_personal",
		ReasonOperatorRelay: "corex_operator_relay",
	} {
		if got != want {
			t.Errorf("reason %q, want %q", got, want)
		}
	}
}
