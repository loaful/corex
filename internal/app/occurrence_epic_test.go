package app

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/fault"
	"github.com/loaful/corex/internal/store"
)

// twoEpicsOfAHub is humanQueueWorld with a second Epic of the same Hub, owned
// by the same pane agent. The second sorts after the first, so a lookup that
// takes the first holder of an id never reaches it.
func twoEpicsOfAHub(t *testing.T) (e Env, first, second, hub string) {
	t.Helper()
	e, first, hub = humanQueueWorld(t)
	second = first + "-z"
	lc, ok, err := e.Store.EpicLifecycle(first)
	if err != nil || !ok {
		t.Fatalf("the lifecycle of %s: %v %v", first, ok, err)
	}
	lc.SessionID = second
	if err := e.Store.PutEpicLifecycle(lc); err != nil {
		t.Fatal(err)
	}
	links, err := e.linksToEpic(first)
	if err != nil || len(links) != 1 {
		t.Fatalf("the links of %s: %+v %v", first, links, err)
	}
	links[0].Epic.SessionID = second
	if err := e.Store.PutLink(links[0]); err != nil {
		t.Fatal(err)
	}
	return e, first, second, hub
}

func epicStateOf(t *testing.T, e Env, session string) *store.EpicState {
	t.Helper()
	st, ok, err := e.Store.EpicStateOf(session)
	if err != nil || !ok {
		t.Fatalf("the state of %s: %v %v", session, ok, err)
	}
	return &st
}

// What is done to an occurrence is done to the Epic it is of, whatever became
// of another Epic of the Hub that has an occurrence of the same id: every
// Epic's first hand-back is hand_back:1, and a closed Epic keeps its Hub. The
// Epic named is the one acted on and the other's record is not touched, in
// either order of the two; the id alone is refused with both.
func TestAnOccurrenceIsActedOnInTheEpicItIsOf(t *testing.T) {
	ctx := context.Background()
	closeIt := func(t *testing.T, e Env, session string) {
		res, err := e.CloseEpicFor(ctx, Operator{}, CloseRequest{Session: session, Force: true, Asked: "close the test Epic"})
		if err != nil || res.LifecycleState != store.EpicClosed {
			t.Fatalf("close %s: %+v %v", session, res, err)
		}
	}
	// What became of the other Epic before the act.
	others := map[string]func(t *testing.T, e Env, session string){
		"open": func(*testing.T, Env, string) {},
		"resolved": func(t *testing.T, e Env, session string) {
			if _, err := e.resolveInterventions(ctx, session, e.Now().UTC(), func(store.Intervention) string { return resolveDisposed }); err != nil {
				t.Fatal(err)
			}
		},
		"closed": closeIt,
		// Opened in another Hub and only linked to this one: its close takes
		// the link away.
		"closed and linked": func(t *testing.T, e Env, session string) {
			lc, _, err := e.Store.EpicLifecycle(session)
			if err != nil {
				t.Fatal(err)
			}
			lc.Hub = core.NewHubKey(fakeServer, physical(t, t.TempDir()))
			if err := e.Store.PutEpicLifecycle(lc); err != nil {
				t.Fatal(err)
			}
			closeIt(t, e, session)
			if links, err := e.linksToEpic(session); err != nil || len(links) != 0 {
				t.Fatalf("the links of the closed %s: %+v %v", session, links, err)
			}
		},
	}
	// The kind of an act's occurrence, what leads up to the act in the Epic
	// it is of, and the act: it returns the Epic acted on.
	deliver := func(e Env, hub, session, id, state, sel string) (string, error) {
		r, err := e.ReportDelivery(ctx, noEnv, DeliveryRequest{Hub: hub, Session: session, Occurrence: id, State: state, Selection: sel})
		if err == nil && r.State != state {
			return r.Session, errors.New("the delivery is " + r.State)
		}
		return r.Session, err
	}
	begun := func(t *testing.T, e Env, hub, session, id, sel string) {
		if _, err := deliver(e, hub, session, id, store.SlotBegun, sel); err != nil {
			t.Fatalf("the begin before the act: %v", err)
		}
	}
	acts := map[string]struct {
		kind   string
		before func(t *testing.T, e Env, hub, session, id, sel string)
		act    func(t *testing.T, e Env, hub, session, id, sel string) (string, error)
	}{
		"claim": {kind: store.InterventionStandstill, act: func(t *testing.T, e Env, hub, session, id, _ string) (string, error) {
			block := recordOf(t, e, "claude-09").BlockID
			r, err := asPane(e, block).ClaimIntervention(ctx, paneEnv(block), InterventionClaimRequest{Hub: hub, Session: session, Occurrence: id})
			return r.Session, err
		}},
		"escalate": {kind: store.InterventionStandstill, act: func(_ *testing.T, e Env, hub, session, id, _ string) (string, error) {
			r, err := e.EscalateIntervention(ctx, noEnv, InterventionEscalateRequest{Hub: hub, Session: session, Occurrence: id, Summary: "the user's call"})
			return r.Session, err
		}},
		"begun": {kind: store.InterventionHandBack, act: func(_ *testing.T, e Env, hub, session, id, sel string) (string, error) {
			return deliver(e, hub, session, id, store.SlotBegun, sel)
		}},
		"accepted": {kind: store.InterventionHandBack, before: begun, act: func(_ *testing.T, e Env, hub, session, id, _ string) (string, error) {
			return deliver(e, hub, session, id, store.SlotAccepted, "")
		}},
		"uncertain": {kind: store.InterventionHandBack, before: begun, act: func(_ *testing.T, e Env, hub, session, id, _ string) (string, error) {
			return deliver(e, hub, session, id, store.SlotUncertain, "")
		}},
	}
	for became, other := range others {
		for name, a := range acts {
			for _, later := range []bool{true, false} {
				// Only the world's own Epic has a session to close.
				if strings.HasPrefix(became, "closed") && !later {
					continue
				}
				order := map[bool]string{true: "the later Epic", false: "the earlier Epic"}[later]
				t.Run(name+" in "+order+", the other "+became, func(t *testing.T) {
					e, theOther, mine, hub := twoEpicsOfAHub(t)
					if !later {
						theOther, mine = mine, theOther
					}
					at := e.Now().UTC()
					var id string
					for _, s := range []string{theOther, mine} {
						var err error
						if id, _, err = e.openIntervention(ctx, InterventionRequest{Session: s, Kind: a.kind, Occurrence: "1", At: at}); err != nil {
							t.Fatal(err)
						}
					}
					other(t, e, theOther)
					sel := ""
					if d := epicStateOf(t, e, mine).Intervention(id).Delivery; d != nil {
						sel = d.Selection
					}
					if a.before != nil {
						a.before(t, e, hub, mine, id, sel)
					}
					was, mineWas := epicStateOf(t, e, theOther), epicStateOf(t, e, mine)

					var f *fault.Error
					if _, err := a.act(t, e, hub, "", id, sel); !errors.As(err, &f) || f.Code != fault.Conflict || reasonOf(err) != "several_epics" {
						t.Fatalf("the id alone: %v, want several_epics", err)
					}
					got, _ := f.Details["candidates"].([]string)
					if want := slices.Sorted(slices.Values([]string{theOther, mine})); !slices.Equal(got, want) {
						t.Fatalf("the Epics that hold the id: %v, want %v", got, want)
					}
					if now := epicStateOf(t, e, mine); now.StateSeq != mineWas.StateSeq {
						t.Fatalf("a refused id changed %s: revision %d, was %d", mine, now.StateSeq, mineWas.StateSeq)
					}

					session, err := a.act(t, e, hub, mine, id, sel)
					if err != nil || session != mine {
						t.Fatalf("the Epic named: acted on %q, %v; want %s", session, err, mine)
					}
					if now := epicStateOf(t, e, mine); now.StateSeq == mineWas.StateSeq {
						t.Fatalf("%s is unchanged by what was done to its occurrence", mine)
					}
					if now := epicStateOf(t, e, theOther); now.StateSeq != was.StateSeq {
						t.Fatalf("%s was changed by what was done to %s's occurrence", theOther, mine)
					}
				})
			}
		}
	}
}

// The Epic named is never traded for another that has the id: one without the
// occurrence has none to act on, one that resolved it is already_resolved
// while the other's is open, and one of another Hub, or no Epic at all, is
// not the Hub's to act on. An id one Epic alone holds needs no Epic named.
func TestTheEpicNamedIsTheOnlyOneLookedAt(t *testing.T) {
	ctx := context.Background()
	e, first, second, hub := twoEpicsOfAHub(t)
	elsewhere := first + "-elsewhere"
	if err := e.Store.PutEpicLifecycle(store.EpicLifecycle{SessionID: elsewhere, Server: fakeServer, Hub: core.NewHubKey(fakeServer, t.TempDir()), State: store.EpicOpened}); err != nil {
		t.Fatal(err)
	}
	open := func(session, occurrence string) string {
		t.Helper()
		id, _, err := e.openIntervention(ctx, InterventionRequest{Session: session, Kind: store.InterventionStandstill, Occurrence: occurrence, At: e.Now().UTC()})
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	escalate := func(session, id string) (InterventionEscalateResult, error) {
		return e.EscalateIntervention(ctx, noEnv, InterventionEscalateRequest{Hub: hub, Session: session, Occurrence: id, Summary: "the user's call"})
	}
	id := open(second, "1")
	open(elsewhere, "1")
	if _, err := escalate(first, id); codeOf(err) != fault.NotFound || reasonOf(err) != "no_intervention" {
		t.Errorf("an Epic without the occurrence: %v, want no_intervention", err)
	}
	for _, s := range []string{elsewhere, first + "-none"} {
		if _, err := escalate(s, id); codeOf(err) != fault.PermissionDenied || reasonOf(err) != core.ReasonNotLinked {
			t.Errorf("%s, no Epic of the Hub: %v, want %s", s, err, core.ReasonNotLinked)
		}
	}
	// The Epic of another Hub that holds the id too does not make it ambiguous.
	if r, err := escalate("", id); err != nil || r.Session != second {
		t.Errorf("an id one Epic of the Hub holds: acted on %q, %v; want %s", r.Session, err, second)
	}
	open(first, "1")
	if _, err := e.resolveInterventions(ctx, first, e.Now().UTC(), func(store.Intervention) string { return resolveDisposed }); err != nil {
		t.Fatal(err)
	}
	if _, err := escalate(first, id); codeOf(err) != fault.Conflict || reasonOf(err) != "already_resolved" {
		t.Errorf("the Epic that resolved it: %v, want already_resolved", err)
	}
}
