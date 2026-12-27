package app

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/fault"
	"github.com/loaful/corex/internal/fsutil"
	"github.com/loaful/corex/internal/store"
)

// `hub notify` is how a program of the user's outside Rex (an Inbox entry, a
// Timer tick) tells the user of an event: it keeps the event in the Hub's
// inbox as a notice, a row of no Epic, and shows it on the desktop. It rings
// no agent, asks no Rex, and starts nothing; any personal agent of the Hub
// reads the row with `hub inbox`.

// NotifyRequest is a hub notify call as given: --ref, --event-id, and
// the optional --hub and --summary.
type NotifyRequest struct {
	Ref, EventID, Hub, Summary string
}

// Notify is a NotifyRequest that ParseNotify accepted.
type Notify struct {
	ref, eventID string
	hub          string // symlink-resolved; "" for the default Hub
	summary      string // single-line and capped
}

// Limits on what a producer passes through: ids short enough for a subject
// line, and a summary that stays a hint, never a channel for whole messages.
const (
	notifyIDMax      = 256
	notifySummaryMax = 280
)

// ParseNotify checks r: --ref is inbox:<id>, timer:<id>, or
// feed:<source>:<cursor> (core.CheckProducerRef), --event-id is non-empty
// and at most 256 bytes of UTF-8 without control characters, and --hub a
// directory that exists. The summary is made one line and capped. Every
// refusal is ErrUsage.
func ParseNotify(r NotifyRequest) (Notify, error) {
	if err := core.CheckProducerRef(r.Ref); err != nil {
		return Notify{}, fmt.Errorf("%w: --ref %q %v", ErrUsage, r.Ref, err)
	}
	if err := checkNotifyID(r.EventID); err != nil {
		return Notify{}, fmt.Errorf("%w: --event-id %s", ErrUsage, err)
	}
	n := Notify{ref: r.Ref, eventID: r.EventID, summary: oneLine(r.Summary, notifySummaryMax)}
	if r.Hub != "" {
		hub, err := fsutil.ResolvePath(r.Hub)
		if err != nil {
			return Notify{}, fmt.Errorf("%w: --hub: %v", ErrUsage, err)
		}
		n.hub = hub
	}
	return n, nil
}

func checkNotifyID(v string) error {
	switch {
	case v == "":
		return errors.New("is required")
	case len(v) > notifyIDMax:
		return fmt.Errorf("is longer than %d bytes", notifyIDMax)
	case !utf8.ValidString(v):
		return errors.New("is not UTF-8")
	case strings.ContainsFunc(v, unicode.IsControl):
		return fmt.Errorf("holds a control character: %q", v)
	}
	return nil
}

// oneLine is s with every control character (newlines included) a space,
// invalid UTF-8 dropped, and cut to max bytes on a rune boundary.
func oneLine(s string, max int) string {
	s = strings.ToValidUTF8(s, "")
	s = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, s)
	s = strings.TrimSpace(s)
	if len(s) <= max {
		return s
	}
	cut := max
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut]
}

// Statuses of a NotifyResult.
const (
	// NotifyKept: the event is in the Hub's inbox.
	NotifyKept = "kept"
	// NotifyNotified: a version up to v1.7.0 rang an agent for the event, and
	// the inbox does not hold it.
	NotifyNotified = "notified"
)

// NotifyResult is what hub notify did, printed as JSON. Deduped is set when
// the event was told before and no row was added now; Shown when the desktop
// showed it, now or before (false while the notice is owed: a sweep of the
// Hub, or a repeat of the event, shows it).
type NotifyResult struct {
	Status  string `json:"status"`
	Hub     string `json:"hub"`
	Seq     int64  `json:"seq,omitempty"`
	Shown   bool   `json:"shown"`
	Ref     string `json:"ref"`
	EventID string `json:"event_id"`
	Deduped bool   `json:"deduped,omitempty"`
	// DryRun marks a preview: nothing was kept or shown.
	DryRun bool `json:"dry_run,omitempty"`
}

// noticeHub is the key of the entries of no Epic of the Hub directory dir, its
// notices and messages: it names no Rex server, since whoever wrote one may
// know none, so every Hub of dir sweeps them (sweepHub) and each is told once.
func noticeHub(dir string) core.HubKey { return core.NewHubKey("", dir) }

// ensureNoticeStore makes the ring store of hub, a noticeHub, before an entry
// is written: a run that dies once the row is written leaves one a sweep finds.
func (e Env) ensureNoticeStore(ctx context.Context, hub core.HubKey) error {
	_, ok, err := e.Store.HubRingMeta(hub)
	if err != nil || ok {
		return err
	}
	_, err = e.createRingStore(ctx, hub)
	return err
}

// noticeKey is the dedupe key of the notice of event id.
func noticeKey(id string) string { return "notice:" + id }

// NotifyHub keeps n's event in the inbox of its Hub, once per event id, and
// shows it on the desktop. A repeat adds no row, and shows the event only
// while its notice is owed; the id with another ref is refused. An event an
// older version told is a repeat too, whatever Hub or agent it named. With no
// Hub configured and none given it fails.
func (e Env) NotifyHub(ctx context.Context, n Notify) (NotifyResult, error) {
	res, done, err := e.priorNotify(n)
	if err != nil || done {
		return res, err
	}
	hub := noticeHub(res.Hub)
	if err := e.ensureNoticeStore(ctx, hub); err != nil {
		return res, err
	}
	x, added, err := e.Store.AppendHubInbox(ctx, res.Hub, store.HubInboxEntry{HubKey: hub, Kind: store.InboxNotice,
		Subject: n.ref, Body: n.summary, DedupeKey: noticeKey(n.eventID)}, e.Now())
	if err != nil {
		return res, fmt.Errorf("keep the event in the inbox of %s: %w", res.Hub, err)
	}
	if x.Subject != n.ref {
		return res, eventReused(n, x.Subject)
	}
	res.Seq, res.Deduped = x.Seq, !added
	o, err := e.ringEntry(ctx, x, true)
	if err != nil {
		// The inbox holds the event, and its notice stays owed.
		fmt.Fprintf(Diagnostics, "hub notify %s: %v\n", n.eventID, err)
	}
	res.Shown = o.Shown
	return res, nil
}

// PreviewNotify is what NotifyHub would do, with nothing kept or shown.
func (e Env) PreviewNotify(n Notify) (NotifyResult, error) {
	res, _, err := e.priorNotify(n)
	res.DryRun = true
	return res, err
}

// priorNotify resolves n's Hub and finds what was told of its event before,
// writing nothing. done says nothing is left to do: an older version told it.
func (e Env) priorNotify(n Notify) (res NotifyResult, done bool, err error) {
	if n.eventID == "" {
		return res, false, fmt.Errorf("%w: a notification needs ParseNotify", ErrUsage)
	}
	res = NotifyResult{Status: NotifyKept, Hub: n.hub, Ref: n.ref, EventID: n.eventID}
	if res.Hub == "" {
		if res.Hub, err = e.defaultHubDir(); err != nil {
			return res, false, err
		}
	}
	if res.Hub == "" {
		return res, false, fault.New(fault.FailedPrecondition, "no Hub is configured, so nothing can keep the event").
			With("reason", "no_hub").WithNext("corex hub add <dir>")
	}
	prior, ok, err := e.Store.Notification(n.eventID)
	if err != nil {
		return res, false, err
	}
	if ok {
		if prior.Ref != n.ref {
			return res, false, eventReused(n, prior.Ref)
		}
		res.Status, res.Deduped = NotifyNotified, true
		return res, true, nil
	}
	x, ok, err := e.Store.HubInboxByKey(res.Hub, noticeKey(n.eventID))
	if err != nil {
		return res, false, err
	}
	if ok {
		if x.Subject != n.ref {
			return res, false, eventReused(n, x.Subject)
		}
		res.Seq, res.Deduped = x.Seq, true
		r, _, err := e.Store.HubRing(x.HubKey, x.Seq, x.DedupeKey)
		if err != nil {
			return res, false, err
		}
		res.Shown = !r.ShownAt.IsZero()
	}
	return res, false, nil
}

// eventReused refuses n, whose event id was told for ref.
func eventReused(n Notify, ref string) error {
	return refusal(fault.Conflict, "event_id_reused", "event id %q already told %s; a repeat names the same ref", n.eventID, ref)
}
