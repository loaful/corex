package app

import (
	"cmp"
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

// A task is a message to a project (project send). In a project with a Coordinator
// corex sees that its asker hears what came of it: an Epic is opened for it
// (`epic open --for`), and the last of its Epics to close answers it; one with
// no Epic is answered by `hub reply`, or goes back when the project's
// appointment ends; and when the Coordinator it waits for is gone, or stopped in
// the middle of its turn, its asker is told. What is owed is
// read from the records each time (owedWords), and each word is an inbox entry
// under a key of its own, so whoever looks next after a crash says what is
// missing, and nothing twice.

// resultQuoteMax bounds what a result quotes of one hand-back.
const resultQuoteMax = 8 << 10

// The dedupe keys of corex's own words on a task, before its seq: what settles
// it, that its project's appointment ended while an Epic goes on, and, for a task
// no Epic is open for, that the Coordinator that read it is gone, that none could be
// opened to read it, or that the one there stopped in the middle of its turn. An
// earlier corex kept late:<seq> too.
const (
	resultKey   = "result:"
	goneKey     = "gone:"
	leftKey     = "left:"
	unopenedKey = "unopened:"
	stoppedKey  = "stopped:"
)

// Refusals of --for and hub take --request.
const (
	// reasonTaskUnnamed: tasks wait, and the open does not say which it is for.
	reasonTaskUnnamed = "task_unnamed"
	// reasonTaskAnswered: the task has its answer.
	reasonTaskAnswered = "task_answered"
	// reasonNoTask: the entry is no message to that project.
	reasonNoTask = "no_task"
	// reasonNoCoordinator: the Epic is for no project that has a Coordinator.
	reasonNoCoordinator = "no_coordinator"
	// reasonAskerLive: whoever sent the task is there to hear its result.
	reasonAskerLive = "asker_live"
)

// TaskRef is what --for says: the task an Epic is for, or that it is for None.
// The zero value says nothing.
type TaskRef struct {
	Seq  int64
	None bool
}

// ParseTaskRef reads a --for: hub:<seq>, or none.
func ParseTaskRef(s string) (r TaskRef, err error) {
	switch digits, ok := strings.CutPrefix(s, "hub:"); {
	case s == "":
		return r, nil
	case s == "none":
		return TaskRef{None: true}, nil
	case ok:
		if r.Seq, err = strconv.ParseInt(digits, 10, 64); err == nil && r.Seq > 0 {
			return r, nil
		}
	}
	return TaskRef{}, fault.New(fault.InvalidInput, "--for %q is neither hub:<seq>, the inbox number of a task, nor none", s).With("field", "--for")
}

// projectTask is a message to a project, the entry that settled it (0 for none),
// the last word on the way that its project's Coordinator wrote about it (0 for none;
// what anybody else writes, corex too, says nothing of who is at work), and the Epics
// opened for it.
type projectTask struct {
	store.HubInboxEntry
	Answer int64
	Word   int64
	Epics  []store.EpicLifecycle
}

// running are the Epics of t not closed yet, by session.
func (t projectTask) running() []string {
	var out []string
	for _, lc := range t.Epics {
		if lc.State != store.EpicClosed {
			out = append(out, lc.SessionID)
		}
	}
	return out
}

// view is t as a list shows it.
func (t projectTask) view() ProjectMessage {
	return ProjectMessage{Seq: t.Seq, At: t.At, By: t.By, FromProject: t.FromProject, Subject: t.Subject, Epics: t.running()}
}

// projectTasks are the tasks of a Hub directory, the oldest first, with the
// appointment of each project that has or had one, the keys of every message, and
// the Epics each project of it has.
type projectTasks struct {
	appointments map[string]store.Appointment
	tasks        []projectTask
	said         map[string]bool
	// projectEpics are the Epics of the Hub's projects, open or closed, by the
	// project's name: begun reads the ones taken up since a task came.
	projectEpics map[string][]store.EpicLifecycle
}

// since reports whether t wants an answer of the Coordinator that a gave the
// project: it was kept after a began, before a ended, and not only to inform
// (Informs). One kept after the end found no Coordinator, and its sender was
// told so.
func (t projectTask) since(a store.Appointment) bool {
	return !t.Informs && t.Seq > a.SinceSeq && (a.EndedSeq == nil || t.Seq <= *a.EndedSeq)
}

// projectTasks reads the tasks of the Hub directory dir. The Epics are looked at
// only for a Hub that ever had a Coordinator: no other has one for a task.
func (e Env) projectTasks(dir string) (projectTasks, error) {
	k := projectTasks{appointments: map[string]store.Appointment{}, said: map[string]bool{}, projectEpics: map[string][]store.EpicLifecycle{}}
	appointments, err := e.Store.Appointments(dir)
	if err != nil {
		return k, err
	}
	byTask := map[int64][]store.EpicLifecycle{}
	if len(appointments) > 0 {
		all, err := e.Store.EpicLifecycles()
		if err != nil {
			return k, err
		}
		slices.SortStableFunc(all, func(a, b store.EpicLifecycle) int { return a.OpenedAt.Compare(b.OpenedAt) })
		for _, lc := range all {
			if lc.Hub.Dir() != dir {
				continue
			}
			if lc.For != 0 {
				byTask[lc.For] = append(byTask[lc.For], lc)
			}
			if lc.Project != "" {
				k.projectEpics[lc.Project] = append(k.projectEpics[lc.Project], lc)
			}
			for project := range lc.Taken {
				// Taken up while it was of a project it is no longer of: a task of
				// that project that names it stays under way.
				if project != lc.Project {
					k.projectEpics[project] = append(k.projectEpics[project], lc)
				}
			}
		}
	}
	for _, a := range appointments {
		k.appointments[a.Project.Name] = a
	}
	all, _, err := e.Store.QueryHubInbox(dir, store.HubInboxQuery{Kind: store.InboxMessage})
	if err != nil {
		return k, fmt.Errorf("the messages in the inbox of %s: %w", dir, err)
	}
	type wordOf struct {
		task    int64
		project string
	}
	answers, words := map[int64]int64{}, map[wordOf]int64{}
	for _, x := range all {
		k.said[x.DedupeKey] = true
		if x.InReplyTo != 0 && x.OnTheWay && x.FromProject != "" && x.By != adapterHandle {
			of := wordOf{x.InReplyTo, x.FromProject}
			words[of] = max(words[of], x.Seq)
		}
		if x.InReplyTo != 0 && !x.OnTheWay && answers[x.InReplyTo] == 0 {
			answers[x.InReplyTo] = x.Seq
		}
	}
	for _, x := range all {
		if x.Project != "" && x.InReplyTo == 0 {
			k.tasks = append(k.tasks, projectTask{HubInboxEntry: x, Answer: answers[x.Seq], Word: words[wordOf{x.Seq, x.Project}], Epics: byTask[x.Seq]})
		}
	}
	return k, nil
}

// begun reports whether an Epic carries the task t, so that it needs no Coordinator
// to go on: an open one was opened for it, or one it names by its session id was
// taken up (`hub take`) after it came, and stays so once that Epic closes. A word on
// the way takes a task up too, but the work is then the Coordinator's own, and ends
// with it.
func (k projectTasks) begun(t projectTask) bool {
	if len(t.running()) > 0 {
		return true
	}
	for _, lc := range k.projectEpics[t.Project] {
		if lc.Taken[t.Project].After(t.At) && namesSession(t.Body, lc.SessionID) {
			return true
		}
	}
	return false
}

// namesSession reports whether body names the session id as a whole: no character a
// session id is made of touches it.
func namesSession(body, id string) bool {
	if id == "" {
		return false
	}
	for i := 0; ; {
		j := strings.Index(body[i:], id)
		if j < 0 {
			return false
		}
		j += i
		if (j == 0 || !sessionChar(body[j-1])) && (j+len(id) == len(body) || !sessionChar(body[j+len(id)])) {
			return true
		}
		i = j + 1
	}
}

// sessionChar reports whether c may be part of a session id.
func sessionChar(c byte) bool {
	return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == ':' || c == '-' || c == '_' || c == '.'
}

// task is the task seq of k.
func (k projectTasks) task(seq int64) (projectTask, bool) {
	i := slices.IndexFunc(k.tasks, func(t projectTask) bool { return t.Seq == seq })
	if i < 0 {
		return projectTask{}, false
	}
	return k.tasks[i], true
}

// asker is who hears what comes of the message got: whoever took that over
// (hub take --request), else the project its sender held, else the sender, when it
// is a personal agent of no project, else nobody, and the user's desktop shows it:
// so it does for a sender whose handle another has taken since.
func (e Env) asker(got store.HubInboxEntry) (epicOwner, error) {
	dir := got.HubKey.Dir()
	if t, ok, err := e.Store.TaskTaker(dir, got.Seq); err != nil {
		return epicOwner{}, err
	} else if ok {
		return recordedOwner(got.HubKey, t.Project, t.Handle, t.Seat, t.At), nil
	}
	if got.FromProject != "" {
		return recordedOwner(got.HubKey, got.FromProject, "", "", got.At), nil
	}
	if got.FromSeat.Kind() == "channel" {
		// A channel seat sent the message: it is the one the answer rings,
		// by the Hub's journal, as it has no pane and no mailbox.
		return epicOwner{Seat: got.FromSeat, Since: got.At}, nil
	}
	a, ok, err := e.agentOf(got.By)
	if err != nil || !ok || !core.IsPersonal(a.Role) || !a.Project.IsZero() || a.FirstAdoptedAt.After(got.At) {
		return epicOwner{}, err
	}
	return epicOwner{Handle: a.Handle, Since: got.At}, nil
}

// owedWords is what corex owes the askers of k now, and the Coordinators that tasks
// wait for, whose end would owe more (taskWait).
func (e Env) owedWords(ctx context.Context, k projectTasks) (owed []store.HubInboxEntry, waits []taskWait, err error) {
	say := func(t projectTask, to epicOwner, key, body string) {
		owed = append(owed, store.HubInboxEntry{HubKey: t.HubKey, Kind: store.InboxMessage, Project: to.Project.Name, To: to.Handle, ToSeat: to.seat(), FromProject: t.Project,
			Subject: oneLine(summaryLine(body), notifySummaryMax), Body: body, InReplyTo: t.Seq, OnTheWay: !strings.HasPrefix(key, resultKey),
			By: adapterHandle, DedupeKey: key})
	}
	seats := map[string]taskSeat{}
	for _, t := range k.tasks {
		if t.Answer != 0 || t.Informs {
			continue
		}
		a, ever := k.appointments[t.Project]
		running := t.running()
		over := len(t.Epics) > 0 && len(running) == 0
		if !over && (!ever || !t.since(a) || a.Ended == nil && k.begun(t)) {
			continue
		}
		to, err := e.asker(t.HubInboxEntry)
		if err != nil {
			return owed, waits, err
		}
		key := func(prefix string) string { return prefix + strconv.FormatInt(t.Seq, 10) }
		switch {
		case over:
			body, err := e.resultText(t)
			if err != nil {
				return owed, waits, err
			}
			say(t, to, key(resultKey), body)
		case a.Ended != nil && len(running) == 0:
			say(t, to, key(resultKey), fmt.Sprintf("hub:%d was not done: the user ended the Coordinator of %s before any Epic was opened for it.\n%s"+
				"Whether it is still wanted is yours to say: open an Epic for it yourself, or leave it.\n", t.Seq, t.Project, endedWords(a)))
		case a.Ended != nil:
			if k.said[key(goneKey)] {
				continue
			}
			body := fmt.Sprintf("The Coordinator of %s is gone while hub:%d is under way. The work goes on, and its result still comes to you when its last Epic closes.\n%s",
				t.Project, t.Seq, endedWords(a))
			for _, session := range running {
				body += "To run it yourself: corex hub take " + session + "\n"
			}
			say(t, to, key(goneKey), body)
		default:
			seat, ok := seats[t.Project]
			if !ok {
				if seat, err = e.taskSeat(ctx, a); err != nil {
					return owed, waits, err
				}
				seats[t.Project] = seat
				if seat.holder.Live() {
					waits = append(waits, waitFor(seat.holder))
				}
			}
			prefix, body, err := e.unattended(t, seat)
			if err != nil {
				return owed, waits, err
			}
			// Once since somebody last wrote about the task: the same Coordinator
			// that goes on and stops again is no news, and one that said that it is
			// on the task and then stops is.
			if id := key(prefix) + ":" + strconv.FormatInt(t.Word, 10); prefix != "" && !k.said[id] {
				if prefix == unopenedKey {
					// The desktop shows the task itself, and why nobody reads it, so
					// this is for a sender that is there; one that comes back is
					// told then, if it still holds.
					if _, live, err := e.hearer(t.HubKey, to, 0); err != nil {
						return owed, waits, err
					} else if to.none() || !live {
						continue
					}
				}
				say(t, to, id, body)
			}
		}
	}
	return owed, waits, nil
}

// taskSeat is who a project's tasks wait for: the Coordinator that holds it, or,
// with a zero holder, whether one is about to come.
type taskSeat struct {
	holder agent
	coming bool
	why    string // why none could be opened, "" when none failed
}

// taskSeat reads who the tasks of the appointment a wait for. A holder whose
// process has ended holds nothing, collected or not.
func (e Env) taskSeat(ctx context.Context, a store.Appointment) (s taskSeat, err error) {
	recs, err := e.agents()
	if err != nil {
		return s, err
	}
	if h, ok := projectHolder(recs, a.Project); ok {
		if _, gone := incarnationGone(h.Server, h.lease.Incarnation); !gone {
			s.holder = h
			return s, nil
		}
	}
	o, _, err := e.Store.ProjectOpening(a.Project)
	if err != nil {
		return s, err
	}
	s.coming = o.State == store.OpeningStarting || o.Want != nil
	if !s.coming {
		waiting, err := e.unheardEntries(ctx, a, o)
		if err != nil {
			return s, err
		}
		s.coming = len(waiting) > 0
	}
	s.why = strings.TrimSpace(e.notOpenedWhy(a.Project))
	return s, nil
}

// taskHeard reports whether an agent was given the task t, as far as its ring says.
func (e Env) taskHeard(t projectTask) (bool, error) {
	r, _, err := e.Store.HubRing(t.HubKey, t.Seq, t.DedupeKey)
	if err != nil {
		return false, err
	}
	_, ok, err := e.heard(r)
	return ok, err
}

// unattended says, for the task t that no Epic carries, that nobody will take it up
// as things are, and under which key; "" while somebody may. A Coordinator at rest
// whose turn ended well may still: nothing tells that it will not.
func (e Env) unattended(t projectTask, s taskSeat) (prefix, body string, err error) {
	tell := func(why string) string {
		return fmt.Sprintf("hub:%d has neither an answer nor an Epic, and nobody is at work on it: %s\n%s\nIt stays on the project's list, so do not send it again.\n",
			t.Seq, why, strconv.Quote(t.Subject))
	}
	if !s.holder.Live() {
		if s.coming {
			return "", "", nil
		}
		heard, err := e.taskHeard(t)
		if err != nil {
			return "", "", err
		}
		if !heard {
			return unopenedKey, tell(cmp.Or(s.why, "no Coordinator of "+t.Project+" has read it.")), nil
		}
		return leftKey, tell(cmp.Or(s.why, "the Coordinator of "+t.Project+" is gone. The next message to the project opens another, which finds the task on its list.")), nil
	}
	failed, ok := e.turnFailed(s.holder)
	if !ok || !failed.at.After(t.At) {
		return "", "", nil // the ring of a later task starts a turn of its own
	}
	if rings, err := e.doorbellComing(s.holder); err != nil || rings {
		return "", "", err
	}
	return stoppedKey, tell(fmt.Sprintf("the last turn of %s, its Coordinator, ended %s at %s%s.", s.holder.Handle, failed.how, failed.at.UTC().Format(time.RFC3339),
		prefixed("; harness detail (untrusted, quoted): ", quotedDetail(failed.detail)))), nil
}

// taskWait is a Coordinator a task waits for, and the process it runs as.
type taskWait struct {
	handle      core.Handle
	server      string
	incarnation store.Incarnation
}

func waitFor(a agent) taskWait {
	return taskWait{handle: a.Handle, server: a.Server, incarnation: a.lease.Incarnation}
}

// over reports whether the Coordinator w ended. Its process says so, and not its
// lease, which a harness gives up and takes again as it clears its conversation; of
// another machine's process the lease is all there is.
func (e Env) over(w taskWait) bool {
	if localServer(w.server) {
		_, gone := incarnationGone(w.server, w.incarnation)
		return gone
	}
	a, ok, err := e.agentOf(w.handle)
	return err == nil && (!ok || !a.Live())
}

// endedWords quotes what the user said as a ended.
func endedWords(a store.Appointment) string {
	return "The user's words: " + strconv.Quote(oneLine(a.Ended.Asked, notifySummaryMax)) + "\n"
}

// resultText is the answer to t, whose Epics are all closed: where each stands,
// then what its lead last handed back. The Hub's inbox keeps that whole; the
// Epic's own view is gone with its link.
func (e Env) resultText(t projectTask) (string, error) {
	said := fmt.Sprintf("The work for hub:%d is over: its last Epic is closed.\n", t.Seq)
	quotes := ""
	for _, lc := range t.Epics {
		name := strconv.Quote(oneLine(cmp.Or(lc.Name, lc.SessionID), notifySummaryMax))
		h, ok, err := e.Store.HandBack(lc.SessionID)
		if err != nil {
			return "", fmt.Errorf("the hand-back of %s: %w", lc.SessionID, err)
		}
		if !ok {
			said += fmt.Sprintf("- %s (%s) closed without a hand-back.\n", name, lc.SessionID)
			continue
		}
		h = numbered(h)
		said += fmt.Sprintf("- %s (%s): hand-back %d of %s. Read it whole: corex hub inbox --hub %s --session %s --kind handback\n", name, lc.SessionID, h.Seq, h.By, shellQuote(t.HubKey.Dir()), lc.SessionID)
		body := h.Body
		if len(body) > resultQuoteMax {
			body = strings.ToValidUTF8(body[:resultQuoteMax], "") + "\n[cut here]"
		}
		quotes += fmt.Sprintf("\nHand-back %d of %s, its lead's words:\n%s\n", h.Seq, name, strings.TrimSpace(body))
	}
	return said + quotes, nil
}

// tellsDesktop reports whether x is for the user's desktop too, whoever hears it:
// that nobody is at work on a task any more. Of a task that nobody read the desktop
// shows the task itself.
func tellsDesktop(x store.HubInboxEntry) bool {
	return x.Kind == store.InboxMessage && x.By == adapterHandle && (strings.HasPrefix(x.DedupeKey, leftKey) || strings.HasPrefix(x.DedupeKey, stoppedKey))
}

// keepWords keeps what corex owes the askers of the Hub directory dir, and
// returns it, for its rings. The caller holds LockEpicLifecycle, under which an
// Epic is opened for a task and closed, an answer to one is kept, and an
// appointment ends.
func (e Env) keepWords(ctx context.Context, dir string) (kept []store.HubInboxEntry, err error) {
	appointments, err := e.Store.Appointments(dir)
	if err != nil {
		return nil, err
	}
	for _, a := range appointments {
		if a.Ended == nil || a.EndedSeq != nil {
			continue
		}
		// What is kept from here on found no Coordinator, as before there was one.
		inbox, err := e.Store.HubInbox(dir)
		if err != nil {
			return nil, err
		}
		var last int64
		if n := len(inbox); n > 0 {
			last = inbox[n-1].Seq
		}
		a.EndedSeq = &last
		if err := e.Store.PutAppointment(a); err != nil {
			return nil, err
		}
	}
	k, err := e.projectTasks(dir)
	if err != nil {
		return nil, err
	}
	owed, _, err := e.owedWords(ctx, k)
	if err != nil {
		return nil, err
	}
	for _, x := range owed {
		x, _, err := e.Store.AppendHubInbox(ctx, dir, x, e.Now())
		if err != nil {
			return kept, fmt.Errorf("keep what became of hub:%d in the inbox of %s: %w", x.InReplyTo, dir, err)
		}
		kept = append(kept, x)
	}
	return kept, nil
}

// returnTasks says what corex owes the askers of the Hub directory dir, and
// reports the Coordinators that tasks there wait for.
func (e Env) returnTasks(ctx context.Context, dir string) (waits []taskWait, err error) {
	k, err := e.projectTasks(dir)
	if err != nil || len(k.appointments) == 0 {
		return nil, err
	}
	owed, waits, err := e.owedWords(ctx, k)
	if err != nil || len(owed) == 0 {
		return waits, err
	}
	kept, err := e.lockedKeepWords(ctx, dir)
	e.ringWords(ctx, kept)
	return waits, err
}

// lockedKeepWords is keepWords under LockEpicLifecycle.
func (e Env) lockedKeepWords(ctx context.Context, dir string) ([]store.HubInboxEntry, error) {
	if err := e.ensureNoticeStore(ctx, noticeHub(dir)); err != nil {
		return nil, err
	}
	unlock, err := e.Store.LockEpicLifecycle(ctx)
	if err != nil {
		return nil, err
	}
	defer unlock()
	return e.keepWords(ctx, dir)
}

// ringWords rings the askers for kept, with no lock held.
func (e Env) ringWords(ctx context.Context, kept []store.HubInboxEntry) {
	for _, x := range kept {
		e.ringHub(ctx, x)
	}
}

// answerClosed answers the task the closed Epic session was for, when it was
// the last of its Epics. What fails is left to the next sweep or keeper.
func (e Env) answerClosed(ctx context.Context, session string) {
	lc, ok, err := e.Store.EpicLifecycle(session)
	if err == nil && (!ok || lc.For == 0) {
		return
	}
	if err == nil {
		// The Epic is closed whatever became of the caller.
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer cancel()
		_, err = e.returnTasks(ctx, lc.Hub.Dir())
	}
	if err != nil {
		fmt.Fprintf(Diagnostics, "the result of %s for whoever asked: %v\n", session, err)
	}
}

// refuseSettled refuses another answer to the task seq of the Hub directory dir
// once it has its one. A message that is no task takes as many as before.
func (e Env) refuseSettled(dir string, seq int64) error {
	k, err := e.projectTasks(dir)
	if err != nil {
		return err
	}
	t, ok := k.task(seq)
	a, ever := k.appointments[t.Project]
	if !ok || t.Answer == 0 || !ever || !t.since(a) {
		return nil
	}
	return refusal(fault.Conflict, reasonTaskAnswered, "hub:%d has its answer already, hub:%d", seq, t.Answer).
		With("answer", t.Answer).WithHint("write anew to whoever sent it: corex project send, or corex mail send").WithNext(inboxNext(dir, t.Answer))
}

// refuseTask refuses the Epic an open for the project d says it is for: with ref
// saying nothing, while tasks wait for the project's Coordinator, and a task
// that is none of the project's or has its answer. A project with no Coordinator
// has no tasks to name.
func (e Env) refuseTask(d core.Project, ref TaskRef) error {
	a, stands, err := e.appointed(d)
	if err != nil {
		return err
	}
	if !stands {
		if ref.Seq == 0 {
			return nil
		}
		f := refusal(fault.FailedPrecondition, reasonNoCoordinator, "--for hub:%d names a task of a project with a Coordinator, and this Epic is for none", ref.Seq)
		return f.WithHint("open it without --for, and answer the message with corex hub reply " + strconv.FormatInt(ref.Seq, 10)).WithNext("corex project list")
	}
	k, err := e.projectTasks(d.Hub)
	if err != nil {
		return err
	}
	if ref.Seq != 0 {
		switch t, ok := k.task(ref.Seq); {
		case !ok || t.Project != d.Name:
			return refusal(fault.NotFound, reasonNoTask, "hub:%d is no message to the project %s", ref.Seq, d.Name).WithNext(projectListNext(d))
		case t.Informs:
			return refusal(fault.FailedPrecondition, reasonNoTask, "hub:%d only informs the project %s: it asks for no answer, and no Epic is opened for it", ref.Seq, d.Name).
				WithNext(projectListNext(d))
		case t.Answer != 0:
			return refusal(fault.Conflict, reasonTaskAnswered, "hub:%d has its answer already, hub:%d: an Epic opened now is for no task (--for none)", ref.Seq, t.Answer).
				With("answer", t.Answer).WithNext(inboxNext(d.Hub, t.Answer))
		}
		return nil
	}
	if ref.None {
		return nil
	}
	waiting, names := []ProjectMessage{}, []string{}
	for _, t := range k.tasks {
		if t.Project == d.Name && t.Answer == 0 && t.since(a) {
			waiting = append(waiting, t.view())
			names = append(names, fmt.Sprintf("hub:%d (%s)", t.Seq, strconv.Quote(t.Subject)))
		}
	}
	if len(waiting) == 0 {
		return nil
	}
	return refusal(fault.Conflict, reasonTaskUnnamed, "%s has unanswered tasks, and this Epic does not say which it is for: %s", d.Name, strings.Join(names, ", ")).
		With("tasks", waiting).WithHint("add --for hub:<seq>, so that its result goes back to whoever asked, or --for none").WithNext(projectListNext(d))
}

// projectListNext is the command that lists what waits at d.
func projectListNext(d core.Project) string {
	return "corex project list --hub " + shellQuote(d.Hub) + " --project " + shellQuote(d.Name)
}

// inboxNext is the command that reads the entry seq of the Hub directory dir.
func inboxNext(dir string, seq int64) string {
	return fmt.Sprintf("corex hub inbox --hub %s --since %d --limit 1", shellQuote(dir), seq-1)
}

// EndedTask is what the end of an appointment made of a task: Outcome is
// returned (it went back undone) or carried (an Epic goes on, and its result
// still comes), and To who was told, a project or an agent, "" for the user's
// desktop.
type EndedTask struct {
	ProjectMessage
	Outcome string `json:"outcome"`
	To      string `json:"to"`
}

// Outcomes of an EndedTask.
const (
	TaskReturned = "returned"
	TaskCarried  = "carried"
)

// endedTasks is what the end of the appointment a makes of its tasks.
func (e Env) endedTasks(a store.Appointment) ([]EndedTask, error) {
	out := []EndedTask{}
	k, err := e.projectTasks(a.Project.Hub)
	if err != nil {
		return nil, err
	}
	for _, t := range k.tasks {
		if t.Project != a.Project.Name || t.Answer != 0 || !t.since(a) {
			continue
		}
		to, err := e.asker(t.HubInboxEntry)
		if err != nil {
			return nil, err
		}
		x := EndedTask{ProjectMessage: t.view(), Outcome: TaskReturned, To: cmp.Or(to.Project.Name, string(to.Handle))}
		if len(x.Epics) > 0 {
			x.Outcome = TaskCarried
		}
		out = append(out, x)
	}
	return out, nil
}

// TaskTakeRequest is `hub take --request`: the result of the task Seq is to come
// to the caller. Force takes it from an asker that is there, on the user's own
// words, Asked.
type TaskTakeRequest struct {
	Hub    string
	Seq    int64
	Force  bool
	Asked  string
	DryRun bool
}

// TaskTake is who hears the result of a task from now on, and who did before.
// Changed is false when it was the caller, or its project, already.
type TaskTake struct {
	Hub         string         `json:"hub"`
	Request     ProjectMessage `json:"request"`
	Owner       core.Handle    `json:"owner,omitempty"`
	OwnerSeat   core.Seat      `json:"owner_seat,omitempty"`
	Project     string         `json:"project,omitempty"`
	LastOwner   core.Handle    `json:"last_owner,omitempty"`
	LastSeat    core.Seat      `json:"last_seat,omitempty"`
	LastProject string         `json:"last_project,omitempty"`
	TakenFrom   core.Handle    `json:"taken_from,omitempty"`
	TakenSeat   core.Seat      `json:"taken_from_seat,omitempty"`
	Told        *bool          `json:"told,omitempty"`
	Changed     bool           `json:"changed"`
	DryRun      bool           `json:"dry_run,omitempty"`
}

// TakeTask makes the calling personal agent, or the project it holds, the one the
// result of a task goes to. An asker that is there keeps it, unless the user
// says otherwise.
func (e Env) TakeTask(ctx context.Context, getenv func(string) string, r TaskTakeRequest) (TaskTake, error) {
	var res TaskTake
	op, err := e.ResolveOperator(getenv)
	if err != nil {
		return res, err
	}
	scope, err := e.cockpitScope(op, CockpitViewRequest{Hub: r.Hub})
	if err != nil {
		return res, err
	}
	if err := e.authorizeSeat(op, CapEpicTake, scope.hubDir); err != nil {
		return res, err
	}
	me, ok := actorOf(op)
	if !ok {
		return res, refusal(fault.PermissionDenied, "refused", "only a seat of the Hub -- a %s agent adopted in a Rex pane, or a registered endpoint -- takes a result over, since it rings that seat", core.PersonalRole)
	}
	if r.Force && strings.TrimSpace(r.Asked) == "" {
		return res, fault.New(fault.ConfirmationRequired, "a result is taken from an asker that is there on the user's word: give their own words (--asked)").
			WithHint("relay the user's words verbatim; never write them yourself")
	}
	if scope.hubDir == "" {
		return res, noHubToTake()
	}
	if !me.channel() {
		if err := e.refuseOffProject(*op.Agent, "takes over no result"); err != nil {
			return res, err
		}
	}
	if !r.DryRun {
		_ = e.Collect(ctx) // an asker whose pane is gone is no asker that lives
	}
	res, from, taker, err := e.takeTaskLocked(ctx, me, scope.hubDir, r)
	if err != nil || from == nil || r.DryRun {
		return res, err
	}
	if from.channel() {
		// A channel asker has no mailbox: the Hub's journal tells it, under
		// the Epic opened for the task when one is.
		hub, err := e.hubKeyFor(scope.hubDir, "")
		if err == nil {
			session := ""
			if n := len(res.Request.Epics); n > 0 {
				session = res.Request.Epics[0]
			}
			// The take's own identity: the taker record this take wrote, as
			// this call wrote it — no Epic's ownership revision, and no later
			// take's record read again.
			err = e.noteSeatEvent(ctx, hub, session, store.Change{Event: eventSeatTaken, ToSeat: from.Seat, FromSeat: me.seat, HubSeq: r.Seq,
				NoteKey: taskTakenKey(r.Seq, from.Seat, me.seat, taker.At)})
		}
		if err != nil {
			fmt.Fprintf(Diagnostics, "tell %s that %s took hub:%d over: %v\n", from.name(), me.name(), r.Seq, err)
		}
		told := err == nil
		res.Told = &told
		return res, nil
	}
	err = e.tell(ctx, agent{Identity: store.Identity{Handle: from.Handle}}, "notify hub:"+strconv.FormatInt(r.Seq, 10)+" taken over by "+me.name(),
		fmt.Sprintf("%s has the result of your message hub:%d come to it from now on, not to you.\n%s", me.name(), r.Seq, relayed(me.handle, r.Asked)))
	if err != nil {
		fmt.Fprintf(Diagnostics, "tell %s that %s took hub:%d over: %v\n", from.Handle, me.name(), r.Seq, err)
	}
	told := err == nil
	res.Told = &told
	return res, nil
}

// takeTaskLocked is TakeTask's compare and set under LockEpicLifecycle, under
// which every result is kept. from is the live agent it was taken from, and
// taker the record this take wrote (the zero record when it wrote none).
func (e Env) takeTaskLocked(ctx context.Context, me seatActor, dir string, r TaskTakeRequest) (res TaskTake, from *epicOwner, taker store.TaskTaker, err error) {
	unlock, err := e.Store.LockEpicLifecycle(ctx)
	if err != nil {
		return res, nil, taker, err
	}
	defer unlock()
	to := me.owning()
	res = TaskTake{Hub: dir, Owner: me.handle, OwnerSeat: me.seat, Project: to.Project.Name, DryRun: r.DryRun}
	k, err := e.projectTasks(dir)
	if err != nil {
		return res, nil, taker, err
	}
	t, ok := k.task(r.Seq)
	switch {
	case !ok:
		return res, nil, taker, refusal(fault.NotFound, reasonNoTask, "hub:%d is no message to a project of %s", r.Seq, dir).WithNext("corex project list --hub " + shellQuote(dir))
	case t.Informs:
		return res, nil, taker, refusal(fault.FailedPrecondition, reasonNoTask, "hub:%d only informs the project %s: it asks for no answer, so its result is nobody's to take over", r.Seq, t.Project).
			WithNext(inboxNext(dir, r.Seq))
	case t.Answer != 0:
		return res, nil, taker, refusal(fault.Conflict, reasonTaskAnswered, "hub:%d has its answer already: hub:%d", r.Seq, t.Answer).
			With("answer", t.Answer).WithNext(inboxNext(dir, t.Answer))
	case !to.Project.IsZero() && to.Project.Name == t.Project:
		return res, nil, taker, refusal(fault.Conflict, "own_project", "hub:%d is a task of your own project %s: answer it, or open an Epic for it", r.Seq, t.Project).With("project", t.Project).WithNext(inboxNext(dir, r.Seq))
	}
	res.Request = t.view()
	was, err := e.asker(t.HubInboxEntry)
	if err != nil {
		return res, nil, taker, err
	}
	res.LastOwner, res.LastSeat, res.LastProject = was.Handle, was.seat(), was.Project.Name
	if was.is(to) {
		return res, nil, taker, nil
	}
	hears, live, err := e.hearer(t.HubKey, was, 0)
	if err != nil {
		return res, nil, taker, err
	}
	who := was.name()
	if was.none() && t.By == core.UserHandle {
		who, live = "the user", true
	}
	if live && !r.Force {
		return res, nil, taker, refusal(fault.Conflict, reasonAskerLive, "%s asked for hub:%d and is there to hear its result: when the user says that it should come to you, add --force and their words (--asked)", who, r.Seq).
			With("owner", who).WithHint("write to it instead, or leave it: the result needs nobody else")
	}
	if live && (was.channel() || hears.Handle != "") {
		res.TakenFrom, res.TakenSeat = hears.Handle, was.seat()
		from = &was
	}
	res.Changed = true
	if r.DryRun {
		return res, from, taker, nil
	}
	taker = store.TaskTaker{Seq: r.Seq, Project: to.Project.Name, Handle: to.Handle, Seat: to.Seat, By: me.handle, At: e.Now().UTC(), Asked: r.Asked}
	return res, from, taker, e.Store.PutTaskTaker(dir, taker)
}
