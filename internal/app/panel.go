package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"sort"
	"time"

	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/store"
)

// `corex stream panel` is the human's panel on a Rex session: the
// events stream of the session (Stream) with the session's panel added, its
// label, crew, what waits on each agent, its stored view, and, in a personal
// agent's session, the Epics linked to it. It reads as events does: no lock,
// no mail moved, no receipt, nothing written. It is the human's only (a
// floating pane with no agent in it), never an agent's, so it refuses any
// caller that runs as or under an agent of any role (HumanGate) before it
// resolves a scope or asks Rex anything.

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
}

// panelState is what a panel stream told last.
type panelState struct {
	label string
	// told is the last panel told, as panelKey compares it.
	told []byte

	// Gating state for quiet ticks: when valid is true and every backing
	// input matches (and e.Now() is before nextBlocked), panelTick skips
	// panelProjection.
	valid       bool
	recsStamp   time.Time
	dirStamp    store.PanelStamp
	linkedEpics []string
	heldLive    []core.Handle
	nextBlocked time.Time
	rebuilds    uint64
}

// Panel streams the panel of the caller's Rex session, or of session when
// set, to w until ctx ends, for the caller whose environment getenv reads.
func (e Env) Panel(ctx context.Context, w io.Writer, getenv func(string) string, session string, ticks StreamTicks) error {
	if err := e.HumanGate(getenv); err != nil {
		return err
	}
	var loc Location
	if session == "" {
		// No harness runs this (HumanGate), so the caller is its pane.
		var err error
		if loc, err = here(getenv); err != nil {
			return err
		}
	}
	rctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	sc, err := e.ResolveScope(rctx, ScopeSession, loc, session)
	cancel()
	if err != nil {
		return err
	}
	return e.stream(ctx, w, sc, ticks, true)
}

func (s *streamer) panelLabel() string {
	if len(s.v.sessions) > 0 && s.v.sessions[0].described {
		// A session Rex could not describe this time keeps its last label.
		return s.v.sessions[0].label
	}
	return s.panel.label
}

func sameHeldLive(prev []core.Handle, held []agent) bool {
	i := 0
	for _, r := range held {
		if !r.Live() {
			continue
		}
		if i >= len(prev) || prev[i] != r.Handle {
			return false
		}
		i++
	}
	return i == len(prev)
}

func liveHandles(held []agent) []core.Handle {
	var out []core.Handle
	for _, r := range held {
		if r.Live() {
			out = append(out, r.Handle)
		}
	}
	return out
}

func linkedEpicIDs(cockpit []PanelEpic) []string {
	if len(cockpit) == 0 {
		return nil
	}
	out := make([]string, len(cockpit))
	for i, ep := range cockpit {
		out[i] = ep.SessionID
	}
	return out
}

func earlierTime(a, b time.Time) time.Time {
	if b.IsZero() {
		return a
	}
	if a.IsZero() || b.Before(a) {
		return b
	}
	return a
}

// panelNow is the panel of the stream's session now; held are its records
// in scope, and s.recs every record (held reread them).
func (s *streamer) panelNow(held []agent) (PanelProjection, error) {
	return s.panelNowWithStamp(held, store.PanelStamp{}, false)
}

func (s *streamer) panelNowWithStamp(held []agent, dirStamp store.PanelStamp, hasStamp bool) (PanelProjection, error) {
	label := s.panelLabel()
	if !hasStamp {
		if st, err := s.e.Store.PanelStamp(s.scope.SessionID, s.panel.linkedEpics); err == nil {
			dirStamp, hasStamp = st, true
		}
	}
	s.panel.rebuilds++
	p, nextBlocked, err := s.e.panelProjectionWithDeadline(s.scope, label, held, s.recs)
	if err != nil {
		s.panel.valid = false
		return p, err
	}
	told, err := panelKey(p)
	if err != nil {
		s.panel.valid = false
		return p, err
	}
	linked := linkedEpicIDs(p.Cockpit)
	if !hasStamp || !slices.Equal(linked, s.panel.linkedEpics) {
		if st, err := s.e.Store.PanelStamp(s.scope.SessionID, linked); err == nil {
			dirStamp, hasStamp = st, true
		} else {
			hasStamp = false
		}
	}
	s.panel.label = label
	s.panel.told = told
	s.panel.recsStamp = s.recsStamp
	s.panel.dirStamp = dirStamp
	s.panel.linkedEpics = linked
	s.panel.heldLive = liveHandles(held)
	s.panel.nextBlocked = nextBlocked
	s.panel.valid = hasStamp
	return p, nil
}

// panelTick tells the panel when it changed since it was last told. A look
// that fails is reported and tried again at the next tick.
func (s *streamer) panelTick(held []agent) error {
	var (
		dirStamp store.PanelStamp
		hasStamp bool
	)
	if s.panel.valid {
		if st, err := s.e.Store.PanelStamp(s.scope.SessionID, s.panel.linkedEpics); err == nil {
			dirStamp, hasStamp = st, true
			if s.panelLabel() == s.panel.label &&
				s.recsStamp.Equal(s.panel.recsStamp) &&
				sameHeldLive(s.panel.heldLive, held) &&
				(s.panel.nextBlocked.IsZero() || s.e.Now().Before(s.panel.nextBlocked)) &&
				dirStamp == s.panel.dirStamp {
				return nil
			}
		}
	}
	before := s.panel.told
	p, err := s.panelNowWithStamp(held, dirStamp, hasStamp)
	if err != nil {
		s.panel.told = before
		s.panel.valid = false
		fmt.Fprintf(Diagnostics, "panel: %v\n", err)
		return nil
	}
	if bytes.Equal(before, s.panel.told) {
		return nil
	}
	return s.emit(entityFrame{envelope: s.next("upsert"), Entity: "panel", Key: s.scope.SessionID, Value: p, Changed: panelChanged(before, s.panel.told)})
}

// panelProjection builds the panel of session sc labeled label: held are
// the records in scope, all every record.
func (e Env) panelProjection(sc Scope, label string, held, all []agent) (PanelProjection, error) {
	p, _, err := e.panelProjectionWithDeadline(sc, label, held, all)
	return p, err
}

func (e Env) panelProjectionWithDeadline(sc Scope, label string, held, all []agent) (PanelProjection, time.Time, error) {
	p := PanelProjection{SessionLabel: label, Attention: map[core.Handle][]string{}}
	var (
		personal    *agent
		nextBlocked time.Time
	)
	for _, r := range held {
		if !r.Live() {
			continue
		}
		a, blockedAt, err := e.attentionWithDeadline(r)
		if err != nil {
			return p, time.Time{}, err
		}
		nextBlocked = earlierTime(nextBlocked, blockedAt)
		if a == nil {
			a = []string{}
		}
		p.Attention[r.Handle] = a
		if r.Role == core.PersonalRole && personal == nil {
			personal = &r
		}
	}
	byHandle := make(map[core.Handle]agent, len(all))
	for _, r := range all {
		byHandle[r.Handle] = r
	}
	var err error
	if p.Crew, err = e.panelCrew(sc.SessionID, all); err != nil {
		return p, time.Time{}, err
	}
	if p.View, err = e.panelViewWith(core.SessionKey{Server: sc.Server, SessionID: sc.SessionID}, byHandle); err != nil {
		return p, time.Time{}, err
	}
	if personal != nil {
		var cockpitBlocked time.Time
		if p.Cockpit, cockpitBlocked, err = e.panelCockpit(*personal, all); err != nil {
			return p, time.Time{}, err
		}
		nextBlocked = earlierTime(nextBlocked, cockpitBlocked)
	}
	return p, nextBlocked, nil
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
	return e.panelViewWith(key, nil)
}

func (e Env) panelViewWith(key core.SessionKey, byHandle map[core.Handle]agent) (*SessionView, error) {
	v, err := e.cockpitSessionView(key, byHandle)
	if errors.Is(err, ErrNoView) {
		return e.handBackView(key)
	}
	if err != nil {
		return nil, err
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
// Rex session is asked.
func (e Env) panelCockpit(personal agent, all []agent) ([]PanelEpic, time.Time, error) {
	me, err := e.gatewayEndpoint(personal)
	if err != nil {
		return nil, time.Time{}, err
	}
	links, err := e.linkedEpics(me)
	if err != nil {
		return nil, time.Time{}, err
	}
	bySession := make(map[core.SessionKey][]agent, len(links))
	if len(links) > 0 {
		for _, r := range all {
			if !r.Live() {
				continue
			}
			k := core.SessionKey{Server: r.Server, SessionID: r.SessionID}
			bySession[k] = append(bySession[k], r)
		}
	}
	var nextBlocked time.Time
	out := make([]PanelEpic, 0, len(links))
	for _, l := range links {
		c, obligations, decodeErr, err := e.cockpitEpicView(l.Epic)
		if err != nil {
			return nil, time.Time{}, err
		}
		if decodeErr != nil {
			return nil, time.Time{}, decodeErr
		}
		pe := PanelEpic{CockpitEpic: c, OpenObligations: obligations}
		for _, r := range bySession[l.Epic] {
			if core.RoleCaps(r.Role).Crew() {
				pe.ActiveMembers++
			}
			a, blockedAt, err := e.attentionWithDeadline(r)
			if err != nil {
				return nil, time.Time{}, err
			}
			nextBlocked = earlierTime(nextBlocked, blockedAt)
			pe.OpenAttention += len(a)
		}
		out = append(out, pe)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].SessionID < out[j].SessionID })
	return out, nextBlocked, nil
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
	sort.Strings(out)
	return out
}
