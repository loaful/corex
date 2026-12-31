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

// A message to a project (`project send`) is an entry of the Hub's inbox that is of
// no Epic (store.InboxMessage). It names the project, not an agent, and goes the
// way an Epic's report goes: it rings the holder of the moment, or is shown on
// the desktop once and waits for the next one (carryRing). `hub reply <seq>`
// answers it, with another message, to the project or the agent that sent it.
// Its key names no Rex server, as a notice's (noticeHub), so one written
// outside Rex reaches the project too.

// ProjectSendRequest is a message to the project Project of a Hub: Body in the sender's
// words, Asked in the user's, when there are any. OpID names it, so a retry
// sends it once.
type ProjectSendRequest struct {
	Hub     string
	Project string
	Body    string
	Asked   string
	OpID    string
	// Informs: the message only informs the project: it asks for no answer, opens
	// no Coordinator, starts no ten-minute clock, and is not listed as
	// unanswered.
	Informs bool
	DryRun  bool
}

// ProjectSendResult is what was kept, who is there to hear it (nobody while
// Project.Holder is nil), and whether the project has a Coordinator, who is opened
// for a message nobody hears.
type ProjectSendResult struct {
	Hub     string      `json:"hub"`
	Seq     int64       `json:"seq,omitempty"`
	Project ProjectSeat `json:"project"`
	// Coordinator says what came of opening one, and why when nothing did.
	Coordinator CoordinatorView `json:"coordinator"`
	// Shown: nobody could hear it, and the user's desktop showed it.
	Shown    bool `json:"shown"`
	Replayed bool `json:"replayed,omitempty"`
	DryRun   bool `json:"dry_run,omitempty"`
}

// messageKey is the dedupe key of the message op id names.
func messageKey(opID string) string { return "message:" + opID }

// messageOwner is who a message is for: the project or the agent it names, or
// nobody, for an answer to the user.
func messageOwner(x store.HubInboxEntry) epicOwner {
	return recordedOwner(x.HubKey, x.Project, x.To, x.ToSeat, x.At)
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

// SendToProject keeps r in the Hub's inbox and rings the project's holder for it. An
// agent may write to every project but the one it holds.
func (e Env) SendToProject(ctx context.Context, op Operator, r ProjectSendRequest) (ProjectSendResult, error) {
	if err := ValidOpID(r.OpID); err != nil {
		return ProjectSendResult{}, err
	}
	if r.DryRun {
		// A preview writes nothing at all: its reads of a Hub's inbox are the
		// log's own, with no store id settled and no derived index built or
		// repaired.
		e.Store = e.Store.ReadOnly()
	}
	if strings.TrimSpace(r.Body) == "" {
		return ProjectSendResult{}, fmt.Errorf("%w: a message to a project needs a body", ErrUsage)
	}
	scope, err := e.cockpitScope(op, CockpitViewRequest{Hub: r.Hub})
	if err != nil {
		return ProjectSendResult{}, err
	}
	if scope.hubDir == "" {
		return ProjectSendResult{}, noHubForProject()
	}
	d, found, err := projectNamed(scope.hubDir, r.Project)
	if err != nil {
		return ProjectSendResult{}, fmt.Errorf("find the project %s: %w", r.Project, err)
	}
	if !found {
		d = core.Project{Hub: scope.hubDir, Name: r.Project}
	}
	x := store.HubInboxEntry{Project: d.Name, Body: r.Body, Asked: r.Asked, Informs: r.Informs, By: op.By(), FromSeat: op.Seat()}
	sent, replayed, err := e.sentBefore(scope.hubDir, x, r.OpID)
	if err != nil {
		return ProjectSendResult{}, err
	}
	if !found && !replayed {
		// A retry finds what it sent, the folder gone since or not.
		return ProjectSendResult{}, noSuchProject(scope.hubDir, r.Project)
	}
	if op.Personal() {
		if op.Agent.holds(d) {
			return ProjectSendResult{}, refusal(fault.Conflict, "own_project", "%s holds the project %s: a message to it would ring its sender", op.Agent.Handle, d.Name).With("project", d.Name)
		}
		x.FromProject = op.Agent.owning().Project.Name
	}
	res := ProjectSendResult{Hub: scope.hubDir, Seq: sent.Seq, Replayed: replayed, DryRun: r.DryRun}
	a, stands, err := e.appointed(d)
	if err != nil {
		return res, err
	}
	if r.DryRun {
		o, _, err := e.Store.ProjectOpening(d)
		if err != nil {
			return res, err
		}
		if res.Project, err = e.seatOf(ctx, d); err == nil {
			res.Coordinator = viewCoordinator(stands, res.Project, o, false)
		}
		return res, err
	}
	kept, o, replayed, err := e.keepMessage(ctx, scope.hubDir, x, r.OpID, "")
	if err != nil {
		return res, err
	}
	res.Seq, res.Shown, res.Replayed = kept.Seq, o.Shown, replayed
	// Whether the project has a Coordinator is said as it is once the message is
	// kept: an end meanwhile sent back only what it found.
	if a, stands, err = e.appointed(d); err != nil {
		return res, err
	}
	if stands && !kept.Informs && !o.Opening {
		// Somebody hears it, and the keeper sees whether they take it up.
		e.startProjectKeeper(ctx, d.Hub)
	}
	res.Coordinator, res.Project, err = e.coordinatorFor(ctx, d, kept, a, stands)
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
	kind, err := replyKind(r.Kind)
	if err != nil {
		return res, err
	}
	task := isTask(got)
	if kind != "" && !task {
		return res, refusal(fault.FailedPrecondition, reasonNoTask, "entry %d is no message to a project with a Coordinator's task to answer: --kind names what a reply to one asks", got.Seq).
			WithNext(inboxNext(dir, got.Seq))
	}
	to, err := e.asker(got)
	if err != nil {
		return res, err
	}
	x := store.HubInboxEntry{Project: to.Project.Name, To: to.Handle, ToSeat: to.seat(), Body: r.Body, InReplyTo: got.Seq, By: op.By(), FromSeat: op.Seat()}
	if op.Personal() {
		if err := e.refuseOffProject(*op.Agent, "answers no message"); err != nil {
			return res, err
		}
		own := op.Agent.owning()
		if to := messageOwner(got); !own.Project.IsZero() && !to.none() && !to.is(own) {
			return res, refusal(fault.Conflict, reasonOtherProject, "%s holds the project %s, and entry %d is for %s", op.Agent.Handle, own.Project.Name, got.Seq, cmp.Or(got.Project, string(got.To)))
		}
		x.FromProject = own.Project.Name
	}
	if x.OnTheWay, x.Reply, err = e.replyForm(dir, got, kind); err != nil {
		return res, err
	}
	sent, replayed, err := e.sentBefore(dir, x, r.OpID)
	if err != nil {
		return res, err
	}
	if replayed {
		if kind != "" && !askedForm(sent, kind) {
			return res, refusal(fault.Conflict, "op_id_reused", "--op-id %q already sent a reply of another kind (inbox entry %d)", r.OpID, sent.Seq)
		}
		// It went where it went, whoever has the handle now, in the form it was kept
		// in.
		x.Project, x.To, x.ToSeat, x.OnTheWay, x.Reply = sent.Project, sent.To, sent.ToSeat, sent.OnTheWay, sent.Reply
	} else if err := e.refuseSettled(dir, got.Seq); err != nil {
		return res, err
	}
	res.Seq, res.Replayed = sent.Seq, replayed
	if !r.DryRun {
		kept, o, replayed, err := e.keepAnswer(ctx, dir, x, r.OpID, kind)
		if err != nil {
			return res, err
		}
		x, res.Seq, res.Shown, res.Replayed = kept, kept.Seq, o.Shown, replayed
	}
	res.To, res.OnTheWay, res.Reply = x.To, x.OnTheWay, x.Reply
	if x.Project != "" {
		res.Project = e.seatNamed(ctx, core.Project{Hub: dir, Name: x.Project})
	}
	return res, nil
}

// isTask reports whether x is a message to a project: the task a Coordinator
// answers, by an Epic opened for it or by hub reply.
// isTask reports whether x is a message to a project that asks for an answer: a
// task a Coordinator answers, by an Epic opened for it or by hub reply. A message
// that only informs (Informs) is no task.
func isTask(x store.HubInboxEntry) bool {
	return x.Kind == store.InboxMessage && x.InReplyTo == 0 && x.Project != "" && !x.Informs
}

// askedForm reports whether kept, a reply already sent, is the form the caller asks
// for again with --kind kind: a retry of a reply of another kind is another request.
func askedForm(kept store.HubInboxEntry, kind string) bool {
	onTheWay, reply := kind != "answer" && kind != store.ReplyCannot, kind
	if kind == "answer" {
		reply = ""
	}
	return kept.OnTheWay == onTheWay && kept.Reply == reply
}

// replyKind is the --kind a reply to a task takes: progress, answer, question,
// cannot, or "" for the default. Any other word is refused before anything is
// kept.
func replyKind(kind string) (string, error) {
	switch kind {
	case "", store.ReplyProgress, store.ReplyQuestion, store.ReplyCannot, "answer":
		return kind, nil
	}
	return "", fault.New(fault.InvalidInput, "--kind %q is no reply to a task: progress, answer, question, or cannot", kind).With("field", "--kind")
}

// replyForm is how a reply to got in dir stands: whether it is a word on the way
// (OnTheWay), and what it asks of the sender (Reply). With no kind given it is a
// word on the way while an open Epic is for the task, and else the answer that
// settles it. A message that is no task takes no kind, and is a settled answer.
func (e Env) replyForm(dir string, got store.HubInboxEntry, kind string) (onTheWay bool, reply string, err error) {
	if !isTask(got) {
		return false, "", nil
	}
	if kind != "" {
		switch kind {
		case "answer":
			return false, "", nil
		default:
			return kind != store.ReplyCannot, kind, nil
		}
	}
	carried, err := e.carried(dir, got.Seq)
	if err != nil {
		return false, "", err
	}
	if carried {
		return true, store.ReplyProgress, nil
	}
	return false, "", nil
}

// carried reports whether an open Epic is for the task seq of the Hub directory
// dir.
func (e Env) carried(dir string, seq int64) (bool, error) {
	k, err := e.projectTasks(dir)
	t, _ := k.task(seq)
	return len(t.running()) > 0, err
}

// keepAnswer is keepMessage for the answer x, whose --kind is kind. In a Hub
// that has or had a Coordinator it is kept under LockEpicLifecycle, where
// whether an Epic is for the task is asked again: none opens for it, or closes,
// meanwhile.
func (e Env) keepAnswer(ctx context.Context, dir string, x store.HubInboxEntry, opID, kind string) (store.HubInboxEntry, ringOutcome, bool, error) {
	if appointments, err := e.Store.Appointments(dir); err != nil {
		return x, ringOutcome{}, false, err
	} else if len(appointments) == 0 {
		kept, o, replayed, err := e.keepMessage(ctx, dir, x, opID, kind)
		if err != nil {
			return kept, o, replayed, err
		}
		return kept, o, replayed, nil
	}
	if err := e.ensureNoticeStore(ctx, noticeHub(dir)); err != nil {
		return x, ringOutcome{}, false, err
	}
	kept, added, err := e.lockedAppendAnswer(ctx, dir, x, opID, kind)
	if err != nil {
		return kept, ringOutcome{}, false, err
	}
	return kept, e.ringMessage(ctx, kept), !added, nil
}

// lockedAppendAnswer is keepAnswer's change of the inbox.
func (e Env) lockedAppendAnswer(ctx context.Context, dir string, x store.HubInboxEntry, opID, kind string) (store.HubInboxEntry, bool, error) {
	unlock, err := e.Store.LockEpicLifecycle(ctx)
	if err != nil {
		return x, false, err
	}
	defer unlock()
	got, ok, err := e.Store.HubInboxBySeq(dir, x.InReplyTo)
	if err != nil {
		return x, false, err
	}
	if !ok {
		return x, false, fmt.Errorf("the inbox of %s holds no entry %d to answer", dir, x.InReplyTo)
	}
	if x.OnTheWay, x.Reply, err = e.replyForm(dir, got, kind); err != nil {
		return x, false, err
	}
	if _, replayed, err := e.sentBefore(dir, x, opID); err != nil {
		return x, false, err
	} else if !replayed {
		if err := e.refuseSettled(dir, x.InReplyTo); err != nil {
			return x, false, err
		}
	}
	return e.appendMessage(ctx, dir, x, opID, kind)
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
// message. Whom an answer goes to, and what a reply asks of its sender (a form the
// state of the task gives), are no part of it: a retry finds the form it sent.
func sameMessage(kept, x store.HubInboxEntry, opID string) error {
	if kept.Kind != store.InboxMessage || kept.InReplyTo != x.InReplyTo || kept.Body != x.Body || kept.Asked != x.Asked || kept.Informs != x.Informs || x.InReplyTo == 0 && kept.Project != x.Project {
		return refusal(fault.Conflict, "op_id_reused", "--op-id %q already sent another message (inbox entry %d)", opID, kept.Seq)
	}
	return nil
}

// keepMessage keeps x, a message of the Hub directory dir, once per op id, and
// carries its ring on: a repeat finds the entry, and rings only what is still
// owed. An op id that sent another message is refused, and one that sent a reply
// of another kind (kind, when it is not "") too.
func (e Env) keepMessage(ctx context.Context, dir string, x store.HubInboxEntry, opID, kind string) (store.HubInboxEntry, ringOutcome, bool, error) {
	if err := e.ensureNoticeStore(ctx, noticeHub(dir)); err != nil {
		return x, ringOutcome{}, false, err
	}
	kept, added, err := e.appendMessage(ctx, dir, x, opID, kind)
	if err != nil {
		return kept, ringOutcome{}, false, err
	}
	return kept, e.ringMessage(ctx, kept), !added, nil
}

// appendMessage is keepMessage's change of the inbox; added is false for a
// repeat. A repeat is checked against the entry the inbox kept, whoever won the
// append: another message, or a reply of another kind than kind names.
func (e Env) appendMessage(ctx context.Context, dir string, x store.HubInboxEntry, opID, kind string) (kept store.HubInboxEntry, added bool, err error) {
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
		if err = sameMessage(kept, x, opID); err == nil && kind != "" && !askedForm(kept, kind) {
			err = refusal(fault.Conflict, "op_id_reused", "--op-id %q already sent a reply of another kind (inbox entry %d)", opID, kept.Seq)
		}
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

// ProjectMessage is a message to a project that nothing has answered. Asked, the
// user's own words, is for the Coordinator of a project that has one, and Epics
// are the open ones it is carried by.
type ProjectMessage struct {
	Seq         int64       `json:"seq"`
	At          time.Time   `json:"at"`
	By          core.Handle `json:"by"`
	FromProject string      `json:"from_project,omitempty"`
	Subject     string      `json:"subject"`
	Asked       string      `json:"asked,omitempty"`
	Epics       []string    `json:"epics,omitempty"`
}

// line is m in the start notice of its project's holder. The subject is the
// sender's words, quoted.
func (m ProjectMessage) line() string {
	from := string(m.By)
	if m.FromProject != "" {
		from += " of the project " + m.FromProject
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

// openMessages is the messages to the projects of the Hub directory dir that
// ask for an answer and that nothing has answered, by project, the oldest first.
// An answer asks for none, and neither does a message that only informs.
func (e Env) openMessages(dir string) (map[string][]ProjectMessage, error) {
	k, err := e.projectTasks(dir)
	if err != nil {
		return nil, err
	}
	out := map[string][]ProjectMessage{}
	for _, t := range k.tasks {
		if t.Answer != 0 || t.Informs {
			continue
		}
		m := t.view()
		if k.appointments[t.Project].Stands() {
			m.Asked = t.Asked
		}
		out[t.Project] = append(out[t.Project], m)
	}
	return out, nil
}
