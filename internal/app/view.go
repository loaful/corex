package app

import (
	"cmp"
	"context"
	"encoding/json"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/loaful/corex/internal/amq"
	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/fault"
	"github.com/loaful/corex/internal/store"
)

// A session's view is what the adapter can say of an Epic without moving a
// message, writing a receipt, or reading a mailbox as its owner. The
// session's watcher writes it to view.json whenever the session's pulse
// moves (refreshView), in two tiers, and a read carries the lead's recorded
// hand-back whole (RecordHandBackWith):
//
//  1. Envelopes: the session's agents and their mail headers (what events
//     shows) and the open obligations amq finds without reading a body
//     (amq thread open).
//  2. Bodies, by exact id (amq thread --message-ids): only messages whose
//     send-time provenance, as the adapter recorded it, places sender and
//     every recipient in this session. By default those are the lead's
//     control-plane mail; other mail is read only when the lead names it
//     (ReadSessionMessages), and what was not read is listed as a coverage
//     gap, never guessed.
//
// What only the lead can say, its narrative and Slice progress, it records
// with `epic progress`; a rebuild keeps both. Reading the view reads records
// only: it asks neither Rex nor amq.

// ViewSchema is the version of view.json.
const ViewSchema = 1

// View limits: how many recent messages the view lists, and how much of a
// body it quotes.
const (
	viewMessages = 30
	viewExcerpt  = 1200
)

// SessionView is view.json.
type SessionView struct {
	Schema    int                     `json:"schema"`
	AsOf      ViewCursor              `json:"as_of"`
	Session   ViewSession             `json:"session"`
	Narrative *ViewNarrative          `json:"narrative,omitempty"`
	Health    *store.SupervisorHealth `json:"health,omitempty"`
	Progress  *store.EpicProgress     `json:"progress,omitempty"`
	// Observed is what HubSupervisor cached on EpicState since the lead
	// recorded Progress (or since OpenedAt before declaration); never stored
	// in view.json.
	Observed *store.ObservedProgress `json:"observed,omitempty"`
	// HandBack is the lead's latest recorded hand-back, whole: no excerpt
	// limit applies to it.
	HandBack *store.HandBack `json:"hand_back,omitempty"`
	// Lifecycle is the Epic's recorded lifecycle (store.EpicLifecycle), as
	// read.
	Lifecycle *ShownLifecycle `json:"lifecycle,omitempty"`
	// OpenedBy is the program that opened the Epic (store.EpicOrigin), ""
	// for one of the Operator's own command.
	OpenedBy string `json:"opened_by,omitempty"`
	// Stopped says a stop of the Epic's work stands (store.EpicStop): its
	// agents wait until its lead is written to.
	Stopped bool `json:"stopped,omitempty"`
	// GoalPath is the goal contract the Epic's lead runs and GrantPath its
	// notarized grant, both of the grant's head revision GrantRevision
	// (grant.md and the opening contract until an amendment is approved);
	// a personal agent closing the Epic re-checks GoalPath's DONE WHEN.
	GoalPath      string `json:"goal_path,omitempty"`
	GrantPath     string `json:"grant_path,omitempty"`
	GrantRevision int    `json:"grant_revision,omitempty"`
	// Grant is the grant's head, checked as the view is read (WithGrant): set
	// for a reader, never stored.
	Grant        *HeadGrant       `json:"grant,omitempty"`
	Members      []ViewMember     `json:"members"`
	Obligations  []ViewObligation `json:"obligations"`
	Activity     []ViewMessage    `json:"activity"`
	ControlPlane []ViewMessage    `json:"control_plane"`
	CoverageGaps []CoverageGap    `json:"coverage_gaps"`
	Limits       ViewLimits       `json:"limits"`
	Sources      []string         `json:"sources"`
}

// ViewCursor is how current a view is: when it was built, the newest message
// it saw, and the session's pulse then (core.SessionPulse.Digest).
type ViewCursor struct {
	At          time.Time `json:"at"`
	LastMessage string    `json:"last_message,omitempty"`
	Pulse       string    `json:"pulse"`
}

// ViewSession names the session: an Epic is the Rex session's label.
type ViewSession struct {
	Server    string `json:"server"`
	SessionID string `json:"session_id"`
	Epic      string `json:"epic,omitempty"`
}

// ViewNarrative is the lead's own reading of the session (epic progress).
type ViewNarrative struct {
	Text string    `json:"text"`
	At   time.Time `json:"at"`
}

// ViewMember is one agent of the session.
type ViewMember struct {
	Handle       core.Handle `json:"handle"`
	Kind         core.Kind   `json:"kind"`
	Role         string      `json:"role,omitempty"`
	Task         string      `json:"task,omitempty"`
	Live         bool        `json:"live"`
	DepartedAt   *time.Time  `json:"departed_at,omitempty"`
	DepartReason string      `json:"depart_reason,omitempty"`
	Attention    []string    `json:"attention,omitempty"`
}

// ViewObligation is an open request, question, or todo; Ref is its opener.
type ViewObligation struct {
	Ref     string `json:"ref"`
	Thread  string `json:"thread"`
	Kind    string `json:"kind"`
	Subject string `json:"subject"`
	OwedBy  string `json:"owed_by"`
	OwedTo  string `json:"owed_to"`
	State   string `json:"state"`
	// OpenedAt is when the opener was sent, and AgeSeconds how long ago that
	// was when the view was read (SessionView.ageTo).
	OpenedAt   time.Time `json:"opened_at,omitzero"`
	AgeSeconds int64     `json:"age_seconds"`
	// Provenance is "corex" when corex recorded where the opener
	// was sent from, "unverified" when it did not (sent with amq directly).
	Provenance string `json:"provenance"`
}

// ViewMessage is a message the view lists: its envelope, and for one whose
// body was read, the body up to the excerpt limit.
type ViewMessage struct {
	Ref       string    `json:"ref"`
	From      string    `json:"from"`
	To        []string  `json:"to"`
	Thread    string    `json:"thread"`
	Subject   string    `json:"subject"`
	Created   time.Time `json:"created"`
	Kind      string    `json:"kind,omitempty"`
	Priority  string    `json:"priority,omitempty"`
	Body      string    `json:"body,omitempty"`
	Truncated bool      `json:"truncated,omitempty"`
}

// Coverage gap kinds: what the view could not say, and why.
const (
	GapUnverified   = "unverified_provenance"   // no adapter record of where it was sent from
	GapPeerBody     = "peer_mail_body_not_read" // in the session, not the lead's; read on demand
	GapOtherSession = "other_session"           // sent from or to another session
	GapNotFound     = "not_found"               // amq could not read it
	GapObligations  = "obligations_truncated"   // amq left obligations out
	GapMessages     = "messages_truncated"      // older than the view's window
	GapNoView       = "no_view"                 // the view could not be built; the records alone say this
)

// CoverageGap is a set of messages the view does not cover, by reason.
type CoverageGap struct {
	Kind string   `json:"kind"`
	Refs []string `json:"refs,omitempty"`
	Note string   `json:"note,omitempty"`
}

// ViewLimits are the bounds the view was built under.
type ViewLimits struct {
	RecentMessages          int   `json:"recent_messages"`
	MessagesOmitted         int   `json:"messages_omitted"`
	ExcerptChars            int   `json:"excerpt_chars"`
	ObligationsOmitted      int   `json:"obligations_omitted"`
	ObligationMaxAgeSeconds int64 `json:"obligation_max_age_seconds,omitempty"`
}

// ageTo gives each open obligation of v its age at now: a stored view is as
// old as the session's last move, so a quiet session would show the age its
// obligations had then. One stored before OpenedAt was says when it was opened
// by its age at that time.
func (v *SessionView) ageTo(now time.Time) {
	for i := range v.Obligations {
		o := &v.Obligations[i]
		if o.OpenedAt.IsZero() {
			o.OpenedAt = v.AsOf.At.Add(-time.Duration(o.AgeSeconds) * time.Second)
		}
		o.AgeSeconds = max(0, int64(now.Sub(o.OpenedAt)/time.Second))
	}
}

// ErrNoView is a read of a session the adapter has no record of as an Epic.
var ErrNoView = errors.New("no view: the session is no Epic corex recorded")

// leadIn is the live lead in loc (sessionLead), which alone records its
// session's narrative and progress and reads bodies for it.
func (e Env) leadIn(loc Location) (agent, core.SessionKey, error) {
	rec, ok, err := e.agentIn(loc)
	if err != nil {
		return rec, core.SessionKey{}, err
	}
	if !ok || !rec.Live() || !placed(rec) {
		return rec, core.SessionKey{}, refusal(fault.PermissionDenied, "refused", "only an Epic's lead writes its view or reads its mail")
	}
	lead, err := e.sessionLead(rec)
	if err != nil {
		return rec, core.SessionKey{}, err
	}
	if !lead {
		return rec, core.SessionKey{}, refusal(fault.PermissionDenied, "refused", "only an Epic's lead writes its view or reads its mail, and %s is %s", rec.Handle, whoIs(rec))
	}
	return rec, rec.Endpoint().Session(), nil
}

// viewReader decides which session's view the caller in loc may read: its
// own, for the session's lead, or for a pane with no
// agent in it (the user's own); a linked Epic's, for a personal agent
// (session names it, or the one Epic it is linked to). Anyone else is
// refused.
func (e Env) viewReader(ctx context.Context, loc Location, session string) (string, error) {
	rec, ok, err := e.agentIn(loc)
	if err != nil {
		return "", err
	}
	if !ok || !rec.Live() {
		s, err := e.FindSession(ctx, loc.Block)
		if err != nil {
			return "", err
		}
		if session != "" && session != s.id {
			return "", refusal(fault.PermissionDenied, "refused", "a pane reads the view of its own session only")
		}
		return s.id, nil
	}
	lead, err := e.sessionLead(rec)
	if err != nil {
		return "", err
	}
	switch {
	case lead:
		if session != "" && session != rec.SessionID {
			return "", refused(fmt.Sprintf("%s reading the view of %s", rec.Handle, session), core.Decision{Reason: core.ReasonCrossEpic})
		}
		return rec.SessionID, nil
	case core.IsPersonal(rec.Role):
		me, err := e.gatewayEndpoint(rec)
		if err != nil {
			return "", err
		}
		links, err := e.linkedEpics(me)
		if err != nil {
			return "", err
		}
		var linked []string
		for _, l := range links {
			if l.Epic.Server == rec.Server {
				linked = append(linked, l.Epic.SessionID)
			}
		}
		if session == "" && len(linked) == 1 {
			session = linked[0]
		}
		if session == "" {
			return "", fmt.Errorf("%w: name the Epic session (--session); linked: %v", ErrUsage, linked)
		}
		if !slices.Contains(linked, session) {
			return "", refused(fmt.Sprintf("%s reading the view of %s", rec.Handle, session), core.Decision{Reason: core.ReasonNotLinked})
		}
		return session, nil
	}
	return "", refusal(fault.PermissionDenied, "refused", "the view of a session is its lead's and a linked personal agent's to read; %s is %q", rec.Handle, rec.Role)
}

// ReadSessionView returns the stored view the caller in loc may read,
// with its stored hand-back, lifecycle, and grant (withStored).
func (e Env) ReadSessionView(ctx context.Context, loc Location, session string) (json.RawMessage, error) {
	id, err := e.viewReader(ctx, loc, session)
	if err != nil {
		return nil, err
	}
	b, ok, err := e.Store.ReadView(id)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, ErrNoView
	}
	return e.withStored(id, b)
}

// withStored is view b with session id's stored hand-back, so a hand-back
// is read whole the moment it is recorded, with the Epic's state projection
// (lifecycle, stop, progress, grant revision) and grant as recorded, with each
// member that departed since shown so, and with each obligation's age now.
// Nothing is written.
func (e Env) withStored(id string, b json.RawMessage) (json.RawMessage, error) {
	hb, hasHB, err := e.Store.HandBack(id)
	if err != nil {
		return nil, err
	}
	st, hasState, err := e.Store.EpicStateOf(id)
	if err != nil {
		return nil, err
	}
	var lc store.EpicLifecycle
	hasLC := false
	if hasState && st.Lifecycle != nil {
		lc, hasLC = *st.Lifecycle, true
	} else if lc, hasLC, err = e.Store.EpicLifecycle(id); err != nil {
		return nil, err
	}
	g, hasGrant, err := e.grantHead(id)
	if err != nil {
		return nil, err
	}
	var v SessionView
	if err := json.Unmarshal(b, &v); err != nil {
		return nil, fmt.Errorf("decode the view of %s: %w", id, err)
	}
	// A member's liveness is its record's now: a departure the watcher did
	// not see (a SessionEnd hook, another collector) is not shown live
	// until the next rebuild.
	for i, m := range v.Members {
		r, ok, err := e.agentOf(m.Handle)
		if err != nil {
			return nil, err
		}
		if ok && !r.Live() && m.Live {
			v.Members[i].Live, v.Members[i].DepartedAt, v.Members[i].DepartReason, v.Members[i].Attention = false, r.departedAt(), r.departReason(), nil
		}
	}
	v.ageTo(e.now())
	if hasState {
		o, _, err := e.Store.EpicOrigin(id)
		if err != nil {
			return nil, err
		}
		v.OpenedBy, v.Stopped = o.OpenedBy, st.Stopped != nil
		v.Health = st.Health
		if st.Progress != nil {
			v.Progress = st.Progress
		}
		v.Observed = cachedObserved(st)
		if st.GrantRevision > 0 {
			v.GrantRevision = st.GrantRevision
		}
	} else if v.OpenedBy, v.Stopped, err = e.epicMarks(id); err != nil {
		return nil, err
	}
	if hasHB {
		hb.Unknown = nil
		v.HandBack = &hb
	}
	if hasLC {
		v.Lifecycle = showLifecycle(lc)
	}
	if hasGrant {
		v.GoalPath, v.GrantPath, v.GrantRevision = g.Goal, g.Grant, g.Revision
	}
	out, err := json.Marshal(v)
	return append(out, '\n'), err
}

// storedView is view.json as a rebuild writes it over the one before: what
// the lead recorded and the rebuild keeps stays byte for byte, and so does
// what a later corex wrote (internal/store/unknown.go).
type storedView struct {
	SessionView
	Narrative json.RawMessage `json:"narrative,omitempty"`
	Progress  json.RawMessage `json:"progress,omitempty"`
	Unknown   jsontext.Value  `json:",embed"`
}

// ProgressReport is what the lead says of its Epic (epic progress): Summary,
// when given, replaces its narrative, Change what it names of the recorded
// Slices, and Clear forgets them all. DryRun writes nothing.
type ProgressReport struct {
	Summary string
	Change  store.ProgressChange
	Clear   bool
	DryRun  bool
	// Since is when the act that Change goes with took place, for one that is
	// run again: a report recorded after it stands. Zero for a report of now.
	Since time.Time
}

// ProgressResult is the view rebuilt with a report in it, the Slices that have
// no title yet, and the label the report put on the lead's pane.
type ProgressResult struct {
	SessionView
	Untitled []string
	Label    string
	DryRun   bool
	// Stale says that Change was left out, for a later report (Since).
	Stale bool
}

// RecordProgress records r for the session of its live lead, in loc, in the
// rebuilt view, and puts the Slice in hand on the lead's pane.
func (e Env) RecordProgress(ctx context.Context, loc Location, r ProgressReport) (ProgressResult, error) {
	_, key, err := e.leadIn(loc)
	if err != nil {
		return ProgressResult{}, err
	}
	res, err := e.refreshView(ctx, key, r)
	if s := res.Progress.InHand(); err == nil && !r.DryRun && !res.Stale && len(r.Change.Slices) > 0 && s != nil {
		label := s.ID
		if s.Title != s.ID {
			label += " " + s.Title
		}
		if _, err := e.SetTask(ctx, loc, label); err == nil {
			res.Label = label
		}
	}
	return res, err
}

// CheckProgress refuses a report that RecordProgress would refuse: of an agent
// that leads no Epic, or one the recorded Slices do not take. It asks neither
// Rex nor amq.
func (e Env) CheckProgress(loc Location, c store.ProgressChange) error {
	_, key, err := e.leadIn(loc)
	if err != nil {
		return err
	}
	var prev SessionView
	if b, ok, err := e.Store.ReadView(key.SessionID); err == nil && ok {
		_ = json.Unmarshal(b, &prev)
	}
	_, _, err = applyProgress(c, prev.Progress)
	return err
}

func applyProgress(c store.ProgressChange, prev *store.EpicProgress) (store.ProgressInput, []string, error) {
	in, untitled, err := c.Apply(prev)
	if err != nil {
		return in, nil, fault.New(fault.InvalidInput, "the progress: %v", err).WithHint("run `corex epic progress --help`")
	}
	return in, untitled, nil
}

// refreshView rebuilds the view of key, applying req's
// narrative and progress updates, and writes view.json unless req.DryRun.
// Rex and AMQ reads stay outside Store.LockView; only the previous-view read,
// merge/derivation, and atomic commit run under the per-session view lock.
// After LockView is released, a progress change is projected onto EpicState.
func (e Env) refreshView(ctx context.Context, key core.SessionKey, req ProgressReport) (ProgressResult, error) {
	v, err := e.buildView(ctx, key)
	if err != nil {
		return ProgressResult{}, err
	}
	res, progressChanged, err := e.writeViewLocked(ctx, key.SessionID, v, req)
	if err != nil {
		return ProgressResult{}, err
	}
	if progressChanged {
		if err := e.projectProgress(ctx, key.SessionID, res.AsOf.At); err != nil {
			fmt.Fprintf(Diagnostics, "project progress of %s: %v\n", key.SessionID, err)
		}
	}
	return res, nil
}

// writeViewLocked merges req into the stored view under LockView (unless
// req.DryRun) and returns whether progress changed on disk.
func (e Env) writeViewLocked(ctx context.Context, session string, v SessionView, req ProgressReport) (ProgressResult, bool, error) {
	if !req.DryRun {
		unlock, err := e.Store.LockView(ctx, session)
		if err != nil {
			return ProgressResult{}, false, err
		}
		defer unlock()
	}
	var prev SessionView
	var out storedView
	if b, ok, err := e.Store.ReadView(session); err == nil && ok {
		if json.Unmarshal(b, &prev) == nil {
			_ = json.Unmarshal(b, &out)
		}
	}
	var err error
	if req.Summary != "" {
		v.Narrative = &ViewNarrative{Text: req.Summary, At: v.AsOf.At}
		if out.Narrative, err = json.Marshal(v.Narrative); err != nil {
			return ProgressResult{}, false, err
		}
	} else {
		v.Narrative = prev.Narrative
	}
	var untitled []string
	stale := false
	if !req.Since.IsZero() && prev.Progress != nil && prev.Progress.UpdatedAt.After(req.Since) {
		in, _, err := applyProgress(req.Change, prev.Progress)
		if err == nil {
			_, stale, err = store.DeriveProgress(in, prev.Progress, v.AsOf.At)
		}
		stale = stale || err != nil // what is recorded already is no later report
		req.Change = store.ProgressChange{}
	}
	progressChanged := false
	switch {
	case req.Clear:
		v.Progress, out.Progress = nil, nil
		progressChanged = true
	case !req.Change.IsZero():
		var in store.ProgressInput
		if in, untitled, err = applyProgress(req.Change, prev.Progress); err != nil {
			return ProgressResult{}, false, err
		}
		p, _, err := store.DeriveProgress(in, prev.Progress, v.AsOf.At)
		if err != nil {
			return ProgressResult{}, false, fault.New(fault.InvalidInput, "invalid progress: %v", err)
		}
		v.Progress = &p
		if out.Progress, err = json.Marshal(p); err != nil {
			return ProgressResult{}, false, err
		}
		progressChanged = true
	default:
		v.Progress = prev.Progress
	}
	if req.DryRun {
		return ProgressResult{SessionView: v, Untitled: untitled, DryRun: true}, false, nil
	}
	out.SessionView = v
	if err := e.Store.PutView(session, out); err != nil {
		return ProgressResult{}, false, err
	}
	return ProgressResult{SessionView: v, Untitled: untitled, Stale: stale}, progressChanged, nil
}

// sessionMembers are the records of key's session that are crew members
// (RoleCaps), sorted by handle.
func (e Env) sessionMembers(key core.SessionKey) ([]agent, error) {
	recs, err := e.agents()
	if err != nil {
		return nil, err
	}
	var out []agent
	for _, r := range recs {
		if r.Server == key.Server && r.SessionID == key.SessionID && core.RoleCaps(r.Role).Crew() {
			out = append(out, r)
		}
	}
	slices.SortFunc(out, func(a, b agent) int { return cmp.Compare(a.Handle, b.Handle) })
	return out, nil
}

// inSession reports whether p, a message's send-time provenance, places its
// sender and every recipient in key.
func inSession(p store.Provenance, key core.SessionKey) bool {
	if p.From.Session() != key || len(p.To) == 0 {
		return false
	}
	for _, t := range p.To {
		if t.Session() != key {
			return false
		}
	}
	return true
}

// controlPlane reports whether the Epic's lead (Endpoint.Lead as recorded at
// sending) sent or received p's message.
func controlPlane(p store.Provenance) bool {
	lead := func(e core.Endpoint) bool { return e.Lead }
	if lead(p.From) {
		return true
	}
	for _, t := range p.To {
		if lead(t) {
			return true
		}
	}
	return false
}

// provenanceOf is h's provenance as the adapter recorded it at sending.
// It is read-only (never claims an unbound pending token).
func (e Env) provenanceOf(owner core.Handle, box amq.Box, fileID string, h amq.Header) (store.Provenance, bool, error) {
	p, ok, _, err := e.lookupProvenance(owner, box, fileID, h, false)
	return p, ok, err
}

func (e Env) provenanceInSession(members []agent, fileID string, h amq.Header) (store.Provenance, bool, error) {
	if fileID == "" || h.ID != fileID {
		return store.Provenance{}, false, nil
	}
	if p, ok, err := e.Store.CommittedProvenance(fileID); err != nil || ok {
		return p, ok, err
	}
	var ac adapterContext
	if !h.ContextOf(store.ProvenanceContextKey, &ac) || ac.Token == "" {
		return store.Provenance{}, false, nil
	}
	if sm, found := e.findInSession(members, fileID); found {
		return e.provenanceOf(sm.owner, sm.box, fileID, h)
	}
	return store.Provenance{}, false, nil
}

// gaps collects coverage gaps by kind, in first-seen order.
type gaps struct {
	order []string
	refs  map[string][]string
	notes map[string]string
}

func (g *gaps) add(kind, note string, refs ...string) {
	if g.refs == nil {
		g.refs, g.notes = map[string][]string{}, map[string]string{}
	}
	if _, ok := g.refs[kind]; !ok {
		g.order = append(g.order, kind)
	}
	g.refs[kind] = append(g.refs[kind], refs...)
	if note != "" {
		g.notes[kind] = note
	}
}

func (g *gaps) list() []CoverageGap {
	out := []CoverageGap{}
	for _, k := range g.order {
		out = append(out, CoverageGap{Kind: k, Refs: g.refs[k], Note: g.notes[k]})
	}
	return out
}

func (e Env) buildView(ctx context.Context, key core.SessionKey) (SessionView, error) {
	v := SessionView{
		Schema: ViewSchema, Session: ViewSession{Server: key.Server, SessionID: key.SessionID},
		Members: []ViewMember{}, Obligations: []ViewObligation{}, Activity: []ViewMessage{}, ControlPlane: []ViewMessage{},
		Limits:  ViewLimits{RecentMessages: viewMessages, ExcerptChars: viewExcerpt},
		Sources: []string{"corex records", "mailbox envelopes", "amq thread open", "amq thread --message-ids"},
	}
	v.AsOf.At = e.Now().UTC()
	if rs, err := e.Rex.InspectSession(ctx, key.SessionID); err == nil {
		v.Session.Epic = rs.Label
	} else {
		fmt.Fprintf(Diagnostics, "read the label of %s: %v\n", key.SessionID, err)
	}
	members, err := e.sessionMembers(key)
	if err != nil {
		return v, err
	}
	var handles []core.Handle
	for _, r := range members {
		m := ViewMember{Handle: r.Handle, Kind: r.Kind, Role: r.Role, Task: r.Task, Live: r.Live(), DepartedAt: r.departedAt(), DepartReason: r.departReason()}
		if r.Live() {
			if m.Attention, err = e.attention(r); err != nil {
				return v, err
			}
		}
		v.Members = append(v.Members, m)
		handles = append(handles, r.Handle)
	}
	pulse, err := e.sessionPulse(key)
	if err != nil {
		return v, err
	}
	v.AsOf.Pulse = pulse.Digest()
	if hb, ok, err := e.Store.HandBack(key.SessionID); err != nil {
		return v, err
	} else if ok {
		hb.Unknown = nil
		v.HandBack = &hb
		v.Sources = append(v.Sources, "hand-back.json")
	}
	if g, ok, err := e.grantHead(key.SessionID); err != nil {
		return v, err
	} else if ok {
		v.GoalPath, v.GrantPath, v.GrantRevision = g.Goal, g.Grant, g.Revision
		v.Sources = append(v.Sources, "grant.json")
	}
	var g gaps
	if len(handles) == 0 {
		v.CoverageGaps = g.list()
		return v, nil
	}
	// The amq reads run as one of the session's own agents: its lead, else
	// the first member.
	me := handles[0]
	if rule, err := e.leadRuleOf(key); err == nil && rule.handle != "" && slices.Contains(handles, rule.handle) {
		me = rule.handle
	}

	// Tier 1: obligations.
	agents := make([]string, len(handles))
	for i, h := range handles {
		agents[i] = string(h)
	}
	open, err := e.AMQ.ThreadOpen(ctx, e.Paths.Root(), string(me), agents)
	if err != nil {
		return v, err
	}
	for _, ob := range open.Obligations {
		o := ViewObligation{Ref: ob.Opener.ID, Thread: ob.Thread, Kind: ob.Opener.Kind, Subject: ob.Opener.Subject, OwedBy: ob.OwedBy.Handle, OwedTo: ob.OwedTo.Handle, State: ob.State, OpenedAt: ob.Opener.Created, AgeSeconds: ob.AgeSeconds, Provenance: "corex"}
		p, ok, err := e.Store.ProvenanceOf(ob.Opener.ID, "", "", nil)
		switch {
		case err != nil:
			return v, err
		case ok && !inSession(p, key):
			g.add(GapOtherSession, "sent from or to another session", ob.Opener.ID)
			continue
		case !ok:
			o.Provenance = "unverified"
			g.add(GapUnverified, "sent without corex, so where it was sent from is not known", ob.Opener.ID)
		}
		v.Obligations = append(v.Obligations, o)
	}
	if n := open.Coverage.TruncatedByLimit.Omitted; n > 0 {
		v.Limits.ObligationsOmitted = n
		g.add(GapObligations, fmt.Sprintf("amq left %d obligations out", n))
	}
	v.Limits.ObligationMaxAgeSeconds = open.Coverage.MaxAgeSeconds

	// Tier 1: envelopes, newest first.
	cache := headerCache{}
	msgs, err := e.observeMessages(handles, members, cache)
	if err != nil {
		return v, err
	}
	slices.SortFunc(msgs, func(a, b core.MessageObservation) int { return cmp.Compare(b.ID, a.ID) })
	if len(msgs) > 0 {
		v.AsOf.LastMessage = msgs[0].ID
	}
	if len(msgs) > viewMessages {
		v.Limits.MessagesOmitted = len(msgs) - viewMessages
		g.add(GapMessages, fmt.Sprintf("%d older messages are not listed", len(msgs)-viewMessages))
		msgs = msgs[:viewMessages]
	}
	var control []amq.Header
	for _, m := range msgs {
		h := cache[m.ID]
		p, ok, err := e.provenanceInSession(members, m.ID, h)
		if err != nil {
			return v, err
		}
		switch {
		case !ok:
			g.add(GapUnverified, "sent without corex, so where it was sent from is not known", m.ID)
		case !inSession(p, key):
			g.add(GapOtherSession, "sent from or to another session", m.ID)
			continue
		case controlPlane(p):
			control = append(control, h)
		default:
			g.add(GapPeerBody, "peer mail that bypassed the lead; the lead reads it with `corex mail read <id>`", m.ID)
		}
		v.Activity = append(v.Activity, ViewMessage{Ref: m.ID, From: m.From, To: m.To, Thread: m.Thread, Subject: m.Subject, Created: m.Created, Kind: h.Kind, Priority: h.Priority})
	}

	// Tier 2: the lead's control-plane bodies.
	read, missing := e.readBodies(ctx, me, agents, control, false)
	v.ControlPlane = read
	if len(missing) > 0 {
		g.add(GapNotFound, "amq could not read these", missing...)
	}
	v.CoverageGaps = g.list()
	return v, nil
}

// readBodies reads the bodies of hs by exact id, thread by thread, from the
// copies agents hold, newest first. A thread whose read fails is read id by
// id, so one missing message costs only itself.
// readBodies reads hs's bodies: excerpted for a stored view, or whole
// (mail read, which caps and spills them itself).
func (e Env) readBodies(ctx context.Context, me core.Handle, agents []string, hs []amq.Header, whole bool) (read []ViewMessage, missing []string) {
	byThread := map[string][]string{}
	var threads []string
	for _, h := range hs {
		if _, ok := byThread[h.Thread]; !ok {
			threads = append(threads, h.Thread)
		}
		byThread[h.Thread] = append(byThread[h.Thread], h.ID)
	}
	for _, th := range threads {
		ids := byThread[th]
		msgs, err := e.AMQ.ThreadRead(ctx, e.Paths.Root(), string(me), th, agents, ids)
		if err != nil {
			msgs = nil
			for _, id := range ids {
				one, err := e.AMQ.ThreadRead(ctx, e.Paths.Root(), string(me), th, agents, []string{id})
				if err != nil {
					missing = append(missing, id)
					continue
				}
				msgs = append(msgs, one...)
			}
		}
		got := map[string]bool{}
		for _, m := range msgs {
			got[m.ID] = true
			if whole {
				read = append(read, ViewMessage{Ref: m.ID, From: m.From, To: m.To, Thread: m.Thread, Subject: m.Subject, Created: m.Created, Kind: m.Kind, Priority: m.Priority, Body: m.Body})
				continue
			}
			read = append(read, excerpt(m))
		}
		for _, id := range ids {
			if !got[id] && !slices.Contains(missing, id) {
				missing = append(missing, id)
			}
		}
	}
	slices.SortFunc(read, func(a, b ViewMessage) int { return cmp.Compare(b.Ref, a.Ref) })
	return read, missing
}

func excerpt(m amq.ThreadMessage) ViewMessage {
	v := ViewMessage{Ref: m.ID, From: m.From, To: m.To, Thread: m.Thread, Subject: m.Subject, Created: m.Created, Kind: m.Kind, Priority: m.Priority, Body: m.Body}
	if r := []rune(m.Body); len(r) > viewExcerpt {
		v.Body, v.Truncated = string(r[:viewExcerpt]), true
	}
	return v
}

// MessagesRead is what a lead's read by id returns.
type MessagesRead struct {
	Messages     []ViewMessage `json:"messages"`
	CoverageGaps []CoverageGap `json:"coverage_gaps"`
}

// ReadSessionMessages reads, for the lead in loc, the bodies of ids: the
// ones whose send-time provenance places sender and every recipient in its
// session. The rest are reported as gaps, unread. Nothing is moved and no
// receipt is written.
func (e Env) ReadSessionMessages(ctx context.Context, loc Location, ids []string) (MessagesRead, error) {
	out := MessagesRead{Messages: []ViewMessage{}}
	lead, key, err := e.leadIn(loc)
	if err != nil {
		return out, err
	}
	members, err := e.sessionMembers(key)
	if err != nil {
		return out, err
	}
	agents := make([]string, len(members))
	for i, r := range members {
		agents[i] = string(r.Handle)
	}
	var g gaps
	var authorized []amq.Header
	for _, id := range ids {
		// An id names a file: one that could name another directory is
		// nobody's message.
		var sm sessionMessage
		found := false
		if id != "" && !strings.ContainsAny(id, "/\\") && !strings.HasPrefix(id, ".") {
			sm, found = e.findInSession(members, id)
		}
		if !found {
			g.add(GapNotFound, "no agent of this session holds it", id)
			continue
		}
		p, ok, err := e.provenanceOf(sm.owner, sm.box, id, sm.header)
		switch {
		case err != nil:
			return out, err
		case !ok:
			g.add(GapUnverified, "sent without corex, so it is not read", id)
		case !inSession(p, key):
			g.add(GapOtherSession, "sent from or to another session, so it is not read", id)
		default:
			authorized = append(authorized, sm.header)
		}
	}
	read, missing := e.readBodies(ctx, lead.Handle, agents, authorized, true)
	out.Messages = read
	if len(missing) > 0 {
		g.add(GapNotFound, "amq could not read these", missing...)
	}
	out.CoverageGaps = g.list()
	return out, nil
}

type sessionMessage struct {
	owner  core.Handle
	box    amq.Box
	header amq.Header
}

// findInSession finds message id's header in a mailbox of members: a copy
// received (read or not) or sent.
func (e Env) findInSession(members []agent, id string) (sessionMessage, bool) {
	for _, r := range members {
		for _, box := range []amq.Box{amq.BoxUnread, amq.BoxDrained, amq.BoxSent} {
			if h, err := amq.ReadHeader(e.Paths.Root(), string(r.Handle), box, id); err == nil {
				return sessionMessage{owner: r.Handle, box: box, header: h}, true
			}
		}
	}
	return sessionMessage{}, false
}
