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
// entry rings the Epic's own personal agent, else the Hub's personal agent
// the user spoke to last (ringHub). The Operator reads it with `hub inbox`, from anywhere, Rex down included
// (ReadHubInbox).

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
	return &x, nil
}

// Attention events the Hub's inbox keeps, once each: a member of an Epic
// waiting on the user (its attention marks waiting_on_the_human, which a
// block held for core.StuckFor sets), the Epic's lead departing other
// than by retirement or close, lead flares (lead_flag_*), guard refusals,
// repeated forced stops (stop_thrash, advisory), the lead's fresh stall,
// turn error, and turn limit, and the session watcher giving up.
const (
	attentionWaiting     = "waiting_on_the_human"
	attentionLeadLeft    = "lead_departed"
	attentionGuardDenied = "guard_denied"
	attentionStopThrash  = "stop_thrash"
	attentionLeadStalled = "lead_stalled"
	attentionLeadError   = "lead_turn_error"
	attentionLeadLimit   = "lead_turn_limit"
	attentionLeadFlagPfx = "lead_flag_"
	// attentionWatcherStopped: the session watcher gave up (watchGiveUp).
	attentionWatcherStopped = "watcher_stopped"
)

// attentionDedupeKey builds the canonical Hub inbox dedupe key for an
// attention event about handle in session for occurrence key.
func attentionDedupeKey(session string, by core.Handle, event, key string) string {
	return "attention:" + event + ":" + strconv.Itoa(len(session)) + ":" + session + ":" + string(by) + "@" + key
}

// hubInboxEventID is the notification event id ringHub uses for entry x.
func hubInboxEventID(x store.HubInboxEntry) string {
	return "hub-inbox:" + x.DedupeKey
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
	return &x, added, nil
}

// ringSilent is ringHubStatus's status for an entry the Hub's bell keeps
// silent (rings): nothing is sent, and nothing is left to retry.
const ringSilent = "silent"

// ringHubStatus rings a personal agent of x's Hub, when the Hub's bell rings
// for x (rings), and returns the NotifyResult and error for callers that
// track delivery retries.
func (e Env) ringHubStatus(ctx context.Context, x store.HubInboxEntry) (NotifyResult, error) {
	if x.HubKey == "" || x.Seq == 0 {
		return NotifyResult{}, nil
	}
	if !e.rings(x) {
		return NotifyResult{Status: ringSilent}, nil
	}
	n := Notify{ref: "hub:" + strconv.FormatInt(x.Seq, 10), eventID: hubInboxEventID(x), hub: x.HubKey.Dir(), hubKey: x.HubKey, own: true,
		summary: oneLine(x.Kind+" "+x.Subject+" from "+x.Epic, notifySummaryMax), source: core.SourceEpic}
	if x.Kind == store.InboxAmendment {
		// Only a proposal rings: the Operator who proposed it is its principal.
		n.source = core.SourceOperator
	}
	n.prefer, n.preferSince = e.epicOwner(x)
	return e.NotifyPersonal(ctx, n)
}

// ringHub rings a personal agent of x's Hub that x, an entry of its inbox,
// is there, when the Hub's bell rings for x (rings): the Epic's own
// (epicOwner) while it is live, else the one the user spoke to last. It rings once per entry (the notification is recorded
// under the entry's dedupe key, so a retry rings again only when the first
// ring went unrecorded, and answers from the record even when the owner
// left since). With no live personal agent nothing rings; the inbox keeps
// the entry. A failure is reported, never returned: the entry is kept.
func (e Env) ringHub(ctx context.Context, x store.HubInboxEntry) {
	if x.HubKey == "" || x.Seq == 0 {
		return
	}
	if _, err := e.ringHubStatus(ctx, x); err != nil {
		fmt.Fprintf(Diagnostics, "ring the Hub's personal agent for inbox entry %d: %v\n", x.Seq, err)
	}
}

// epicOwner is the personal agent that owns x's Epic: the one that opened
// it (its lifecycle's personal_handle), else the one whose link put the
// Epic in x's Hub (the link's preferred_personal); "" for an Epic opened
// outside Rex and never linked by a personal agent. since is when that
// record was made (the Epic's opening, the link's creation; zero when not
// recorded): a handle freed and adopted afresh after it names another
// agent (preferredTarget). It orders who hears a doorbell and grants
// nothing. A store it cannot read is reported and leaves the doorbell to
// the Hub's most recent personal agent.
func (e Env) epicOwner(x store.HubInboxEntry) (owner core.Handle, since time.Time) {
	lc, ok, err := e.Store.EpicLifecycle(x.Epic)
	if err != nil {
		fmt.Fprintf(Diagnostics, "the owner of %s for inbox entry %d: %v\n", x.Epic, x.Seq, err)
		return "", time.Time{}
	}
	if ok && lc.PersonalHandle != "" {
		return lc.PersonalHandle, lc.OpenedAt
	}
	links, err := e.linksToEpic(x.Epic)
	if err != nil {
		fmt.Fprintf(Diagnostics, "the owner of %s for inbox entry %d: %v\n", x.Epic, x.Seq, err)
		return "", time.Time{}
	}
	if i := slices.IndexFunc(links, func(l core.Link) bool { return l.Hub == x.HubKey && l.PreferredPersonal != "" }); i >= 0 {
		return links[i].PreferredPersonal, links[i].CreatedAt
	}
	return "", time.Time{}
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
}

// HubInboxPage is a read of a Hub's inbox. NextSince is the --since that
// reads what comes after it.
type HubInboxPage struct {
	Hub       string                `json:"hub"`
	Items     []store.HubInboxEntry `json:"items"`
	NextSince int64                 `json:"next_since"`
	Truncated bool                  `json:"truncated"`
}

// hubInboxPoll is how often `hub inbox --wait` reads the inbox again.
const hubInboxPoll = 200 * time.Millisecond

// ReadHubInbox reads, for the Operator (ResolveOperator), the inbox of the
// Hub in its cockpit's scope (cockpitScope: a personal agent's own Hub,
// else --hub or the default Hub). An --epic must be an Epic of that Hub. It
// reads the inbox file alone, holding no lock, so it works with Rex down;
// with r.Wait it reads again until an entry comes or the wait ends.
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
	page := HubInboxPage{Hub: scope.hubDir, Items: []store.HubInboxEntry{}, NextSince: r.Since}
	start := time.Now()
	deadline, waiting := start.Add(r.Wait), false
	for {
		items, truncated, err := e.Store.QueryHubInbox(scope.hubDir, store.HubInboxQuery{Since: r.Since, Epic: r.Epic, Kind: r.Kind, Limit: r.Limit})
		if err != nil {
			if waiting {
				e.progress("the wait for the Hub inbox failed after %s", time.Since(start).Round(time.Second))
			}
			return page, err
		}
		if len(items) > 0 {
			page.Items, page.NextSince, page.Truncated = items, items[len(items)-1].Seq, truncated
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
