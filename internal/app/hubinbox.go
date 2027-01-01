package app

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/fault"
	"github.com/loaful/corex/internal/store"
)

// A Hub's inbox (store.AppendHubInbox) keeps what its Epics told the
// Operator whether or not a personal agent was live to hear it: each
// hand-back as it is recorded (noteHandBackInHub), and each wait on the user
// and lead departure the session's watcher sees (noteAttentionInHub). A new
// entry rings the personal agent that owns the Epic, else is shown on the
// user's desktop and waits (ringHub). The Operator reads it with `hub inbox`,
// from anywhere, Rex down included (ReadHubInbox).

// epicHub is the Hub the Epic session belongs to: the one its lifecycle
// records, else the Hub of a link to it; "" for an Epic of no Hub.
func (e Env) epicHub(session string) (core.HubKey, error) {
	lc, ok, err := e.Store.EpicLifecycle(session)
	if err != nil {
		return "", err
	}
	if ok && lc.Hub != "" {
		return lc.Hub, nil
	}
	return e.linkedHub(session)
}

// linkedHub is the Hub of a link to the Epic session, "" for none.
func (e Env) linkedHub(session string) (core.HubKey, error) {
	links, err := e.linksToEpic(session)
	if err != nil {
		return "", err
	}
	if i := slices.IndexFunc(links, func(l core.Link) bool { return l.Hub != "" }); i >= 0 {
		return links[i].Hub, nil
	}
	return "", nil
}

// noteHandBackInHub keeps the Epic session's stored hand-back in its Hub's
// inbox, once: the report on disk, as the lifecycle lists it, whether or
// not a later one is listed (listed before it is stored, it may never be).
// A run that failed to keep it is made good by the next hand-back run,
// which keeps it before anything can replace it. The caller holds
// LockEpicLifecycle.
//
// Only a failure to write the inbox is its error: a hand-back or lifecycle
// it cannot read is the hand-back record's to report (recordHandBack reads
// both and says what stays), and leaves nothing to keep.
//
// kept is the entry, new or kept before, for the caller to ring (ringHub);
// nil when there is nothing to keep or no Hub to keep it in.
func (e Env) noteHandBackInHub(ctx context.Context, session string) (kept *store.HubInboxEntry, err error) {
	stored, ok, err := e.Store.HandBack(session)
	if err != nil || !ok {
		return nil, nil
	}
	lc, ok, err := e.Store.EpicLifecycle(session)
	if err != nil || !ok {
		return nil, nil
	}
	h := numbered(stored)
	i := slices.IndexFunc(lc.HandBacks, func(r store.HandBackRef) bool { return r.Seq == h.Seq && r.Digest == h.Digest })
	if i < 0 {
		return nil, nil
	}
	return e.noteHandBackRefInHub(ctx, session, lc.Hub, lc.HandBacks[i], stored.Body)
}

// noteHandBackRefInHub idempotently appends ref to session's Hub inbox (using
// hub when already loaded from lifecycle, else resolving from links), with
// body, the report's text: the entry keeps it whole after a later hand-back
// replaces the Epic's stored one. It returns the entry; nil with no Hub. The
// caller holds LockEpicLifecycle.
func (e Env) noteHandBackRefInHub(ctx context.Context, session string, hub core.HubKey, ref store.HandBackRef, body string) (*store.HubInboxEntry, error) {
	if hub == "" {
		// hub is the lifecycle's, as the caller read it: only a link is left.
		var err error
		if hub, err = e.linkedHub(session); err != nil {
			return nil, err
		}
	}
	if hub == "" {
		return nil, nil
	}
	x, _, err := e.Store.AppendHubInbox(ctx, hub.Dir(), store.HubInboxEntry{
		Epic: session, HubKey: hub, Kind: store.InboxHandBack, HandBackSeq: ref.Seq, Digest: ref.Digest, Body: body, By: ref.By, At: ref.At,
		GrantRevision: ref.GrantRevision, GrantSHA256: ref.GrantSHA256,
		DedupeKey: "handback:" + session + "#" + strconv.Itoa(ref.Seq),
	}, e.Now())
	if err != nil {
		return nil, fmt.Errorf("keep hand-back %d in the Hub's inbox: %w", ref.Seq, err)
	}
	// Recorded again on a replay: an occurrence recorded once opens nothing
	// new, and what an earlier attempt left unpublished goes out.
	e.noteHandBackIntervention(ctx, session, ref, &x, e.Now())
	return &x, nil
}

// Attention events the Hub's inbox keeps, once each: a member of an Epic
// waiting on the user (its attention marks waiting_on_the_human, which a
// block held for core.StuckFor sets), the Epic's lead departing other
// than by retirement or close, lead flares (lead_flag_*), guard refusals,
// repeated forced stops (stop_thrash, advisory), the lead's fresh stall,
// turn error, and turn limit, the session watcher giving up, and an Epic
// that stands still (standstill.go).
const (
	attentionWaiting     = "waiting_on_the_human"
	attentionLeadLeft    = "lead_departed"
	attentionGuardDenied = "guard_denied"
	attentionStopThrash  = "stop_thrash"
	attentionLeadStalled = "lead_stalled"
	attentionLeadError   = "lead_turn_error"
	attentionLeadLimit   = "lead_turn_limit"
	attentionLeadFlagPfx = "lead_flag_"
	attentionStandsStill = "epic_stands_still"
)

// attentionDedupeKey builds the canonical Hub inbox dedupe key for an
// attention event about handle in session for occurrence key.
func attentionDedupeKey(session string, by core.Handle, event, key string) string {
	return "attention:" + event + ":" + strconv.Itoa(len(session)) + ":" + session + ":" + string(by) + "@" + key
}

// isExternalInputEntry reports whether x is an external input to session:
// an Operator message (hub send / hub reply) or an approved grant amendment.
// A hand-back is written by the lead itself and never counts as external input.
func isExternalInputEntry(x store.HubInboxEntry, session string) bool {
	if x.Epic != session {
		return false
	}
	return x.Kind == store.InboxOperator || (x.Kind == store.InboxAmendment && x.AmendState == store.AmendApproved)
}

// latestExternalInputSeq returns the highest Hub inbox Seq of an external input
// for session, or 0 when none has been recorded yet.
func latestExternalInputSeq(entries []store.HubInboxEntry, session string) int64 {
	var last int64
	for _, x := range entries {
		if isExternalInputEntry(x, session) && x.Seq > last {
			last = x.Seq
		}
	}
	return last
}

// countLeadFlagsSince counts manual lead_flag_* attention rows for session
// recorded strictly after afterSeq.
func countLeadFlagsSince(entries []store.HubInboxEntry, session string, afterSeq int64) int {
	n := 0
	for _, x := range entries {
		if x.Epic == session && x.Seq > afterSeq && x.Kind == store.InboxAttention && strings.HasPrefix(x.Subject, attentionLeadFlagPfx) {
			n++
		}
	}
	return n
}

// isEpicClosedRefusal reports whether err is the epic_closed conflict from refuseClosed.
func isEpicClosedRefusal(err error) bool {
	f, ok := fault.As(err)
	if !ok || f.Code != fault.Conflict {
		return false
	}
	reason, _ := f.Details["reason"].(string)
	return reason == "epic_closed"
}

// noteAttentionInHub keeps event about rec in the Epic's Hub inbox
// (keepAttentionInHub) and rings the Hub's personal agent for it. Callers
// hold no lock: the ring mails.
func (e Env) noteAttentionInHub(ctx context.Context, rec agent, event, key, body string) error {
	x, err := e.keepAttentionInHub(ctx, rec, event, key, body)
	if x != nil {
		e.ringHub(ctx, *x)
	}
	return err
}

// keepAttentionInHub keeps event about rec, an agent of the Epic session,
// in the Epic's Hub inbox once (key names the occurrence, so a later wait
// or a resumed lead's departure is kept again), and returns the entry kept
// for the caller to ring once it holds no lock. An Epic of no Hub keeps
// nothing.
func (e Env) keepAttentionInHub(ctx context.Context, rec agent, event, key, body string) (*store.HubInboxEntry, error) {
	hub, err := e.epicHub(rec.SessionID)
	if err != nil || hub == "" {
		return nil, err
	}
	return e.keepAttentionInHubFor(ctx, rec.SessionID, hub, rec.Handle, event, key, body)
}

// keepAttentionInHubFor appends one attention row for session in hub's inbox
// under its dedupe key. Callers resolve hub (and any close-fence checks)
// before calling it.
func (e Env) keepAttentionInHubFor(ctx context.Context, session string, hub core.HubKey, by core.Handle, event, key, body string) (*store.HubInboxEntry, error) {
	if hub == "" {
		return nil, nil
	}
	seq, err := e.latestHandBackSeq(session)
	if err != nil {
		return nil, err
	}
	x, _, err := e.Store.AppendHubInbox(ctx, hub.Dir(), store.HubInboxEntry{
		Epic: session, HubKey: hub, Kind: store.InboxAttention, Subject: event, Body: body, By: by, HandBackSeq: seq,
		DedupeKey: attentionDedupeKey(session, by, event, key),
	}, e.now())
	if err != nil {
		return nil, fmt.Errorf("keep %s of %s in the Hub's inbox: %w", event, by, err)
	}
	if err := e.noteInterventionOfAttention(ctx, session, x); err != nil {
		// The row is the record the Hub reads, and the Hub's sweep opens the
		// occurrence a row whose note failed names (recoverInterventions).
		fmt.Fprintf(Diagnostics, "%v\n", err)
	}
	return &x, nil
}

// keepFencedAttentionInHub keeps an automatic attention event about rec in the
// Epic's Hub inbox under LockEpicLifecycle, skipping closed/fenced or Hub-less
// Epics silently while failing closed on unreadable state. Callers hold no lock
// and ring the returned entry after this returns.
func (e Env) keepFencedAttentionInHub(ctx context.Context, rec agent, event, key, body string) (*store.HubInboxEntry, bool, error) {
	unlock, err := e.Store.LockEpicLifecycle(ctx)
	if err != nil {
		return nil, false, err
	}
	defer unlock()
	if err := e.refuseClosed(rec.SessionID); err != nil {
		if isEpicClosedRefusal(err) {
			return nil, false, nil
		}
		return nil, false, err
	}
	hub, err := e.epicHub(rec.SessionID)
	if err != nil || hub == "" {
		return nil, false, err
	}
	seq, err := e.latestHandBackSeq(rec.SessionID)
	if err != nil {
		return nil, false, err
	}
	x, added, err := e.Store.AppendHubInbox(ctx, hub.Dir(), store.HubInboxEntry{
		Epic: rec.SessionID, HubKey: hub, Kind: store.InboxAttention, Subject: event, Body: body, By: rec.Handle, HandBackSeq: seq,
		DedupeKey: attentionDedupeKey(rec.SessionID, rec.Handle, event, key),
	}, e.Now())
	if err != nil {
		return nil, false, fmt.Errorf("keep %s of %s in the Hub's inbox: %w", event, rec.Handle, err)
	}
	if err := e.noteInterventionOfAttention(ctx, rec.SessionID, x); err != nil {
		// The hook reports the row again; the Hub's sweep opens what a row
		// whose note failed names (recoverInterventions).
		fmt.Fprintf(Diagnostics, "%v\n", err)
	}
	return &x, added, nil
}

// epicOwner is who owns an Epic in its Hub, which is who its reports ring: a
// project, whose holder hears them (hearer), or a seat of the Hub -- a pane's
// personal agent (pane:<handle>), or a registered endpoint (channel:<id>),
// which has no Rex pane and no AMQ mailbox, and is told by the Hub's journal
// (seatRoute) -- or, for an Epic opened outside Rex for no project and never
// linked by a personal agent, nobody. A project's Handle is the personal agent
// that opened the Epic, or last took it over: while nobody holds the project
// and it has no Coordinator to look after it, that agent hears its reports.
// Owning an Epic grants nothing.
type epicOwner struct {
	Project core.Project
	Handle  core.Handle
	// Seat is the owner's seat when it is one a record names: pane:<handle>
	// for a personal agent in a pane, channel:<id> for a registered
	// endpoint. Empty for a record of an earlier version, whose owner is a
	// pane agent by its Handle (seat), and beside a project.
	Seat core.Seat
	// Since is when the record came to name the owner, zero when not
	// recorded: a handle freed and adopted afresh after it names another
	// agent.
	Since time.Time
}

func (o epicOwner) none() bool { return o.Project.IsZero() && o.Handle == "" && o.Seat == "" }

// seat is the owner's seat: the one the record names, or the pane seat of
// its handle for a record an earlier version wrote; "" for a project's
// owner, which is who holds the project, and for nobody.
func (o epicOwner) seat() core.Seat {
	if !o.Project.IsZero() {
		return ""
	}
	if o.Seat != "" {
		return o.Seat
	}
	if o.Handle != "" {
		return core.PaneSeat(o.Handle)
	}
	return ""
}

// channel reports whether owner is a channel seat: a registered endpoint of
// the Hub, which has no Rex pane and no AMQ mailbox.
func (o epicOwner) channel() bool {
	return o.Project.IsZero() && o.Seat.Kind() == "channel"
}

// is reports whether o and p are the same owner, since whenever: one project,
// whose opener is no part of it, or one seat.
func (o epicOwner) is(p epicOwner) bool {
	if !o.Project.IsZero() || !p.Project.IsZero() {
		return o.Project == p.Project
	}
	return o.seat() == p.seat()
}

// owning is who owns an Epic a opens, links, or takes over: the project it
// holds, or a itself when it has no project. An agent of a project another holds
// comes to own none.
func (a agent) owning() epicOwner {
	switch {
	case a.holds(a.Project):
		return epicOwner{Project: a.Project}
	case a.offProject() || !core.IsPersonal(a.Role):
		return epicOwner{}
	}
	return epicOwner{Handle: a.Handle, Seat: core.PaneSeat(a.Handle)}
}

// recordedOwner is the owner a record of hub that names project, handle, seat,
// and since says. A project keeps the handle beside it: the agent that opened
// the Epic or last took it over, who hears the project's reports while nobody
// holds it and no Coordinator looks after it.
func recordedOwner(hub core.HubKey, project string, handle core.Handle, seat core.Seat, since time.Time) epicOwner {
	if project != "" {
		return epicOwner{Project: core.Project{Hub: hub.Dir(), Name: project}, Handle: handle, Since: since}
	}
	return epicOwner{Handle: handle, Seat: seat, Since: since}
}

// ownerOf is who owns the Epic session in hub. One record says so: the Epic's
// lifecycle, or, while that names nobody, the link that put the Epic in hub.
// Taking the Epic over changes that record (setOwner). An Epic of a project whose
// lifecycle names no agent beside it, as one opened before the opener was written
// there was opened, takes the agent the open operation that opened it names, or,
// failing that, the link that put it in the Hub.
func (e Env) ownerOf(hub core.HubKey, session string) (epicOwner, error) {
	owner, err := e.lifecycleOwner(hub, session)
	if err != nil {
		return epicOwner{}, err
	}
	if !owner.none() && (owner.Project.IsZero() || owner.Handle != "") {
		return owner, nil
	}
	links, err := e.linksToEpic(session)
	if err != nil {
		return epicOwner{}, fmt.Errorf("the owner of %s: %w", session, err)
	}
	if owner.none() {
		for _, l := range links {
			if o := ownerOnLink(l); l.Hub == hub && !o.none() {
				return o, nil
			}
		}
		return epicOwner{}, nil
	}
	// A project, with no agent beside it in its lifecycle.
	h, at, err := e.projectOpener(hub, session)
	if err != nil {
		return epicOwner{}, err
	}
	if h == "" {
		for _, l := range links {
			if o := ownerOnLink(l); l.Hub == hub && o.Handle != "" && (o.Project.IsZero() || o.Project == owner.Project) {
				h, at = o.Handle, o.Since
				break
			}
		}
	}
	owner.Handle, owner.Since = h, at
	return owner, nil
}

// projectOpener is the personal agent that hears a project's Epic whose lifecycle
// names no agent beside the project, and since when, "" for none. Taken up since
// it was opened (OwnedAt), it is the agent of the session the record names, and
// none when that session names no agent. Never taken up, it is the one that
// opened it: the open operation under its --op-id, else the creator of the Epic's
// session policy.
func (e Env) projectOpener(hub core.HubKey, session string) (core.Handle, time.Time, error) {
	lc, ok, err := e.Store.EpicLifecycle(session)
	if err != nil || !ok {
		return "", time.Time{}, err
	}
	if !lc.OwnedAt.IsZero() {
		if lc.PersonalSessionID == "" {
			return "", time.Time{}, nil
		}
		// A Rex session can hold several personal agents: only one of the project
		// the record says took the Epic, adopted before the take, names the taker;
		// two that could are none.
		recs, err := e.agents()
		if err != nil {
			return "", time.Time{}, err
		}
		var found core.Handle
		for _, r := range recs {
			if r.SessionID != lc.PersonalSessionID || r.Project.Name != lc.Project || r.Handle == "" {
				continue
			}
			if r.Server != "" && hub.Server() != "" && r.Server != hub.Server() || !r.FirstAdoptedAt.IsZero() && r.FirstAdoptedAt.After(lc.OwnedAt) {
				continue
			}
			if found != "" && found != r.Handle {
				return "", time.Time{}, nil
			}
			found = r.Handle
		}
		return found, lc.OwnedAt, nil
	}
	ops, err := e.Store.EpicOps(store.EpicOpOpen)
	if err != nil {
		return "", time.Time{}, fmt.Errorf("the open operations of %s: %w", session, err)
	}
	var h core.Handle
	var at time.Time
	for _, op := range ops {
		if op.SessionID != session || op.PersonalHandle == "" || op.Server != "" && hub.Server() != "" && op.Server != hub.Server() {
			continue
		}
		if h == "" || op.CreatedAt.After(at) {
			h, at = op.PersonalHandle, op.CreatedAt
		}
	}
	if h != "" {
		return h, at, nil
	}
	p, has, err := e.Store.SessionPolicy(session)
	if err != nil || !has || p.CreatedBy == "" || p.CreatedBy == core.UserHandle {
		return "", time.Time{}, err
	}
	if p.Server != "" && hub.Server() != "" && p.Server != hub.Server() {
		return "", time.Time{}, nil
	}
	return p.CreatedBy, p.CreatedAt, nil
}

// lifecycleOwner is the owner the Epic session's lifecycle names, nobody when
// it names none or is another Hub's.
func (e Env) lifecycleOwner(hub core.HubKey, session string) (epicOwner, error) {
	lc, ok, err := e.Store.EpicLifecycle(session)
	if err != nil {
		return epicOwner{}, fmt.Errorf("the owner of %s: %w", session, err)
	}
	if !ok || !speaksFor(lc, hub) {
		return epicOwner{}, nil
	}
	since := lc.OwnedAt
	if since.IsZero() {
		since = lc.OpenedAt
	}
	return recordedOwner(hub, lc.Project, lc.PersonalHandle, lc.Seat, since), nil
}

// ownerOnLink is the owner l itself names, nobody when it names none.
func ownerOnLink(l core.Link) epicOwner {
	since := l.OwnedAt
	if since.IsZero() {
		since = l.CreatedAt
	}
	return recordedOwner(l.Hub, l.Project, l.PreferredPersonal, l.Seat, since)
}

// speaksFor reports whether lc's owner is the Epic's in hub: it is unless lc
// is another Hub's.
func speaksFor(lc store.EpicLifecycle, hub core.HubKey) bool {
	return lc.Hub == "" || hub == "" || lc.Hub == hub
}

// linkOwner is ownerOf for link l, read or archived (closed_links): its
// Epic's owner in l's Hub.
func (e Env) linkOwner(l core.Link) epicOwner {
	owner, err := e.lifecycleOwner(l.Hub, l.Epic.SessionID)
	if err != nil {
		fmt.Fprintf(Diagnostics, "%v\n", err)
	}
	if !owner.none() {
		return owner
	}
	return ownerOnLink(l)
}

// backfillHandBacks gives each Epic linked to hub the lifecycle entry and the
// inbox row its stored hand-back lacks, when the run that stored it died or
// failed before writing them. tracker remembers the hand-backs seen kept.
func (e Env) backfillHandBacks(ctx context.Context, hub core.HubKey, tracker *attentionRingTracker) {
	links, err := e.Store.Links()
	if err != nil {
		fmt.Fprintf(Diagnostics, "backfill the hand-backs of %s: %v\n", hub, err)
		return
	}
	for _, l := range links {
		session := l.Epic.SessionID
		at, ok, err := e.Store.HandBackAt(session)
		if err != nil || !ok || l.Hub != hub || tracker.keptHandBack(session, at) {
			continue
		}
		if err := e.backfillHandBack(ctx, session); err != nil {
			fmt.Fprintf(Diagnostics, "backfill the hand-back of %s: %v\n", session, err)
			continue
		}
		tracker.keepHandBack(session, at)
	}
}

// backfillHandBack is backfillHandBacks for one Epic, under
// LockEpicLifecycle. A close under way keeps the row itself.
func (e Env) backfillHandBack(ctx context.Context, session string) error {
	unlock, err := e.Store.LockEpicLifecycle(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	if st, err := e.epicStateOf(session); err != nil || st != epicOpen {
		return err
	}
	_, err = e.keepStoredHandBack(ctx, session)
	return err
}

// keepStoredHandBack lists session's stored hand-back in its lifecycle when a
// failure left it out, and keeps it in its Hub's inbox, each once. It returns
// the entry, nil with no hand-back or no Hub. The caller holds
// LockEpicLifecycle.
func (e Env) keepStoredHandBack(ctx context.Context, session string) (*store.HubInboxEntry, error) {
	stored, ok, err := e.Store.HandBack(session)
	if err != nil || !ok {
		return nil, err
	}
	lc, _, err := e.Store.EpicLifecycle(session)
	if err != nil {
		return nil, err
	}
	if lc.SessionID == "" {
		links, err := e.linksToEpic(session)
		if err != nil {
			return nil, err
		}
		lc = store.EpicLifecycle{SessionID: session}
		if len(links) > 0 {
			lc.Server = links[0].Epic.Server
		}
	}
	h, ref, err := e.listStoredHandBack(&lc, stored)
	if err != nil {
		return nil, err
	}
	return e.noteHandBackRefInHub(ctx, session, lc.Hub, ref, h.Body)
}

// listStoredHandBack lists stored, the Epic's hand-back on disk, in its
// lifecycle lc unless it is listed: under its own Seq, or after the latest
// when that Seq went to another report. The caller holds LockEpicLifecycle.
func (e Env) listStoredHandBack(lc *store.EpicLifecycle, stored store.HandBack) (store.HandBack, store.HandBackRef, error) {
	h := numbered(stored)
	if i := slices.IndexFunc(lc.HandBacks, func(r store.HandBackRef) bool { return r.Seq == h.Seq && r.Digest == h.Digest }); i >= 0 {
		return h, lc.HandBacks[i], nil
	}
	if latest, ok := lc.LatestHandBack(); ok && slices.ContainsFunc(lc.HandBacks, func(r store.HandBackRef) bool { return r.Seq == h.Seq }) {
		h.Seq = latest.Seq + 1
	}
	lc.NoteHandBack(h)
	if err := e.Store.PutEpicLifecycle(*lc); err != nil {
		return h, store.HandBackRef{}, fmt.Errorf("recording hand-back %d in the Epic's lifecycle failed: %w", h.Seq, err)
	}
	return h, lc.HandBacks[len(lc.HandBacks)-1], nil
}

// latestHandBackSeq is the Epic's latest hand-back's Seq, 0 for none.
func (e Env) latestHandBackSeq(session string) (int, error) {
	lc, ok, err := e.Store.EpicLifecycle(session)
	if err != nil || !ok {
		return 0, err
	}
	latest, _ := lc.LatestHandBack()
	return latest.Seq, nil
}

// deliveryContextKey names, in a message's context, the Hub inbox entry it
// delivers (its Delivery token).
const deliveryContextKey = "corex_delivery"

type deliveryContext struct {
	Token string `json:"token"`
}

func uniqueHandles(groups ...[]core.Handle) []core.Handle {
	var out []core.Handle
	for _, g := range groups {
		for _, h := range g {
			if h != "" && !slices.Contains(out, h) {
				out = append(out, h)
			}
		}
	}
	return out
}

// HubInboxRequest is what `hub inbox` asks: the entries after Since, of one
// Epic and one kind when given, at most Limit; with Wait, until one comes
// or Wait passes.
type HubInboxRequest struct {
	Hub   string
	Since int64
	Wait  time.Duration
	Epic  string
	Kind  string
	Limit int
	// Newest reads the last entries, not the first after Since.
	Newest bool
}

// HubInboxPage is a read of a Hub's inbox. NextSince is the --since that
// reads what comes after it, in the store StoreID names
// (store.PageHubInbox): a page of another StoreID numbers other entries,
// and is read from --since 0.
type HubInboxPage struct {
	Hub       string       `json:"hub"`
	StoreID   string       `json:"store_id"`
	Items     []InboxEntry `json:"items"`
	NextSince int64        `json:"next_since"`
	Truncated bool         `json:"truncated"`
}

// hubInboxPoll is how often `hub inbox --wait` reads the inbox again.
const hubInboxPoll = 200 * time.Millisecond

// ReadHubInbox reads, for the Operator (ResolveOperator), the inbox of the
// Hub in its cockpit's scope (cockpitScope: a personal agent's own Hub,
// else --hub or the default Hub). An --epic must be an Epic of that Hub. It
// reads the inbox's files alone, so it works with Rex down, and holds no lock
// while it waits: with r.Wait it reads again, the store's id included, until
// an entry comes or the wait ends.
func (e Env) ReadHubInbox(ctx context.Context, getenv func(string) string, r HubInboxRequest) (HubInboxPage, error) {
	op, err := e.ResolveOperator(getenv)
	if err != nil {
		return HubInboxPage{}, err
	}
	scope, err := e.cockpitScope(op, CockpitViewRequest{Hub: r.Hub})
	if err != nil {
		return HubInboxPage{}, err
	}
	if scope.hubDir == "" {
		return HubInboxPage{}, fmt.Errorf("%w: an inbox is a Hub's, and %s is of no Hub", ErrUsage, cockpitWhose(scope))
	}
	if r.Epic != "" {
		if ok, err := e.epicInScope(scope, r.Epic); err != nil {
			return HubInboxPage{}, err
		} else if !ok {
			return HubInboxPage{}, refused(fmt.Sprintf("the inbox of %s reading %s", cockpitWhose(scope), r.Epic), core.Decision{Reason: core.ReasonNotLinked})
		}
	}
	page := HubInboxPage{Hub: scope.hubDir, Items: []InboxEntry{}, NextSince: r.Since}
	start := time.Now()
	deadline, waiting := start.Add(r.Wait), false
	for {
		read, err := e.Store.PageHubInbox(ctx, scope.hubDir, store.HubInboxQuery{Since: r.Since, Epic: r.Epic, Kind: r.Kind, Limit: r.Limit, Newest: r.Newest})
		if err != nil {
			if waiting {
				e.progress("the wait for the Hub inbox failed after %s", time.Since(start).Round(time.Second))
			}
			return page, err
		}
		page.StoreID = read.StoreID
		if n := len(read.Items); n > 0 {
			page.Items, page.NextSince, page.Truncated = showEntries(read.Items), read.Items[n-1].Seq, read.Truncated
		}
		if len(page.Items) > 0 || r.Wait <= 0 || !time.Now().Before(deadline) {
			return e.inboxWaitEnded(page, waiting, start), nil
		}
		if !waiting {
			waiting = true
			e.progress("waiting up to %s for the Hub inbox after seq %d", r.Wait, r.Since)
		}
		select {
		case <-ctx.Done():
			return e.inboxWaitEnded(page, waiting, start), nil
		case <-time.After(hubInboxPoll):
		}
	}
}

// inboxWaitEnded reports how a wait for the Hub inbox ended, once, when
// there was one, and returns page.
func (e Env) inboxWaitEnded(page HubInboxPage, waited bool, start time.Time) HubInboxPage {
	switch {
	case !waited:
	case len(page.Items) > 0:
		e.progress("the Hub inbox has %d new entries", len(page.Items))
	default:
		e.progress("no new Hub inbox entry after %s", time.Since(start).Round(time.Second))
	}
	return page
}

// epicInScope reports whether the Epic session is one of the Hub scope
// reads: linked to it (cockpitScope.matches), or, once its links are gone
// with its close, of that Hub by its lifecycle.
func (e Env) epicInScope(scope cockpitScope, session string) (bool, error) {
	links, err := e.linksToEpic(session)
	if err != nil {
		return false, err
	}
	if slices.ContainsFunc(links, func(l core.Link) bool { return scope.matches(e, l) }) {
		return true, nil
	}
	hub, err := e.epicHub(session)
	return hub != "" && hub.Dir() == scope.hubDir, err
}
