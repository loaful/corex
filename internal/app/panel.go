package app

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"time"

	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/store"
)

// `corex stream panel` is the user's panel on a Rex session: the
// events stream of the session (Stream) with the session's panel added, its
// label, crew, what waits on each agent, its stored view, and, in a personal
// agent's session, the Epics linked to it. It reads as events does: no lock,
// no mail moved, no receipt, nothing written. It is the
// Operator's (ResolveOperator, before it resolves a scope or asks Rex
// anything): the user runs it in a floating pane with no agent in it.

// PanelProjection is the panel of a session: the snapshot's panel field, and
// the value of each panel upsert.
type PanelProjection struct {
	// SessionLabel is the Rex session's label (an Epic's name).
	SessionLabel string `json:"session_label"`
	// Crew is the crew the session claimed, if any.
	Crew *PanelCrew `json:"crew,omitempty"`
	// Attention is, for each live agent of the session,
	// what waits on someone in its pane (Env.attention): turn_error@<ts>,
	// waiting_on_the_human@<ts>, stalled@<ts>; [] when nothing does.
	Attention map[core.Handle][]string `json:"attention"`
	// View is the session's stored view with its hand-back and lifecycle as
	// recorded (withStored); before its watcher writes one, the lifecycle
	// or hand-back alone with a no_view gap.
	View *SessionView `json:"view,omitempty"`
	// Cockpit is set only in a session holding a live personal agent: the
	// Epics linked to it ([] when none is).
	Cockpit []PanelEpic `json:"cockpit,omitzero"`
}

// PanelCrew is a session's crew claim, with the lead and members its
// definition declares; those two are left out when the definition does not
// resolve.
type PanelCrew struct {
	store.SessionCrew
	Lead    string   `json:"lead,omitempty"`
	Members []string `json:"members,omitempty"`
}

// PanelEpic is a linked Epic in a personal agent's panel: its cockpit
// summary, its lead's narrative, how many of its agents are live (personal
// agents not counted), and how many attention marks
// and open obligations wait in it.
type PanelEpic struct {
	CockpitEpic
	ActiveMembers   int `json:"active_members"`
	OpenAttention   int `json:"open_attention"`
	OpenObligations int `json:"open_obligations"`
	// link is the link it was read for (never told): the server and
	// session that key it in panelState.cockpit.
	link core.SessionKey
}

// panelState is what a panel stream told last.
type panelState struct {
	label string
	// told is the last panel told, as panelKey compares it.
	told []byte
	// cockpit is the last cockpit told, by link: an Epic that cannot be
	// read this time is shown as it was then (panelCockpit).
	cockpit map[core.SessionKey]PanelEpic
	// observed is what corex saw of each session at its last look, which began
	// at lookedAt. look begins one off the emitter, and is not called again
	// before looked got its result.
	observed map[core.SessionKey]observedEpic
	lookedAt time.Time
	looking  bool
	look     func(epics []CockpitEpic)
}

// observedEpic is what corex saw of an Epic (nil: nothing) since the record of
// its lead made at recorded, zero for none.
type observedEpic struct {
	recorded time.Time
	progress *store.ObservedProgress
}

// recordedAt is when c's lead recorded its progress, zero for never.
func recordedAt(c CockpitEpic) time.Time {
	if c.Progress == nil {
		return time.Time{}
	}
	return c.Progress.UpdatedAt
}

// observedKey is c's session, as panelState.observed has it.
func observedKey(c CockpitEpic) core.SessionKey {
	return core.SessionKey{Server: c.Server, SessionID: c.SessionID}
}

// lookAt is what corex sees of epics now.
func (e Env) lookAt(ctx context.Context, epics []CockpitEpic) map[core.SessionKey]observedEpic {
	e.ObserveEpics(ctx, epics)
	out := make(map[core.SessionKey]observedEpic, len(epics))
	for _, c := range epics {
		out[observedKey(c)] = observedEpic{recordedAt(c), c.Observed}
	}
	return out
}

// looked takes the result of the look that is out.
func (p *panelState) looked(observed map[core.SessionKey]observedEpic) {
	p.observed, p.looking = observed, false
}

// panelObserves is how often a panel looks for work since the leads' last
// records (observed): it asks git, so not at every tick.
const panelObserves = 30 * time.Second

// Panel streams the panel of the caller's Rex session, or of session when
// set, to w until ctx ends, for the caller whose environment getenv reads.
func (e Env) Panel(ctx context.Context, w io.Writer, getenv func(string) string, session string, ticks StreamTicks) error {
	op, err := e.ResolveOperator(getenv)
	if err != nil {
		return err
	}
	if session == "" && op.Loc.Block == "" {
		return ErrNotInRex
	}
	rctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	sc, err := e.ResolveScope(rctx, ScopeSession, op.Loc, session)
	cancel()
	if err != nil {
		return err
	}
	return e.stream(ctx, w, sc, ticks, true)
}

// panelNow is the panel of the stream's session now; held are its records
// in scope, and s.recs every record (held reread them).
func (s *streamer) panelNow(held []agent) (PanelProjection, error) {
	if len(s.v.sessions) > 0 && s.v.sessions[0].described {
		// A session Rex could not describe this time keeps its last label.
		s.panel.label = s.v.sessions[0].label
	}
	p, err := s.e.panelProjection(s.scope, s.panel.label, held, s.recs, s.panel.cockpit)
	if err != nil {
		return p, err
	}
	s.observePanel(&p)
	if s.panel.told, err = panelKey(p); err != nil {
		return p, err
	}
	s.panel.cockpit = make(map[core.SessionKey]PanelEpic, len(p.Cockpit))
	for _, pe := range p.Cockpit {
		s.panel.cockpit[pe.link] = pe
	}
	return p, nil
}

// observePanel sets what corex saw of the session and of each Epic in p at the
// last look, and begins the next once panelObserves passed. What was seen since
// another record of the lead's than the one in p is left out until then.
func (s *streamer) observePanel(p *PanelProjection) {
	epics := make([]CockpitEpic, 0, len(p.Cockpit)+1)
	for _, pe := range p.Cockpit {
		epics = append(epics, pe.CockpitEpic)
	}
	if p.View != nil {
		epics = append(epics, CockpitEpic{Server: p.View.Session.Server, SessionID: p.View.Session.SessionID, Progress: p.View.Progress})
	}
	at := func(c CockpitEpic) *store.ObservedProgress {
		if o := s.panel.observed[observedKey(c)]; o.recorded.Equal(recordedAt(c)) {
			return o.progress
		}
		return nil
	}
	for i := range p.Cockpit {
		p.Cockpit[i].Observed = at(epics[i])
	}
	if p.View != nil {
		p.View.Observed = at(epics[len(epics)-1])
	}
	if now := s.e.now(); !s.panel.looking && len(epics) > 0 && now.Sub(s.panel.lookedAt) >= panelObserves {
		s.panel.looking, s.panel.lookedAt = true, now
		s.panel.look(epics)
	}
}

// panelTick tells the panel when it changed since it was last told. A look
// that fails is reported and tried again at the next tick.
func (s *streamer) panelTick(held []agent) error {
	before := s.panel.told
	p, err := s.panelNow(held)
	if err != nil {
		s.panel.told = before
		fmt.Fprintf(Diagnostics, "panel: %v\n", err)
		return nil
	}
	if bytes.Equal(before, s.panel.told) {
		return nil
	}
	return s.emit(entityFrame{envelope: s.next("upsert"), Entity: "panel", Key: s.scope.SessionID, Value: p, Changed: panelChanged(before, s.panel.told)})
}

// panelProjection builds the panel of session sc labeled label: held are
// the records in scope, all every record, and last the cockpit last told.
func (e Env) panelProjection(sc Scope, label string, held, all []agent, last map[core.SessionKey]PanelEpic) (PanelProjection, error) {
	p := PanelProjection{SessionLabel: label, Attention: map[core.Handle][]string{}}
	var personal *agent
	for _, r := range held {
		if !r.Live() {
			continue
		}
		a, err := e.attention(r)
		if err != nil {
			return p, err
		}
		if a == nil {
			a = []string{}
		}
		p.Attention[r.Handle] = a
		if core.IsPersonal(r.Role) && personal == nil {
			personal = &r
		}
	}
	var err error
	if p.Crew, err = e.panelCrew(sc.SessionID, all); err != nil {
		return p, err
	}
	if p.View, err = e.panelView(core.SessionKey{Server: sc.Server, SessionID: sc.SessionID}); err != nil {
		return p, err
	}
	if personal != nil {
		if p.Cockpit, err = e.panelCockpit(*personal, all, last); err != nil {
			return p, err
		}
	}
	return p, nil
}

// panelCrew is session id's crew claim, with its lead and members resolved
// from the crews the Epic's directory sees, as epic resolved it when it
// claimed the crew (the claimant is then the personal agent, which works
// elsewhere); a session with no Epic directory recorded resolves from the
// claiming agent's directory.
func (e Env) panelCrew(id string, all []agent) (*PanelCrew, error) {
	c, ok, err := e.Store.SessionCrew(id)
	if err != nil || !ok {
		return nil, err
	}
	out := &PanelCrew{SessionCrew: c}
	if e.Crews == nil {
		return out, nil
	}
	lc, _, err := e.Store.EpicLifecycle(id)
	if err != nil {
		return nil, err
	}
	dir := lc.Dir
	if i := slices.IndexFunc(all, func(r agent) bool { return r.Handle == c.ClaimedBy }); dir == "" && i >= 0 {
		dir = all[i].Cwd
	}
	// A definition that is missing or does not parse leaves the claim
	// alone: the panel shows what was claimed, not why it cannot resolve.
	if def, found, err := e.Crews(dir).Crew(c.Crew); err == nil && found {
		out.Lead, out.Members = def.Lead, def.Members
	}
	return out, nil
}

// panelView is key's view as `epic show <session>` reads it
// (cockpitSession), or, for a session with a hand-back but neither a view
// nor a lifecycle, that hand-back alone; nil when it has none of the three.
func (e Env) panelView(key core.SessionKey) (*SessionView, error) {
	b, err := e.cockpitSession(key)
	if errors.Is(err, ErrNoView) {
		return e.handBackView(key)
	}
	if err != nil {
		return nil, err
	}
	var v SessionView
	if err := json.Unmarshal(b, &v); err != nil {
		return nil, fmt.Errorf("decode the view of %s: %w", key.SessionID, err)
	}
	return &v, nil
}

// handBackView is the view of key before its watcher wrote one and with no
// lifecycle recorded: its hand-back alone, built as cockpitSession builds
// the lifecycle's.
func (e Env) handBackView(key core.SessionKey) (*SessionView, error) {
	hb, ok, err := e.Store.HandBack(key.SessionID)
	if err != nil || !ok {
		return nil, err
	}
	return &SessionView{Schema: ViewSchema, Session: ViewSession{Server: key.Server, SessionID: key.SessionID}, HandBack: &hb,
		Members: []ViewMember{}, Obligations: []ViewObligation{}, Activity: []ViewMessage{}, ControlPlane: []ViewMessage{},
		CoverageGaps: []CoverageGap{{Kind: GapNoView, Note: "the session's watcher has not written the view yet; only the recorded hand-back is shown"}},
		Sources:      []string{"hand-back.json"}}, nil
}

// panelCockpit is the summary of every Epic linked to personal's session,
// sorted by session id, counted from records and stored views: no Epic's
// Rex session is asked. An Epic that cannot be read this time (a view.json
// that does not decode, a record that does not) is reported and shown as
// last told, or left out when it never was: its counts are not known, and a
// zero would say nothing waits in it. The other Epics are told as they are.
func (e Env) panelCockpit(personal agent, all []agent, last map[core.SessionKey]PanelEpic) ([]PanelEpic, error) {
	me, err := e.gatewayEndpoint(personal)
	if err != nil {
		return nil, err
	}
	links, err := e.linkedEpics(me)
	if err != nil {
		return nil, err
	}
	out := []PanelEpic{}
	for _, l := range links {
		pe, err := e.panelEpic(l.Epic, l.Hub.Dir(), all)
		told, wasTold := last[l.Epic]
		if err == nil && !pe.HasView && wasTold && told.HasView {
			// A view once told that is gone now says nothing of its
			// obligations: zero would say nothing waits.
			err = fmt.Errorf("the view of %s went away", l.Epic.SessionID)
		}
		if err != nil {
			fmt.Fprintf(Diagnostics, "panel: %v\n", err)
			if wasTold {
				out = append(out, told)
			}
			continue
		}
		out = append(out, pe)
	}
	slices.SortFunc(out, func(a, b PanelEpic) int { return cmp.Compare(a.SessionID, b.SessionID) })
	return out, nil
}

// panelEpic is epic's cockpit summary with its live crew, the open
// interventions of its EpicState (or agent attention marks for sessions that
// predate state.json), and the obligations in its view.
func (e Env) panelEpic(epic core.SessionKey, hubDir string, all []agent) (PanelEpic, error) {
	c, v, err := e.cockpitEpicView(epic)
	if err != nil {
		return PanelEpic{}, err
	}
	st, hasState, err := e.Store.EpicStateOf(epic.SessionID)
	if err != nil {
		return PanelEpic{}, err
	}
	pe := PanelEpic{CockpitEpic: c, link: epic}
	if hasState {
		pe.OpenAttention = len(st.OpenInterventions())
		if hubDir != "" && (pe.Lifecycle == nil || pe.Lifecycle.State != store.EpicClosed) {
			epics := []CockpitEpic{pe.CockpitEpic}
			if err := e.WaitsOf(hubDir, false, epics); err != nil {
				return PanelEpic{}, err
			}
			pe.CockpitEpic = epics[0]
		}
	}
	if v != nil {
		if v.Obligations == nil {
			// The view writer always writes the array, [] for none: without
			// it the count is unknown, not zero.
			return PanelEpic{}, viewUndecodable{session: epic.SessionID, err: errors.New("the view lists no obligations")}
		}
		pe.OpenObligations = len(v.Obligations)
	}
	for _, r := range all {
		if !r.Live() || r.Server != epic.Server || r.SessionID != epic.SessionID {
			continue
		}
		if core.RoleCaps(r.Role).Crew() {
			pe.ActiveMembers++
		}
		if !hasState {
			a, err := e.attention(r)
			if err != nil {
				return PanelEpic{}, fmt.Errorf("the attention of %s in %s: %w", r.Handle, epic.SessionID, err)
			}
			pe.OpenAttention += len(a)
		}
	}
	return pe, nil
}

// panelKey is p as compared for a change: the view's as_of cursor and its
// obligations' ages, which move with every view refresh and every
// second, are left out.
func panelKey(p PanelProjection) ([]byte, error) {
	if p.View != nil {
		v := *p.View
		v.AsOf = ViewCursor{}
		v.Obligations = slices.Clone(v.Obligations)
		for i := range v.Obligations {
			v.Obligations[i].AgeSeconds = 0
		}
		p.View = &v
	}
	return json.Marshal(p)
}

// panelChanged names the panel's fields that differ between two keys.
func panelChanged(before, after []byte) []string {
	var a, b map[string]json.RawMessage
	_ = json.Unmarshal(before, &a)
	_ = json.Unmarshal(after, &b)
	var out []string
	for k, v := range b {
		if !bytes.Equal(a[k], v) {
			out = append(out, k)
		}
	}
	for k := range a {
		if _, ok := b[k]; !ok {
			out = append(out, k)
		}
	}
	slices.Sort(out)
	return out
}
