package app

import (
	"cmp"
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/fault"
	"github.com/loaful/corex/internal/store"
)

// A message to a desk (`desk send`) is an entry of the Hub's inbox that is of
// no Epic (store.InboxMessage). It names the desk, not an agent, and goes the
// way an Epic's report goes: it rings the holder of the moment, or is shown on
// the desktop once and waits for the next one (carryRing). `hub reply <seq>`
// answers it, with another message, to the desk or the agent that sent it.
// Its key names no Rex server, as a notice's (noticeHub), so one written
// outside Rex reaches the desk too.

// DeskSendRequest is a message to the desk Desk of a Hub: Body in the sender's
// words, Asked in the user's, when there are any. OpID names it, so a retry
// sends it once.
type DeskSendRequest struct {
	Hub   string
	Desk  string
	Body  string
	Asked string
	OpID  string
	// NoOpen: the desk is only told, so nobody is opened for it.
	NoOpen bool
	DryRun bool
}

// DeskSendResult is what was kept, who is there to hear it (nobody while
// Desk.Holder is nil), and whether the project has a Coordinator, who is opened
// for a message nobody hears.
type DeskSendResult struct {
	Hub  string   `json:"hub"`
	Seq  int64    `json:"seq,omitempty"`
	Desk DeskSeat `json:"project"`
	// Coordinator says what came of opening one, and why when nothing did.
	Coordinator CoordinatorView `json:"coordinator"`
	// Shown: nobody could hear it, and the user's desktop showed it.
	Shown    bool `json:"shown"`
	Replayed bool `json:"replayed,omitempty"`
	DryRun   bool `json:"dry_run,omitempty"`
}

// messageKey is the dedupe key of the message op id names.
func messageKey(opID string) string { return "message:" + opID }

// messageOwner is who a message is for: the desk or the agent it names, or
// nobody, for an answer to the user.
func messageOwner(x store.HubInboxEntry) epicOwner {
	return recordedOwner(x.HubKey, x.Desk, x.To, x.At)
}

// messageHearer is messageOwner for a ring. An answer to an agent is for the
// one that sent the message it answers, or took its result over, so that time
// bounds it: an agent that took the handle since, even as the answer was being
// kept, is another. Without that message nobody is known to have asked.
func (e Env) messageHearer(x store.HubInboxEntry) (epicOwner, error) {
	to := messageOwner(x)
	if to.Handle == "" {
		return to, nil
	}
	if t, ok, err := e.Store.TaskTaker(x.HubKey.Dir(), x.InReplyTo); err != nil {
		return epicOwner{}, err
	} else if ok && t.Handle == to.Handle {
		to.Since = t.At
		return to, nil
	}
	asked, ok, err := e.Store.HubInboxBySeq(x.HubKey.Dir(), x.InReplyTo)
	if err != nil {
		return epicOwner{}, err
	}
	if !ok || asked.By != to.Handle {
		return epicOwner{}, fmt.Errorf("inbox entry %d answers %s, and entry %d is no message of it", x.Seq, to.Handle, x.InReplyTo)
	}
	to.Since = asked.At
	return to, nil
}

// SendToDesk keeps r in the Hub's inbox and rings the desk's holder for it. An
// agent may write to every desk but the one it holds.
func (e Env) SendToDesk(ctx context.Context, op Operator, r DeskSendRequest) (DeskSendResult, error) {
	if err := ValidOpID(r.OpID); err != nil {
		return DeskSendResult{}, err
	}
	if strings.TrimSpace(r.Body) == "" {
		return DeskSendResult{}, fmt.Errorf("%w: a message to a project needs a body", ErrUsage)
	}
	scope, err := e.cockpitScope(op, CockpitViewRequest{Hub: r.Hub})
	if err != nil {
		return DeskSendResult{}, err
	}
	if scope.hubDir == "" {
		return DeskSendResult{}, noHubForDesk()
	}
	d, found, err := deskNamed(scope.hubDir, r.Desk)
	if err != nil {
		return DeskSendResult{}, fmt.Errorf("find the project %s: %w", r.Desk, err)
	}
	if !found {
		d = core.Desk{Hub: scope.hubDir, Name: r.Desk}
	}
	x := store.HubInboxEntry{Desk: d.Name, Body: r.Body, Asked: r.Asked, NoOpen: r.NoOpen, By: op.By()}
	sent, replayed, err := e.sentBefore(scope.hubDir, x, r.OpID)
	if err != nil {
		return DeskSendResult{}, err
	}
	if !found && !replayed {
		// A retry finds what it sent, the folder gone since or not.
		return DeskSendResult{}, noSuchDesk(scope.hubDir, r.Desk)
	}
	if op.Personal() {
		if op.Agent.holds(d) {
			return DeskSendResult{}, refusal(fault.Conflict, "own_project", "%s holds the project %s: a message to it would ring its sender", op.Agent.Handle, d.Name).With("project", d.Name)
		}
		x.FromDesk = op.Agent.owning().Desk.Name
	}
	res := DeskSendResult{Hub: scope.hubDir, Seq: sent.Seq, Replayed: replayed, DryRun: r.DryRun}
	a, stands, err := e.appointed(d)
	if err != nil {
		return res, err
	}
	if r.DryRun {
		o, _, err := e.Store.DeskOpening(d)
		if err != nil {
			return res, err
		}
		if res.Desk, err = e.seatOf(ctx, d); err == nil {
			res.Coordinator = viewCoordinator(stands, res.Desk, o, false)
		}
		return res, err
	}
	kept, o, replayed, err := e.keepMessage(ctx, scope.hubDir, x, r.OpID)
	if err != nil {
		return res, err
	}
	res.Seq, res.Shown, res.Replayed = kept.Seq, o.Shown, replayed
	// Whether the project has a Coordinator is said as it is once the message is
	// kept: an end meanwhile sent back only what it found.
	if a, stands, err = e.appointed(d); err != nil {
		return res, err
	}
	if stands && !kept.NoOpen && !o.Opening {
		// Somebody hears it, and the keeper sees whether they take it up.
		e.startDeskKeeper(ctx, d.Hub)
	}
	res.Coordinator, res.Desk, err = e.coordinatorFor(ctx, d, kept, a, stands)
	if o.Opening {
		// Somebody came and hears it, or nobody did and the desktop shows it.
		again, err := e.ringEntry(ctx, kept, false)
		if err != nil {
			fmt.Fprintf(Diagnostics, "ring for the message hub:%d: %v\n", kept.Seq, err)
		}
		res.Shown = again.Shown
	}
	return res, err
}

// answerMessage keeps r, the answer of op to the message got of the Hub
// directory dir, and rings whoever asked (asker). To a task an open Epic is for
// it is only a word on the way: the Epic's close settles that.
func (e Env) answerMessage(ctx context.Context, op Operator, dir string, got store.HubInboxEntry, r HubSendRequest) (HubSendResult, error) {
	res := HubSendResult{Hub: dir, InReplyTo: got.Seq, DryRun: r.DryRun}
	to, err := e.asker(got)
	if err != nil {
		return res, err
	}
	x := store.HubInboxEntry{Desk: to.Desk.Name, To: to.Handle, Body: r.Body, InReplyTo: got.Seq, By: op.By()}
	if op.Personal() {
		if err := e.refuseOffDesk(*op.Agent, "answers no message"); err != nil {
			return res, err
		}
		own := op.Agent.owning()
		if to := messageOwner(got); !own.Desk.IsZero() && !to.none() && !to.is(own) {
			return res, refusal(fault.Conflict, reasonOtherDesk, "%s holds the project %s, and entry %d is for %s", op.Agent.Handle, own.Desk.Name, got.Seq, cmp.Or(got.Desk, string(got.To)))
		}
		x.FromDesk = own.Desk.Name
	}
	if x.OnTheWay, err = e.carried(dir, got.Seq); err != nil {
		return res, err
	}
	sent, replayed, err := e.sentBefore(dir, x, r.OpID)
	if err != nil {
		return res, err
	}
	if replayed {
		// It went where it went, whoever has the handle now.
		x.Desk, x.To, x.OnTheWay = sent.Desk, sent.To, sent.OnTheWay
	} else if err := e.refuseSettled(dir, got.Seq); err != nil {
		return res, err
	}
	res.Seq, res.Replayed = sent.Seq, replayed
	if !r.DryRun {
		kept, o, replayed, err := e.keepAnswer(ctx, dir, x, r.OpID)
		if err != nil {
			return res, err
		}
		x, res.Seq, res.Shown, res.Replayed = kept, kept.Seq, o.Shown, replayed
	}
	res.To, res.OnTheWay = x.To, x.OnTheWay
	if x.Desk != "" {
		res.Desk = e.seatNamed(ctx, core.Desk{Hub: dir, Name: x.Desk})
	}
	return res, nil
}

// carried reports whether an open Epic is for the task seq of the Hub directory
// dir.
func (e Env) carried(dir string, seq int64) (bool, error) {
	k, err := e.deskTasks(dir)
	t, _ := k.task(seq)
	return len(t.running()) > 0, err
}

// keepAnswer is keepMessage for the answer x. In a Hub that has or had a
// Coordinator it is kept under LockEpicLifecycle, where whether an Epic is for
// the task is asked again: none opens for it, or closes, meanwhile.
func (e Env) keepAnswer(ctx context.Context, dir string, x store.HubInboxEntry, opID string) (store.HubInboxEntry, ringOutcome, bool, error) {
	if appointments, err := e.Store.Appointments(dir); err != nil {
		return x, ringOutcome{}, false, err
	} else if len(appointments) == 0 {
		return e.keepMessage(ctx, dir, x, opID)
	}
	if err := e.ensureNoticeStore(ctx, noticeHub(dir)); err != nil {
		return x, ringOutcome{}, false, err
	}
	kept, added, err := e.lockedAppendAnswer(ctx, dir, x, opID)
	if err != nil {
		return kept, ringOutcome{}, false, err
	}
	return kept, e.ringMessage(ctx, kept), !added, nil
}

// lockedAppendAnswer is keepAnswer's change of the inbox.
func (e Env) lockedAppendAnswer(ctx context.Context, dir string, x store.HubInboxEntry, opID string) (store.HubInboxEntry, bool, error) {
	unlock, err := e.Store.LockEpicLifecycle(ctx)
	if err != nil {
		return x, false, err
	}
	defer unlock()
	if x.OnTheWay, err = e.carried(dir, x.InReplyTo); err != nil {
		return x, false, err
	}
	if _, replayed, err := e.sentBefore(dir, x, opID); err != nil {
		return x, false, err
	} else if !replayed {
		if err := e.refuseSettled(dir, x.InReplyTo); err != nil {
			return x, false, err
		}
	}
	return e.appendMessage(ctx, dir, x, opID)
}

// sentBefore is the message the op id already sent, found false for none or
// for no op id; one that is not x is refused (sameMessage).
func (e Env) sentBefore(dir string, x store.HubInboxEntry, opID string) (kept store.HubInboxEntry, found bool, err error) {
	if opID == "" {
		return kept, false, nil
	}
	if kept, found, err = e.Store.HubInboxByKey(dir, messageKey(opID)); err != nil || !found {
		return store.HubInboxEntry{}, false, err
	}
	return kept, true, sameMessage(kept, x, opID)
}

// sameMessage refuses an op id that sent kept and now names x, another
// message. Whom an answer goes to is no part of it: that follows from the
// message it answers.
func sameMessage(kept, x store.HubInboxEntry, opID string) error {
	if kept.Kind != store.InboxMessage || kept.InReplyTo != x.InReplyTo || kept.Body != x.Body || kept.Asked != x.Asked || kept.NoOpen != x.NoOpen || x.InReplyTo == 0 && kept.Desk != x.Desk {
		return refusal(fault.Conflict, "op_id_reused", "--op-id %q already sent another message (inbox entry %d)", opID, kept.Seq)
	}
	return nil
}

// keepMessage keeps x, a message of the Hub directory dir, once per op id, and
// carries its ring on: a repeat finds the entry, and rings only what is still
// owed. An op id that sent another message is refused.
func (e Env) keepMessage(ctx context.Context, dir string, x store.HubInboxEntry, opID string) (store.HubInboxEntry, ringOutcome, bool, error) {
	if err := e.ensureNoticeStore(ctx, noticeHub(dir)); err != nil {
		return x, ringOutcome{}, false, err
	}
	kept, added, err := e.appendMessage(ctx, dir, x, opID)
	if err != nil {
		return kept, ringOutcome{}, false, err
	}
	return kept, e.ringMessage(ctx, kept), !added, nil
}

// appendMessage is keepMessage's change of the inbox; added is false for a
// repeat.
func (e Env) appendMessage(ctx context.Context, dir string, x store.HubInboxEntry, opID string) (kept store.HubInboxEntry, added bool, err error) {
	name := opID
	if name == "" {
		if name, err = newToken(); err != nil {
			return x, false, err
		}
	}
	x.HubKey, x.Kind, x.Subject, x.DedupeKey = noticeHub(dir), store.InboxMessage, oneLine(summaryLine(x.Body), notifySummaryMax), messageKey(name)
	kept, added, err = e.Store.AppendHubInbox(ctx, dir, x, e.Now())
	if err != nil {
		return x, false, fmt.Errorf("keep the message in the inbox of %s: %w", dir, err)
	}
	if !added {
		err = sameMessage(kept, x, opID)
	}
	return kept, added, err
}

// ringMessage carries on the ring of kept, a message in the inbox.
func (e Env) ringMessage(ctx context.Context, kept store.HubInboxEntry) ringOutcome {
	o, err := e.ringFresh(ctx, kept)
	if err != nil {
		// The inbox holds the message, and a sweep rings it.
		fmt.Fprintf(Diagnostics, "ring for the message hub:%d: %v\n", kept.Seq, err)
	}
	return o
}

// DeskMessage is a message to a desk that nothing has answered. Asked, the
// user's own words, is for the Coordinator of a project that has one, and Epics
// are the open ones it is carried by.
type DeskMessage struct {
	Seq      int64       `json:"seq"`
	At       time.Time   `json:"at"`
	By       core.Handle `json:"by"`
	FromDesk string      `json:"from_project,omitempty"`
	Subject  string      `json:"subject"`
	Asked    string      `json:"asked,omitempty"`
	Epics    []string    `json:"epics,omitempty"`
}

// line is m in the start notice of its desk's holder. The subject is the
// sender's words, quoted.
func (m DeskMessage) line() string {
	from := string(m.By)
	if m.FromDesk != "" {
		from += " of the project " + m.FromDesk
	}
	line := fmt.Sprintf("hub:%d from %s: %s", m.Seq, from, strconv.Quote(m.Subject))
	if m.Asked != "" {
		line += "; the user's words: " + strconv.Quote(oneLine(m.Asked, notifySummaryMax))
	}
	if len(m.Epics) > 0 {
		line += "; its Epic is open: " + strings.Join(m.Epics, ", ")
	}
	return line
}

// openMessages is the messages to the desks of the Hub directory dir that
// nothing has answered, by desk, the oldest first. An answer asks for none.
func (e Env) openMessages(dir string) (map[string][]DeskMessage, error) {
	k, err := e.deskTasks(dir)
	if err != nil {
		return nil, err
	}
	out := map[string][]DeskMessage{}
	for _, t := range k.tasks {
		if t.Answer != 0 {
			continue
		}
		m := t.view()
		if k.appointments[t.Desk].Stands() {
			m.Asked = t.Asked
		}
		out[t.Desk] = append(out[t.Desk], m)
	}
	return out, nil
}
