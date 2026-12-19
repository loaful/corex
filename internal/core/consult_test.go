package core

import "testing"

// A consultant is admitted only from its launch receipt, in a Hub session
// that is not mixed: never from a label, a role join, or a crew; a user's
// unlabelled start beside consultants still becomes personal, while a
// managed launch never does; and a consultant keeps its role for good.
func TestConsultAdmission(t *testing.T) {
	with := func(p HostMode, roles ...string) SessionFacts {
		f := SessionFacts{Policy: p}
		for _, r := range roles {
			f.Count(r)
		}
		return f
	}
	hub := with(HostHub, PersonalRole)
	beside := with(HostHub, PersonalRole, ConsultantRole, ConsultantRole)

	for name, f := range map[string]SessionFacts{"hub": hub, "beside consultants": beside, "hub, no personal live": with(HostHub)} {
		if r := AdmitConsultant(f, ""); r != "" {
			t.Errorf("%s: a receipt-bound consultant refused: %s", name, r)
		}
		if r := AdmitRole(f, "", ConsultantRole); r != ReasonSessionPure {
			t.Errorf("%s: a consultant label or join admitted: %q", name, r)
		}
		for _, role := range []string{"implementer", "reviewer", "architect", ""} {
			if role == "" {
				continue
			}
			if r := AdmitRole(f, "", role); r != ReasonSessionPure {
				t.Errorf("%s: %s admitted in a Hub: %q", name, role, r)
			}
		}
		if r := AdmitRole(f, "", PersonalRole); r != "" {
			t.Errorf("%s: a personal agent refused: %s", name, r)
		}
	}
	// An ordinary unlabelled start beside consultants: personal.
	if IntendedRole(beside, RoleNone, false, false, true) != PersonalRole || beside.Epic() || beside.Conflict() {
		t.Errorf("consultants made the Hub an Epic's or mixed: epic %v conflict %v", beside.Epic(), beside.Conflict())
	}
	// A managed launch (summoned or labelled) never becomes personal.
	if IntendedRole(beside, "implementer", false, false, true) != "implementer" || IntendedRole(beside, RoleNone, true, false, true) != RoleNone || IntendedRole(beside, RoleNone, false, true, true) != RoleNone {
		t.Error("a labelled, summoned, or delegated start became personal beside consultants")
	}
	// Outside a Hub session, or in a mixed one: never.
	for name, f := range map[string]SessionFacts{
		"epic":          with(HostEpic, "implementer"),
		"none":          with(HostNone),
		"mixed legacy":  with(HostHub, PersonalRole, "implementer"),
		"hub with crew": {Policy: HostHub, Crew: true},
	} {
		if r := AdmitConsultant(f, ""); r != ReasonSessionPure {
			t.Errorf("%s: a consultant admitted: %q", name, r)
		}
	}
	if r := AdmitRole(with(HostEpic), "", ConsultantRole); r != ReasonConsultLaunchOnly {
		t.Errorf("a consultant label in an Epic: %q", r)
	}
	// Role locks: a consultant never takes another role, and nothing else
	// becomes a consultant from a receipt.
	if r := AdmitRole(hub, ConsultantRole, PersonalRole); r != ReasonRoleLocked {
		t.Errorf("consultant -> personal: %q", r)
	}
	for _, from := range []string{PersonalRole, "implementer", "architect"} {
		if r := AdmitConsultant(hub, from); r != ReasonRoleLocked {
			t.Errorf("%s -> consultant from a receipt: %q", from, r)
		}
	}
	if c := RoleCaps(ConsultantRole); c.Crew() || !c.Listed || c.Announced || c.Supervised || c.Unrest || c.Summons || c.Retirable || c.RetiresPeers() || c.StartsPeers() {
		t.Errorf("consultant row: %+v", c)
	}
	if g := GuardSummoner(ConsultantRole); !g.Refused {
		t.Error("a consultant may summon")
	}
}

// The consultant gateway: verified ordinary mail between a placed
// consultant and a placed personal agent of the same session or the same
// nonempty Hub key, and nothing else; checked before every generic allow.
func TestConsultGateway(t *testing.T) {
	const key HubKey = "unix:///s|/hub"
	cons := Endpoint{Handle: "codex-10", Role: ConsultantRole, Server: "s", SessionID: "hub-1", Hub: key}
	cons2 := Endpoint{Handle: "agy-11", Role: ConsultantRole, Server: "s", SessionID: "hub-1", Hub: key}
	pers := Endpoint{Handle: "pi-01", Role: PersonalRole, Server: "s", SessionID: "hub-1", Hub: key}
	persOther := Endpoint{Handle: "pi-02", Role: PersonalRole, Server: "s", SessionID: "hub-2", Hub: key}
	send, reply := Operation{Kind: OpSend}, Operation{Kind: OpReply}
	for name, c := range map[string]struct {
		from, to Endpoint
		op       Operation
	}{
		"consultant to opener":          {cons, pers, send},
		"personal asks":                 {pers, cons, send},
		"reply":                         {cons, pers, reply},
		"second personal, same Hub key": {persOther, cons, send},
		"reply to second personal":      {cons, persOther, reply},
	} {
		if d := CanExchange(c.from, c.to, c.op, nil); !d.Allow || d.Reason != ReasonPersonalConsult {
			t.Errorf("%s: %+v", name, d)
		}
	}
	worker := Endpoint{Handle: "claude-05", Role: "implementer", Server: "s", SessionID: "hub-1"}
	lead := Endpoint{Handle: "agy-06", Role: "implementer", Server: "s", SessionID: "epic", Lead: true}
	otherHub := Endpoint{Handle: "pi-07", Role: PersonalRole, Server: "s", SessionID: "hub-9", Hub: "unix:///s|/elsewhere"}
	outside := Endpoint{Handle: "user"}
	keyless := cons
	keyless.Hub, keyless.SessionID = "", "hub-3"
	keylessP := Endpoint{Handle: "pi-08", Role: PersonalRole, Server: "s", SessionID: "hub-4"}
	closed := Endpoint{Handle: cons.Handle, Role: ConsultantRole} // unplaced: departed or closed
	for name, c := range map[string]struct {
		from, to Endpoint
		op       Operation
	}{
		"consultant to consultant":   {cons, cons2, send},
		"consultant to worker":       {cons, worker, send},
		"worker to consultant":       {worker, cons, send},
		"consultant to lead":         {cons, lead, send},
		"lead to consultant":         {lead, cons, Operation{Kind: OpSend, System: true}},
		"other Hub's personal":       {otherHub, cons, send},
		"self":                       {cons, cons, send},
		"outside sender":             {outside, cons, send},
		"system":                     {pers, cons, Operation{Kind: OpSend, System: true}},
		"notify":                     {cons, cons, Operation{Kind: OpNotify, System: true}},
		"system reply":               {pers, cons, Operation{Kind: OpReply, System: true}},
		"relay":                      {cons, cons, Operation{Kind: OpOperatorRelay, System: true, Hub: key}},
		"unverified":                 {pers, cons, Operation{Kind: OpSend, Unverified: true}},
		"two empty keys":             {keyless, keylessP, send},
		"new send to a closed one":   {pers, closed, send},
		"new send from a closed one": {closed, pers, send},
	} {
		if d := CanExchange(c.from, c.to, c.op, nil); d.Allow {
			t.Errorf("%s: allowed (%s)", name, d.Reason)
		}
	}
	// Mail a consultant sent before it closed stays drainable: the sender
	// is judged as it was at sending, the reader as it is now.
	addressed := pers
	if d := CanExchange(cons, pers, Operation{Kind: OpSend, Addressed: &addressed}, nil); !d.Allow {
		t.Errorf("pre-close mail is not drainable: %+v", d)
	}
}
