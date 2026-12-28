package core

import (
	"fmt"
	"slices"
	"strings"
	"testing"
)

// The fixed placements and Hubs the exhaustive domain is built from.
const (
	srv1 = "unix:///rex-1.sock"
	srv2 = "unix:///rex-2.sock"

	sessA = "session:a"
	sessB = "session:b"

	hub1 = HubKey("unix:///rex-1.sock|/hub-1")
	hub2 = HubKey("unix:///rex-1.sock|/hub-2")
)

// linkSets are the link sets the exhaustive domain decides under.
var linkSets = [][]Link{
	nil,
	// Single Hub-keyed link: hub1 <-> (srv1, sessA).
	{{Hub: hub1, Epic: SessionKey{Server: srv1, SessionID: sessA}}},
	// Single session-keyed link: personal@(srv1, sessB) <-> epic@(srv1, sessA).
	{{Personal: SessionKey{Server: srv1, SessionID: sessB}, Epic: SessionKey{Server: srv1, SessionID: sessA}}},
	// Multiple links mixing Hub-keyed, session-keyed, and cross-server Epics.
	{
		{Hub: hub1, Epic: SessionKey{Server: srv1, SessionID: sessA}},
		{Personal: SessionKey{Server: srv1, SessionID: sessA}, Epic: SessionKey{Server: srv1, SessionID: sessB}},
		{Hub: hub2, Epic: SessionKey{Server: srv2, SessionID: sessA}},
	},
	// Degenerate link whose Personal session is unplaced and Hub is empty: must never match.
	{{Personal: SessionKey{}, Epic: SessionKey{Server: srv1, SessionID: sessA}}},
}

// TestCanExchangeExhaustive exhaustively verifies core.CanExchange across a
// finite equivalence-class domain of endpoints, operations, Addressed fences
// (including historical non-fence metadata drift), and link sets using
// independent declarative policy obligations (negative safety invariants and
// positive permission obligations) plus focused precedence tables for boundary
// reason codes.
// The role-coverage gate (gatewayCoverageGaps) then requires that run to
// witness every role class, operation kind, and obligation.
func TestCanExchangeExhaustive(t *testing.T) {
	if gaps := gatewayCoverageGaps(exerciseGateway(t, gatewayRoles, OpKinds())); len(gaps) != 0 {
		t.Errorf("role-coverage gate: %q", gaps)
	}

	// Focused boundary table pinning exact denial/allow reasons where multiple rules overlap.
	t.Run("exact_reason_precedence_table", func(t *testing.T) {
		p1 := Endpoint{Handle: "p1", Role: PersonalRole, Server: srv1, SessionID: sessA, Generation: 1, Hub: hub1}
		p2SameHub := Endpoint{Handle: "p2", Role: PersonalRole, Server: srv1, SessionID: sessB, Generation: 1, Hub: hub1}
		p2OtherHub := Endpoint{Handle: "p2", Role: PersonalRole, Server: srv1, SessionID: sessB, Generation: 1, Hub: hub2}
		pUnplaced := Endpoint{Handle: "p2", Role: PersonalRole, Generation: 1, Hub: hub1}
		c1 := Endpoint{Handle: "c1", Role: ConsultantRole, Server: srv1, SessionID: sessA, Generation: 1, Hub: hub1}
		c2SameHub := Endpoint{Handle: "c2", Role: ConsultantRole, Server: srv1, SessionID: sessB, Generation: 1, Hub: hub1}
		cUnplaced := Endpoint{Handle: "c2", Role: ConsultantRole, Generation: 1, Hub: hub1}
		leadA := Endpoint{Handle: "o1", Role: "implementer", Server: srv1, SessionID: sessA, Generation: 1, Lead: true}
		workerA := Endpoint{Handle: "w1", Role: "implementer", Server: srv1, SessionID: sessA, Generation: 1}

		priorGen := p1
		priorGen.Generation = 0
		priorGenC1 := c1
		priorGenC1.Generation = 0
		driftedLeadAddr := Endpoint{Handle: "o1", Role: "reviewer", Server: srv1, SessionID: sessA, Generation: 1, Lead: false}
		driftedPeerAddr := Endpoint{Handle: "p2", Role: "", Server: srv1, SessionID: sessB, Generation: 1, Hub: ""}
		driftedConsultAddr := Endpoint{Handle: "c2", Role: "", Server: srv1, SessionID: sessB, Generation: 1, Hub: ""}
		driftedFromConsultAddr := Endpoint{Handle: "o1", Role: ConsultantRole, Server: srv1, SessionID: sessA, Generation: 1, Hub: hub1}

		hubLink := []Link{{Hub: hub1, Epic: leadA.Session()}}

		for _, tc := range []struct {
			name   string
			from   Endpoint
			to     Endpoint
			op     Operation
			links  []Link
			allow  bool
			reason string
		}{
			{
				name:   "fenced beats unverified and notify and self",
				from:   p1,
				to:     p1,
				op:     Operation{Kind: OpNotify, System: true, Unverified: true, Addressed: &priorGen},
				links:  hubLink,
				allow:  false,
				reason: ReasonFenced,
			},
			{
				name:   "operator relay reaches the lead of the linked Epic",
				from:   leadA,
				to:     leadA,
				op:     Operation{Kind: OpOperatorRelay, ControlRequestID: "hub:1", System: true, Hub: hub1},
				links:  hubLink,
				allow:  true,
				reason: ReasonOperatorRelay,
			},
			{
				name:   "operator relay refuses a member that does not lead",
				from:   workerA,
				to:     workerA,
				op:     Operation{Kind: OpOperatorRelay, ControlRequestID: "hub:1", System: true, Hub: hub1},
				links:  hubLink,
				allow:  false,
				reason: ReasonRelayNotLinked,
			},
			{
				name:   "operator relay refuses a lead linked to another Hub",
				from:   leadA,
				to:     leadA,
				op:     Operation{Kind: OpOperatorRelay, ControlRequestID: "hub:1", System: true, Hub: hub2},
				links:  hubLink,
				allow:  false,
				reason: ReasonRelayNotLinked,
			},
			{
				name:   "unverified beats personal peer same hub",
				from:   p1,
				to:     p2SameHub,
				op:     Operation{Kind: OpSend, Unverified: true},
				allow:  false,
				reason: ReasonUnverified,
			},
			{
				name:   "personal peer privileged system send denied as personal_only before placement",
				from:   p1,
				to:     pUnplaced,
				op:     Operation{Kind: OpSend, System: true},
				allow:  false,
				reason: ReasonPersonalOnly,
			},
			{
				name:   "personal peer ordinary send to unplaced denied as unplaced",
				from:   p1,
				to:     pUnplaced,
				op:     Operation{Kind: OpSend},
				allow:  false,
				reason: ReasonUnplaced,
			},
			{
				name:   "personal peer across different hubs denied as personal_only",
				from:   p1,
				to:     p2OtherHub,
				op:     Operation{Kind: OpReply},
				allow:  false,
				reason: ReasonPersonalOnly,
			},
			{
				name:   "personal to the lead of a linked Epic denied as personal_only",
				from:   p1,
				to:     leadA,
				op:     Operation{Kind: OpSend},
				links:  hubLink,
				allow:  false,
				reason: ReasonPersonalOnly,
			},
			{
				name:   "linked lead to personal denied as personal_only",
				from:   leadA,
				to:     p1,
				op:     Operation{Kind: OpSend},
				links:  hubLink,
				allow:  false,
				reason: ReasonPersonalOnly,
			},
			{
				name:   "drifted historical role and lead in Addressed still allow a same-Epic send to the lead",
				from:   workerA,
				to:     leadA,
				op:     Operation{Kind: OpSend, Addressed: &driftedLeadAddr},
				allow:  true,
				reason: ReasonSameEpic,
			},
			{
				name:   "drifted historical role/hub in Addressed still allows same-Hub personal peer",
				from:   p1,
				to:     p2SameHub,
				op:     Operation{Kind: OpSend, Addressed: &driftedPeerAddr},
				allow:  true,
				reason: ReasonPersonalPeer,
			},
			{
				name:   "fenced beats unverified and consultant isolation",
				from:   c1,
				to:     c1,
				op:     Operation{Kind: OpSend, Unverified: true, Addressed: &priorGenC1},
				allow:  false,
				reason: ReasonFenced,
			},
			{
				name:   "unverified beats same-hub personal consult",
				from:   p1,
				to:     c2SameHub,
				op:     Operation{Kind: OpSend, Unverified: true},
				allow:  false,
				reason: ReasonUnverified,
			},
			{
				name:   "unverified beats consultant-to-consultant isolation",
				from:   c1,
				to:     c2SameHub,
				op:     Operation{Kind: OpSend, Unverified: true},
				allow:  false,
				reason: ReasonUnverified,
			},
			{
				name:   "consultant beats operator relay and self",
				from:   c1,
				to:     c1,
				op:     Operation{Kind: OpOperatorRelay, System: true, Hub: hub1},
				links:  hubLink,
				allow:  false,
				reason: ReasonConsultIsolated,
			},
			{
				name:   "consultant privileged system send denied as isolated before placement",
				from:   p1,
				to:     cUnplaced,
				op:     Operation{Kind: OpSend, System: true},
				allow:  false,
				reason: ReasonConsultIsolated,
			},
			{
				name:   "consultant ordinary send to unplaced personal denied as unplaced",
				from:   c1,
				to:     pUnplaced,
				op:     Operation{Kind: OpSend},
				allow:  false,
				reason: ReasonUnplaced,
			},
			{
				name:   "personal ordinary send to unplaced consultant denied as unplaced",
				from:   p1,
				to:     cUnplaced,
				op:     Operation{Kind: OpSend},
				allow:  false,
				reason: ReasonUnplaced,
			},
			{
				name:   "consultant same-hub personal reply allowed across sessions",
				from:   c1,
				to:     p2SameHub,
				op:     Operation{Kind: OpReply},
				allow:  true,
				reason: ReasonPersonalConsult,
			},
			{
				name:   "consultant different-hub personal send denied as isolated",
				from:   c1,
				to:     p2OtherHub,
				op:     Operation{Kind: OpSend},
				allow:  false,
				reason: ReasonConsultIsolated,
			},
			{
				name:   "drifted historical role/hub in Addressed still allows same-Hub personal consult",
				from:   p1,
				to:     c2SameHub,
				op:     Operation{Kind: OpSend, Addressed: &driftedConsultAddr},
				allow:  true,
				reason: ReasonPersonalConsult,
			},
			{
				name:   "drifted historical consultant role in Addressed still allows live same-Epic peer",
				from:   workerA,
				to:     leadA,
				op:     Operation{Kind: OpSend, Addressed: &driftedFromConsultAddr},
				allow:  true,
				reason: ReasonSameEpic,
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				got := CanExchange(tc.from, tc.to, tc.op, tc.links)
				if got.Allow != tc.allow || got.Reason != tc.reason {
					t.Fatalf("CanExchange = %+v, want allow=%v reason=%s", got, tc.allow, tc.reason)
				}
			})
		}
	})

	// Auxiliary irrelevance invariants: sender.Lead, ControlRequestID, and op.Hub
	// outside OpOperatorRelay must never change any gateway decision, and OffProject
	// only takes a project's ring from a recipient that would have had it.
	t.Run("auxiliary_invariance", func(t *testing.T) {
		probeSenders := []Endpoint{
			{Handle: "h1", Role: "", Server: srv1, SessionID: sessA},
			{Handle: "h1", Role: "implementer", Server: srv1, SessionID: sessA},
			{Handle: "h1", Role: "implementer", Server: srv1, SessionID: sessA},
			{Handle: "h1", Role: PersonalRole, Server: srv1, SessionID: sessA, Hub: hub1},
			{Handle: "h1", Role: ConsultantRole, Server: srv1, SessionID: sessA, Hub: hub1},
		}
		probeRecipients := []Endpoint{
			{Handle: "h1", Role: PersonalRole, Server: srv1, SessionID: sessA, Hub: hub1},
			{Handle: "h1", Role: "implementer", Server: srv1, SessionID: sessA, Lead: true},
			{Handle: "h1", Role: ConsultantRole, Server: srv1, SessionID: sessA, Hub: hub1},
			{Handle: "h2", Role: "implementer", Server: srv1, SessionID: sessA},
			{Handle: "h2", Role: "implementer", Server: srv1, SessionID: sessA, Lead: true},
			{Handle: "h2", Role: "implementer", Server: srv1, SessionID: sessA},
			{Handle: "h2", Role: PersonalRole, Server: srv1, SessionID: sessB, Hub: hub1},
			{Handle: "h2", Role: PersonalRole, Server: srv1, SessionID: sessB, Hub: hub2},
			{Handle: "h2", Role: "reviewer", Server: srv1, SessionID: sessB},
			{Handle: "h2", Role: ConsultantRole, Server: srv1, SessionID: sessB, Hub: hub1},
			{Handle: "h2", Role: ConsultantRole, Server: srv1, SessionID: sessB, Hub: hub2},
		}
		for _, links := range linkSets {
			for _, s := range probeSenders {
				sLead := s
				sLead.Lead = true
				for _, r := range probeRecipients {
					for _, kind := range OpKinds() {
						for _, sys := range []bool{false, true} {
							for _, unv := range []bool{false, true} {
								base := Operation{Kind: kind, System: sys, Unverified: unv}
								if kind == OpOperatorRelay {
									base.Hub = hub1
								}
								dNoLead := CanExchange(s, r, base, links)
								if dWithLead := CanExchange(sLead, r, base, links); dNoLead != dWithLead {
									t.Fatalf("sender.Lead affected CanExchange: s=%+v r=%+v op=%+v noLead=%+v withLead=%+v", s, r, base, dNoLead, dWithLead)
								}
								opWithReq := base
								opWithReq.ControlRequestID = "req-1"
								if got := CanExchange(s, r, opWithReq, links); got != dNoLead {
									t.Fatalf("ControlRequestID leaked into %s: got=%+v want=%+v", kind, got, dNoLead)
								}
								sOff, rOff, want := s, r, dNoLead
								sOff.OffProject, rOff.OffProject = true, true
								if want.Reason == ReasonNotify {
									want = Decision{Reason: ReasonOffProject}
								}
								if got := CanExchange(sOff, r, base, links); got != dNoLead {
									t.Fatalf("a sender that does not hold its project changed %s: got=%+v want=%+v", kind, got, dNoLead)
								}
								if got := CanExchange(s, rOff, base, links); got != want {
									t.Fatalf("%s to a recipient that does not hold its project: s=%+v r=%+v got=%+v want=%+v", kind, s, r, got, want)
								}
								if kind != OpOperatorRelay {
									opWithHub := base
									opWithHub.Hub = hub1
									if got := CanExchange(s, r, opWithHub, links); got != dNoLead {
										t.Fatalf("op.Hub leaked into %s: got=%+v want=%+v", kind, got, dNoLead)
									}
								}
							}
						}
					}
				}
			}
		}
	})

}

// exerciseGateway checks CanExchange's obligations over the domain built from
// roles and opKinds, and returns what it witnessed. drop names obligations
// whose checks are left out, as if their expect call were deleted: the gate's
// own test uses it to show a removed check fails the gate.
func exerciseGateway(t testing.TB, roles []string, opKinds []OpKind, drop ...string) *gatewayWitnesses {
	t.Helper()
	type placement struct {
		server  string
		session string
	}
	placements := []placement{
		{"", ""},      // completely unplaced
		{srv1, ""},    // server only (still unplaced)
		{"", sessA},   // session only (still unplaced)
		{srv1, sessA}, // placed on srv1 / sessA
		{srv1, sessB}, // placed on srv1 / sessB
		{srv2, sessA}, // placed on srv2 / sessA (same session id, different server)
	}

	hubs := []HubKey{"", hub1, hub2}

	// Build finite representative sender and recipient universes.
	// CanExchange inspects sender.Handle only via equality with recipient.Handle,
	// so fixing sender.Handle="h1" and varying recipient.Handle over {"h1","h2"}
	// covers both self and distinct-handle equivalence classes without loss.
	var senders []Endpoint
	for _, role := range roles {
		for _, p := range placements {
			for _, h := range hubs {
				if role != PersonalRole && role != ConsultantRole && h == hub2 {
					continue
				}
				senders = append(senders, Endpoint{
					Handle:     "h1",
					Role:       role,
					Server:     p.server,
					SessionID:  p.session,
					Generation: 1,
					Hub:        h,
				})
			}
		}
	}

	var recipients []Endpoint
	for _, handle := range []Handle{"h1", "h2"} {
		for _, role := range roles {
			for _, p := range placements {
				for _, lead := range []bool{false, true} {
					for _, h := range hubs {
						if role != PersonalRole && role != ConsultantRole && h == hub2 {
							continue
						}
						recipients = append(recipients, Endpoint{
							Handle:     handle,
							Role:       role,
							Server:     p.server,
							SessionID:  p.session,
							Generation: 1,
							Lead:       lead,
							Hub:        h,
						})
					}
				}
			}
		}
	}

	type baseOpSpec struct {
		kind             OpKind
		controlRequestID string
		system           bool
		hub              HubKey
		unverified       bool
	}
	var baseOps []baseOpSpec
	for _, kind := range opKinds {
		reqIDs := []string{"", "req-1"}
		opHubs := []HubKey{""}
		if kind == OpOperatorRelay {
			opHubs = []HubKey{"", hub1, hub2}
		}
		for _, reqID := range reqIDs {
			for _, sys := range []bool{false, true} {
				for _, oh := range opHubs {
					for _, unv := range []bool{false, true} {
						baseOps = append(baseOps, baseOpSpec{
							kind:             kind,
							controlRequestID: reqID,
							system:           sys,
							hub:              oh,
							unverified:       unv,
						})
					}
				}
			}
		}
	}

	// Build Addressed snapshots whose placement fence matches recipient while
	// non-fence historical metadata (Handle, Role, Lead, Hub) differs, reflecting
	// real provenance records stored before an in-place role/lead/Hub change.
	driftedAddressed := func(r Endpoint) Endpoint {
		otherRole := "implementer"
		if r.Role == "implementer" {
			otherRole = "implementer"
		}
		otherHub := hub1
		if r.Hub == hub1 {
			otherHub = hub2
		}
		otherHandle := Handle("stale-handle")
		if r.Handle == otherHandle {
			otherHandle = "other-handle"
		}
		return Endpoint{
			Handle:     otherHandle,
			Role:       otherRole,
			Server:     r.Server,
			SessionID:  r.SessionID,
			Generation: r.Generation,
			Lead:       !r.Lead,
			Hub:        otherHub,
		}
	}

	mismatchAddressed := func(r Endpoint) [3]Endpoint {
		badSrv := r
		if badSrv.Server == srv1 {
			badSrv.Server = srv2
		} else {
			badSrv.Server = srv1
		}
		badSess := r
		if badSess.SessionID == sessA {
			badSess.SessionID = sessB
		} else {
			badSess.SessionID = sessA
		}
		badGen := r
		badGen.Generation = r.Generation + 1
		return [3]Endpoint{badSrv, badSess, badGen}
	}

	hasHubEpicLink := func(links []Link, epic SessionKey, hub HubKey) bool {
		return hub != "" && slices.ContainsFunc(links, func(l Link) bool {
			return l.Epic == epic && l.Hub == hub
		})
	}

	var checked int64
	w := newGatewayWitnesses(drop)

	for _, links := range linkSets {
		for _, s := range senders {
			sPlaced := s.Server != "" && s.SessionID != ""
			for _, r := range recipients {
				rPlaced := r.Server != "" && r.SessionID != ""
				exactAddr := r
				driftedAddr := driftedAddressed(r)
				mismatches := mismatchAddressed(r)

				for _, spec := range baseOps {
					baseOp := Operation{
						Kind:             spec.kind,
						ControlRequestID: spec.controlRequestID,
						System:           spec.system,
						Hub:              spec.hub,
						Unverified:       spec.unverified,
					}
					got := CanExchange(s, r, baseOp, links)
					checked++
					w.decided(s, r, baseOp, got)

					// Obligation 1: Addressed fence dominance and placement-only sensitivity.
					// Any Server, SessionID, or Generation mismatch must deny with ReasonFenced
					// regardless of Unverified, System, OpKind, Self, or Links.
					for _, bad := range mismatches {
						opFenced := baseOp
						b := bad
						opFenced.Addressed = &b
						d := CanExchange(s, r, opFenced, links)
						checked++
						w.expect(t, "fence", d, false, ReasonFenced, s, r, opFenced)
					}
					// Matching (Server, SessionID, Generation) must preserve the live policy
					// decision both when exact and when historical Handle/Role/Lead/Hub drifted.
					for _, okAddr := range []Endpoint{exactAddr, driftedAddr} {
						opMatched := baseOp
						a := okAddr
						opMatched.Addressed = &a
						d := CanExchange(s, r, opMatched, links)
						checked++
						w.expect(t, "addressed_metadata", d, got.Allow, got.Reason, s, r, opMatched)
					}

					// Obligation 2: Unverified fail-closed for Stealth (Personal and
					// Consultant) recipients; Unverified must not alter decisions for
					// non-Stealth recipients.
					if baseOp.Unverified {
						if r.Role == PersonalRole || r.Role == ConsultantRole {
							w.expect(t, "unverified_stealth", got, false, ReasonUnverified, s, r, baseOp)
							continue
						}
						verifiedOp := baseOp
						verifiedOp.Unverified = false
						v := CanExchange(s, r, verifiedOp, links)
						w.expect(t, "unverified_neutral", got, v.Allow, v.Reason, s, r, baseOp)
					}

					// Obligation 3: Consultant isolation and Personal <-> Consultant channel.
					// Checked before OpNotify, OpOperatorRelay, self, and all generic rules:
					// a consultant exchanges only verified, non-system OpSend/OpReply with a
					// placed Personal agent in the same session or same nonempty Hub, never
					// with itself, another consultant, an Epic member, or via links.
					if s.Role == ConsultantRole || r.Role == ConsultantRole {
						otherIsPersonal := (s.Role == ConsultantRole && r.Role == PersonalRole) ||
							(r.Role == ConsultantRole && s.Role == PersonalRole)
						ordinary := (baseOp.Kind == OpSend || baseOp.Kind == OpReply) && !baseOp.System
						sameScope := s.Session() == r.Session() || (s.Hub != "" && s.Hub == r.Hub)
						wantAllow := otherIsPersonal && ordinary && sPlaced && rPlaced && sameScope
						wantReason := ReasonConsultIsolated
						if wantAllow {
							wantReason = ReasonPersonalConsult
						} else if otherIsPersonal && ordinary && (!sPlaced || !rPlaced) {
							wantReason = ReasonUnplaced
						}
						w.expect(t, "consultant", got, wantAllow, wantReason, s, r, baseOp)
						continue
					}

					// Obligation 4: OpOperatorRelay is dedicated to system self-mail to the
					// placed lead of a Hub-linked Epic and never falls through to self or
					// generic rules.
					if baseOp.Kind == OpOperatorRelay {
						wantAllow := baseOp.System && s.Handle == r.Handle && r.Lead &&
							rPlaced && hasHubEpicLink(links, r.Session(), baseOp.Hub)
						wantReason := ReasonRelayNotLinked
						if wantAllow {
							wantReason = ReasonOperatorRelay
						}
						w.expect(t, "operator_relay", got, wantAllow, wantReason, s, r, baseOp)
						continue
					}

					// Obligation 5: System OpNotify to a Personal agent in its own name, and
					// positive self-delivery obligation for all other non-relay self ops
					// (Consultant self-mail was already denied in Obligation 3).
					if s.Handle == r.Handle {
						if baseOp.Kind == OpNotify && baseOp.System && r.Role == PersonalRole {
							wantReason := ReasonUnplaced
							if rPlaced {
								wantReason = ReasonNotify
							}
							w.expect(t, "notify", got, rPlaced, wantReason, s, r, baseOp)
						} else {
							w.expect(t, "self", got, true, ReasonSelf, s, r, baseOp)
						}
						continue
					}

					// Obligation 6: Personal <-> Personal peers (both positive and negative).
					if s.Role == PersonalRole && r.Role == PersonalRole {
						ordinary := (baseOp.Kind == OpSend || baseOp.Kind == OpReply) && !baseOp.System
						sameScope := s.Session() == r.Session() || (s.Hub != "" && s.Hub == r.Hub)
						wantAllow := ordinary && sPlaced && rPlaced && sameScope
						wantReason := ReasonPersonalOnly
						switch {
						case wantAllow:
							wantReason = ReasonPersonalPeer
						case ordinary && (!sPlaced || !rPlaced):
							wantReason = ReasonUnplaced
						}
						w.expect(t, "personal_peer", got, wantAllow, wantReason, s, r, baseOp)
						continue
					}

					// Obligation 7: a Personal agent mails no Epic member, linked or not
					// (Consultant was handled in Obligation 3): what an Epic tells the
					// user goes through the Hub's inbox.
					if s.Role == PersonalRole || r.Role == PersonalRole {
						w.expect(t, "personal_isolation", got, false, ReasonPersonalOnly, s, r, baseOp)
						continue
					}

					// Obligation 8: Non-Personal, non-Consultant recipient must be placed.
					if !rPlaced {
						w.expect(t, "unplaced_recipient", got, false, ReasonUnplaced, s, r, baseOp)
						continue
					}

					// Obligation 9: Outside (unplaced) sender reaches placed members
					// (Personal and Consultant were handled in Obligations 3, 6, and 7).
					if !sPlaced {
						w.expect(t, "outside_sender", got, true, ReasonOutside, s, r, baseOp)
						continue
					}

					// Obligation 10: Cross-Epic isolation for placed non-Personal, non-Consultant peers.
					if s.Session() != r.Session() {
						w.expect(t, "cross_epic", got, false, ReasonCrossEpic, s, r, baseOp)
						continue
					}

					// Obligation 11: Same-Epic ordinary peers positive obligation.
					w.expect(t, "same_epic", got, true, ReasonSameEpic, s, r, baseOp)
				}
			}
		}
	}
	t.Logf("exhaustively verified %d CanExchange evaluations across %d link sets (including drifted Addressed metadata)", checked, len(linkSets))
	return w
}

// gatewayRoles is the role domain TestCanExchangeExhaustive exercises: one
// role of each class (RoleClasses), the unlabelled agent (RoleNone), built-in
// crew roles, and a custom label.
var gatewayRoles = []string{RoleNone, "implementer", "reviewer", "translator", PersonalRole, ConsultantRole}

// builtinMemberRoles are the crew roles the adapter ships; a role of the
// member class outside them (and not RoleNone) is a custom label.
var builtinMemberRoles = []string{"architect", "implementer", "reviewer"}

// gatewayObligation is one of CanExchange's obligations: the rule an expect
// call of TestCanExchangeExhaustive asserts, and whether the domain must
// witness it allowing an exchange, refusing one, or both.
type gatewayObligation struct {
	id            string
	allow, refuse bool
}

// gatewayObligations are written down apart from CanExchange; the coverage
// gate fails when one is not witnessed as it requires.
var gatewayObligations = []gatewayObligation{
	{"fence", false, true},
	{"addressed_metadata", true, true},
	{"unverified_stealth", false, true},
	{"unverified_neutral", true, true},
	{"consultant", true, true},
	{"operator_relay", true, true},
	{"notify", true, true},
	{"self", true, false},
	{"personal_peer", true, true},
	{"personal_isolation", false, true},
	{"unplaced_recipient", false, true},
	{"outside_sender", true, false},
	{"cross_epic", false, true},
	{"same_epic", true, false},
}

// gatewayWitnesses is what one exhaustive run exercised: the decisions each
// obligation's expect call asserted, counted [refused, allowed]; each role
// class and operation kind decided on; and the roles that actually stood as
// sender and as recipient.
type gatewayWitnesses struct {
	obligations         map[string][2]int
	classes             map[RoleClass][2]int
	ops                 map[OpKind]int
	senders, recipients map[string]bool
	drop                []string
}

func newGatewayWitnesses(drop []string) *gatewayWitnesses {
	return &gatewayWitnesses{obligations: map[string][2]int{}, classes: map[RoleClass][2]int{}, ops: map[OpKind]int{},
		senders: map[string]bool{}, recipients: map[string]bool{}, drop: drop}
}

// expect is an obligation's assertion and its witness in one call: it fails
// t unless d allows or refuses as wanted, for reason, and counts d as the
// obligation's witness only then. Leaving the call out leaves out both; drop
// (exerciseGateway) leaves it out for the gate's own test.
func (w *gatewayWitnesses) expect(t testing.TB, obligation string, d Decision, allow bool, reason string, s, r Endpoint, op Operation) {
	if len(w.drop) > 0 && slices.Contains(w.drop, obligation) {
		return
	}
	if d.Allow != allow || d.Reason != reason {
		t.Fatalf("obligation %s violated: got=%+v want allow=%v reason=%s for s=%+v r=%+v op=%+v", obligation, d, allow, reason, s, r, op)
	}
	c := w.obligations[obligation]
	c[b2i(d.Allow)]++
	w.obligations[obligation] = c
}

// decided records a base decision: the classes and roles of both ends, and
// the operation kind.
func (w *gatewayWitnesses) decided(s, r Endpoint, op Operation, d Decision) {
	for _, class := range []RoleClass{ClassOf(s.Role), ClassOf(r.Role)} {
		c := w.classes[class]
		c[b2i(d.Allow)]++
		w.classes[class] = c
	}
	w.senders[s.Role], w.recipients[r.Role] = true, true
	w.ops[op.Kind]++
}

func b2i(b bool) int {
	if b {
		return 1
	}
	return 0
}

// isCustom reports whether role is a custom label: a member's role that is
// neither RoleNone nor a built-in crew role.
func isCustom(role string) bool {
	return role != RoleNone && ClassOf(role) == ClassMember && !slices.Contains(builtinMemberRoles, role)
}

// gatewayCoverageGaps is the role-coverage gate: what the exercised domain
// fails to witness. Every role class (RoleClasses) must be seen allowed and
// refused, every operation kind (OpKinds) exercised, every obligation of
// gatewayObligations asserted and witnessed both ways it applies (and no
// undeclared one asserted), and an unlabelled agent and a custom-labelled
// one must each have stood as sender and as recipient. It compares the domain
// to these independent lists, never to decisions derived from CanExchange.
func gatewayCoverageGaps(w *gatewayWitnesses) []string {
	var gaps []string
	for _, c := range RoleClasses() {
		if n := w.classes[c]; n[0] == 0 || n[1] == 0 {
			gaps = append(gaps, fmt.Sprintf("role class %s: %d refused, %d allowed exchanges witnessed", c, n[0], n[1]))
		}
	}
	for _, k := range OpKinds() {
		if w.ops[k] == 0 {
			gaps = append(gaps, fmt.Sprintf("operation kind %s: never exercised", k))
		}
	}
	for _, o := range gatewayObligations {
		n := w.obligations[o.id]
		if o.refuse && n[0] == 0 {
			gaps = append(gaps, fmt.Sprintf("obligation %s: no refusal witnessed", o.id))
		}
		if o.allow && n[1] == 0 {
			gaps = append(gaps, fmt.Sprintf("obligation %s: no allowed exchange witnessed", o.id))
		}
	}
	for id := range w.obligations {
		if !slices.ContainsFunc(gatewayObligations, func(o gatewayObligation) bool { return o.id == id }) {
			gaps = append(gaps, fmt.Sprintf("obligation %s: asserted but not declared", id))
		}
	}
	for side, roles := range map[string]map[string]bool{"sender": w.senders, "recipient": w.recipients} {
		if !roles[RoleNone] {
			gaps = append(gaps, "no unlabelled (RoleNone) "+side)
		}
		custom := false
		for r := range roles {
			custom = custom || isCustom(r)
		}
		if !custom {
			gaps = append(gaps, "no custom-role "+side)
		}
	}
	slices.Sort(gaps)
	return gaps
}

// declaredOpKinds are the OpKind constants the package declares.
func declaredOpKinds(t testing.TB, extra ...string) []OpKind {
	t.Helper()
	var out []OpKind
	for _, v := range declaredConsts(t, "OpKind", extra...) {
		out = append(out, OpKind(v))
	}
	return out
}

// opKindDrift is what OpKinds and the OpKind constants file declares disagree
// on.
func opKindDrift(declared, listed []OpKind) []string {
	var gaps []string
	for _, k := range declared {
		if !slices.Contains(listed, k) {
			gaps = append(gaps, fmt.Sprintf("operation kind %s: declared but not in OpKinds", k))
		}
	}
	for _, k := range listed {
		if !slices.Contains(declared, k) {
			gaps = append(gaps, fmt.Sprintf("operation kind %s: in OpKinds but not declared", k))
		}
	}
	return gaps
}

// OpKinds lists exactly the OpKind constants the package declares, read
// from its source apart from the list, so an operation kind cannot leave the
// exhaustive domain unseen; the check itself fails on a declared kind the
// list omits.
func TestOpKindsListsEveryDeclaredKind(t *testing.T) {
	declared := declaredOpKinds(t)
	if len(declared) == 0 {
		t.Fatal("the package declares no OpKind")
	}
	if gaps := opKindDrift(declared, OpKinds()); len(gaps) != 0 {
		t.Errorf("%q", gaps)
	}
	for _, decl := range []string{
		`const OpForward OpKind = "forward"`,
		`const OpForward = OpKind("forward")`,
		`const OpForward OpKind = "for" + "ward"`,
		`const (OpForward OpKind = "forward"; opQuiet = OpForward)`,
	} {
		extra := declaredOpKinds(t, "package core\n\n"+decl+"\n")
		if gaps := opKindDrift(extra, OpKinds()); !slices.Contains(gaps, "operation kind forward: declared but not in OpKinds") {
			t.Errorf("%s: a declared kind missing from OpKinds passed: %q", decl, gaps)
		}
	}
}

// The coverage gate passes on the full domain, and fails when the domain
// loses a class's witnesses (the consultant role, as OWL-31 shipped it) or
// its custom-role endpoints, when an operation kind goes unexercised, and
// when any obligation's expect call is left out (its assertion and its
// witness go together).
func TestGatewayCoverageGateFailsOnLostWitnesses(t *testing.T) {
	if testing.Short() {
		t.Skip("goes through the whole domain three times; TestCanExchangeExhaustive does once")
	}
	has := func(gaps []string, want string) bool {
		return slices.ContainsFunc(gaps, func(g string) bool { return strings.Contains(g, want) })
	}
	full := exerciseGateway(t, gatewayRoles, OpKinds())
	if gaps := gatewayCoverageGaps(full); len(gaps) != 0 {
		t.Fatalf("the full domain fails the gate: %q", gaps)
	}
	// The endpoint domain without the consultant role and the custom one.
	narrow := slices.DeleteFunc(slices.Clone(gatewayRoles), func(r string) bool { return r == ConsultantRole || isCustom(r) })
	gaps := gatewayCoverageGaps(exerciseGateway(t, narrow, OpKinds()))
	for _, want := range []string{"role class consultant", "obligation consultant", "no custom-role sender", "no custom-role recipient"} {
		if !has(gaps, want) {
			t.Errorf("%s: missing from the narrowed domain's gaps %q", want, gaps)
		}
	}
	// One operation kind left out of the domain, and every obligation's
	// check left out, in one run: each is reported.
	ops := slices.DeleteFunc(OpKinds(), func(k OpKind) bool { return k == OpReply })
	var ids []string
	for _, o := range gatewayObligations {
		ids = append(ids, o.id)
	}
	gaps = gatewayCoverageGaps(exerciseGateway(t, gatewayRoles, ops, ids...))
	if !has(gaps, "operation kind reply") {
		t.Errorf("an operation kind left out of the domain passed the gate: %q", gaps)
	}
	for _, id := range ids {
		if !has(gaps, "obligation "+id+":") {
			t.Errorf("obligation %s's check was left out and passed the gate: %q", id, gaps)
		}
	}
	if slices.ContainsFunc(gaps, func(g string) bool { return !strings.HasPrefix(g, "obligation ") && !strings.Contains(g, "reply") }) {
		t.Errorf("leaving out reply and the checks reported more: %q", gaps)
	}
}
