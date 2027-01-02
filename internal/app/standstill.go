package app

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/loaful/corex/internal/amq"
	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/detect"
	"github.com/loaful/corex/internal/store"
)

// An Epic stands still when none of its agents works, a request of one to
// another is open, and nothing inside it would end that: the one that owes the
// answer has stopped, or it gave the answer and the one that asked has stopped.
// Two things tell so. An event does at once: the turn of the one whose move it is
// ended in an error or at a limit, or it left, and no doorbell is on its way to
// anybody (stopOf). Time does for the rest, when nothing has moved for
// StandsStillAfter: a turn that ended well without the answer, a harness that hangs
// or whose hook did not report an error, a doorbell that starts no turn, and a word of
// the owner after which the Epic stands still as before. The session
// watcher keeps it once in the Epic's Hub inbox, which rings the Epic's owner; no
// agent of the Epic is prodded, started, or ended.
// An Epic that waits for its owner (a hand-back, a question, a proposal, a
// flare) or for the user at a prompt does not stand still. One with a command
// left running may wait for it, or has a server that never ends: nothing tells
// the two apart, so it stands still only after backgroundPatience times as long.

// StandsStillAfter is how long nothing may move before the owner hears of a
// standstill that no event tells, a duration. It is set at build time only (a test
// binary links its own with -ldflags -X), as FenceRoot is.
var StandsStillAfter = "30m"

var standsStillAfter = builtDuration(StandsStillAfter)

// builtDuration is a duration that is set at build time.
func builtDuration(s string) time.Duration {
	d, err := time.ParseDuration(s)
	if err != nil {
		panic(err)
	}
	return d
}

// backgroundPatience is how many times StandsStillAfter nothing may move while
// an agent has a command running in the background.
const backgroundPatience = 3

// harnessSettles is how long after its own start a harness may still start
// helpers that live as long as it does, such as its MCP servers (seen up to
// 34 s). A child started later is a command the agent runs.
const harnessSettles = time.Minute

// standstillDebts is how many debts a standstill's row names.
const standstillDebts = 5

// debt is an open request of one agent of an Epic to another: to waits for the
// answer of by, or has it and did not go on.
type debt struct {
	ViewObligation
	by, to agent
	// answer is the reply of by that is the answer by its kind, and word the
	// newest one that may be a word on the way; both zero for none.
	answer, word amq.Header
}

// answered reports whether to has the answer. amq closes a todo only on a
// status labelled done, so one that a reviewer answered with its review stays
// open.
func (d debt) answered() bool { return d.answer.ID != "" }

// answerKinds are the kinds of a reply that is an answer whatever it says. A
// status may be the answer or a word on the way.
var answerKinds = []string{"review_response", "answer", "decision"}

// withReplies is d with what by replied to it, read from the envelopes in the
// mailbox of to: amq's own word on an open request is only the newest message
// about it, and what either side writes after an answer takes the answer from
// there. What cannot be read is reported and passed over: the Epic stands still
// whoever's move it is.
func (e Env) withReplies(d debt) debt {
	root, h := e.Paths.Root(), string(d.to.Handle)
	for _, box := range []amq.Box{amq.BoxUnread, amq.BoxDrained} { // a message moves this way
		ids, err := amq.IDs(root, h, box)
		if err != nil {
			fmt.Fprintf(Diagnostics, "the replies to %s: %v\n", d.Ref, err)
		}
		for _, id := range ids {
			if id < d.Ref[:min(len(d.Ref), idTime)] {
				continue // older than the request: an id starts with its time
			}
			x, err := amq.ReadHeader(root, h, box, id)
			switch {
			case errors.Is(err, fs.ErrNotExist):
				continue
			case err != nil:
				fmt.Fprintf(Diagnostics, "%s, perhaps a reply to %s, cannot be read: %v\n", id, d.Ref, err)
			case x.From != string(d.by.Handle) || !slices.Contains(x.Refs, d.Ref):
			case slices.Contains(answerKinds, x.Kind):
				if x.ID > d.answer.ID {
					d.answer = x
				}
			case x.ID > d.word.ID:
				d.word = x
			}
		}
	}
	return d
}

// idTime is how much of an amq message id is its time.
const idTime = len("2026-12-28T11-40-27.396Z")

// mover is whose move it is.
func (d debt) mover() agent {
	if d.answered() {
		return d.to
	}
	return d.by
}

// stop is an event after which the move of a debt is not made: its mover left, or the
// turn of it that could have made the move ended in an error or at a limit. name is the
// mover, why, and the request, so that the same is known again when the mover goes on
// and stops once more.
type stop struct {
	by   agent
	at   time.Time
	name string
}

// stopOf is the event that stopped d, false for none. An error from before the move was
// due says nothing of it: the doorbell of a request is rung before the turn that it
// starts clears the last one's error.
func (e Env) stopOf(d debt) (stop, bool) {
	m, due := d.mover(), d.OpenedAt
	if d.answered() {
		due = d.answer.Created
	}
	why, at := "left", m.departedAt()
	if at == nil {
		failed, ok := e.turnFailed(m)
		if !ok || !failed.at.After(due) {
			return stop{}, false
		}
		why, at = failed.code, &failed.at
	}
	return stop{by: m, at: *at, name: string(m.Handle) + ":" + why + ":" + d.Ref}, true
}

// standstillName is the occurrence a standstill's row is kept under: the moment
// something last moved, and every event that stopped a debt by then, so that the row
// itself says which ones its owner has heard (heardStops).
func standstillName(moved time.Time, stops []stop) string {
	name := moved.UTC().Format(time.RFC3339Nano)
	for _, s := range stops {
		name += "," + s.name
	}
	return name
}

// heardStops is when the owner of session last heard of each stop, by name, as its
// standstill rows in the Hub inbox at dir say.
func (e Env) heardStops(dir, session string) (map[string]time.Time, error) {
	entries, _, err := e.Store.QueryHubInbox(dir, store.HubInboxQuery{Epic: session, Kind: store.InboxAttention})
	if err != nil {
		return nil, err
	}
	heard := map[string]time.Time{}
	for _, x := range entries {
		name, ok := strings.CutPrefix(x.DedupeKey, attentionDedupeKey(session, x.By, attentionStandsStill, ""))
		if !ok {
			continue
		}
		for _, s := range strings.Split(name, ",")[1:] { // the first is the moment
			heard[s] = later(heard[s], x.At)
		}
	}
	return heard, nil
}

// stopsOf sorts out what stopped debts: stops is the events the owner hears of by a
// standstill, fresh the first of them that it has not heard of, nil for none, and
// quiet whether time alone tells of any debt: no event stopped it, or the owner heard
// of that and has sent the Epic a word since (said), on which nothing came. What stops
// the lead has a row of its own as it happens (lead_turn_error, lead_turn_limit,
// lead_departed).
func (e Env) stopsOf(key core.SessionKey, dir string, debts []debt, said time.Time) (stops []stop, fresh *stop, quiet bool, err error) {
	lead, err := e.leadRuleOf(key)
	if err != nil {
		return nil, nil, false, err
	}
	heard, err := e.heardStops(dir, key.SessionID)
	if err != nil {
		return nil, nil, false, err
	}
	for _, d := range debts {
		s, ok := e.stopOf(d)
		if !ok {
			quiet = true
			continue
		}
		at, told := s.at, true
		if !lead.holds(s.by) {
			stops = append(stops, s)
			at, told = heard[s.name], !heard[s.name].IsZero()
		}
		if !told {
			if fresh == nil {
				fresh = &s
			}
		} else if said.After(at) {
			quiet = true
		}
	}
	return stops, fresh, quiet, nil
}

// watchStandstill keeps epic_stands_still in the Hub inbox of session key once
// per standstill, and rings it. v is the session's view as of this look, and
// term the look's glance. A failure is logged, never counted against the
// watcher; the next look tries again.
func (e Env) watchStandstill(ctx context.Context, key core.SessionKey, v SessionView, term Terminal, tracker *attentionRingTracker) {
	e.resolveStandstillIfMoved(ctx, key, v, term)
	rec, which, body, err := e.standstill(ctx, key, v, term)
	if err != nil {
		fmt.Fprintf(Diagnostics, "whether %s stands still: %v\n", key.SessionID, err)
		return
	}
	if body == "" {
		return
	}
	kept, added, err := e.keepFencedAttentionInHub(ctx, rec, attentionStandsStill, which, body)
	if err != nil {
		fmt.Fprintf(Diagnostics, "keep %s of %s in the Hub's inbox: %v\n", attentionStandsStill, key.SessionID, err)
		return
	}
	if kept != nil && added {
		e.ringTracked(ctx, *kept, tracker)
	}
}

// obligationsComplete reports whether v carries an un-truncated, complete
// snapshot of open obligations so an empty debt list proves debts cleared.
func obligationsComplete(v SessionView) bool {
	if v.Obligations == nil || v.Limits.ObligationsOmitted > 0 {
		return false
	}
	for _, g := range v.CoverageGaps {
		if g.Kind == GapObligations || g.Kind == GapNoView {
			return false
		}
	}
	return true
}

// resolveStandstillIfMoved resolves an open standstill intervention once
// communication debts affirmatively clear (on an un-truncated obligations view)
// or verified forward activity resumes after the standstill opened. Unreadable
// or truncated evidence and blocked dialogs preserve the open intervention.
func (e Env) resolveStandstillIfMoved(ctx context.Context, key core.SessionKey, v SessionView, term Terminal) {
	st, hasState, err := e.Store.EpicStateOf(key.SessionID)
	if err != nil || !hasState {
		return
	}
	var openAt time.Time
	hasOpen := false
	for _, it := range st.Interventions {
		if it.Status == store.InterventionOpen && it.Kind == store.InterventionStandstill {
			hasOpen = true
			openAt = later(openAt, it.OpenedAt)
		}
	}
	if !hasOpen {
		return
	}
	members, err := e.sessionMembers(key)
	if err != nil {
		return
	}
	resolved := false
	debts := debtsAmong(members, v.Obligations)
	if obligationsComplete(v) && len(debts) == 0 {
		resolved = true
	} else if e.lastRecordedMove(members, debts).After(openAt) {
		resolved = true
	}
	if !resolved && term != nil {
		for _, r := range members {
			if !r.Live() {
				continue
			}
			snap, err := e.assessActivity(ctx, activityRequest{Terminal: term, Agent: &r, Block: r.BlockID, Policy: LazyScreen})
			if err != nil {
				continue
			}
			// Only an active turn with positive evidence after the standstill
			// opened (a working timestamp after openAt, or transcript growth
			// after openAt) proves forward progress; a delayed/stale unbacked
			// OSC working report predating openAt, a blocked dialog
			// (AwaitingUser), or Unknown status never clears standstill.
			if inTurn, ok := snap.Activity.(core.InTurn); ok {
				if (!inTurn.Since.IsZero() && inTurn.Since.After(openAt)) || e.tailGrewAfter(ctx, r, openAt) {
					resolved = true
					break
				}
			}
		}
	}
	if resolved {
		if err := e.resolveStandstill(ctx, key.SessionID, e.Now()); err != nil {
			fmt.Fprintf(Diagnostics, "resolve standstill of %s: %v\n", key.SessionID, err)
		}
	}
}

func (e Env) tailGrewAfter(ctx context.Context, r agent, at time.Time) bool {
	tail, ok, err := e.agentTail(ctx, r)
	return err == nil && ok && !tail.LastAt.IsZero() && tail.LastAt.After(at)
}

// standstill is what to tell the owner of session key, "" when the Epic does
// not stand still or its owner has heard of it. which names this standstill
// (standstillName), and rec is the agent whose move it is. What costs least is asked first, as this runs at every look.
func (e Env) standstill(ctx context.Context, key core.SessionKey, v SessionView, term Terminal) (rec agent, which, body string, err error) {
	none := func(err error) (agent, string, string, error) { return agent{}, "", "", err }
	members, err := e.sessionMembers(key)
	if err != nil {
		return none(err)
	}
	debts := debtsAmong(members, v.Obligations)
	if len(debts) == 0 {
		return none(nil)
	}
	moved := e.lastRecordedMove(members, debts)
	stopped := func(r agent) bool {
		_, failed := e.turnFailed(r)
		return failed || r.departedAt() != nil
	}
	if e.Now().Sub(moved) < standsStillAfter && !slices.ContainsFunc(debts, func(d debt) bool { return stopped(d.by) || stopped(d.to) }) {
		return none(nil)
	}
	st, hasState, err := e.Store.EpicStateOf(key.SessionID)
	if err != nil {
		return none(err)
	}
	if hasState && st.Stopped != nil {
		return none(nil)
	}
	if !hasState {
		if _, stopped, err := e.Store.EpicStop(key.SessionID); err != nil || stopped {
			return none(err)
		}
	}
	hub, err := e.epicHub(key.SessionID)
	if err != nil || hub == "" {
		return none(err)
	}
	asked := debts[len(debts)-1].OpenedAt
	var told time.Time
	var openHB *store.Intervention
	if hasState {
		for i := range st.Interventions {
			it := &st.Interventions[i]
			if it.Kind == store.InterventionStandstill {
				told = later(told, it.OpenedAt)
			}
			if it.Status != store.InterventionOpen {
				continue
			}
			switch it.Kind {
			case store.InterventionDialogWait, store.InterventionLeadQuestion, store.InterventionAmendment:
				return none(nil)
			case store.InterventionLeadFlag:
				if it.OpenedAt.After(asked) {
					return none(nil)
				}
			case store.InterventionHandBack:
				openHB = it
			}
		}
	}
	said, lastSeq, answered, err := e.lastExternalInput(hub.Dir(), key.SessionID)
	if err != nil {
		return none(err)
	}
	if openHB != nil {
		hbSeq, _ := e.waitSeqInHub(*openHB, hub.Dir())
		pastHB := lastSeq > 0 && (hbSeq > 0 && lastSeq > hbSeq || hbSeq == 0 && said.After(openHB.OpenedAt))
		if !pastHB || answered && openHB.OpenedAt.After(asked) {
			return none(nil)
		}
	}
	if moved = later(moved, said); told.After(moved) {
		return none(nil)
	}
	for i, d := range debts {
		debts[i] = e.withReplies(d)
	}
	debts = standing(debts)
	stops, fresh, quiet, err := e.stopsOf(key, hub.Dir(), debts, said)
	if err != nil || fresh == nil && !quiet {
		return none(err)
	}
	// Asked before who is at rest: a doorbell that lands meanwhile shows as work.
	coming := false
	for _, r := range members {
		if fresh == nil || coming || !r.Live() {
			continue
		}
		if coming, err = e.doorbellComing(r); err != nil {
			return none(fmt.Errorf("the mail of %s: %w", r.Handle, err))
		}
	}
	tails := map[core.Handle]core.Tail{}
	var running []string
	for _, r := range members {
		if !r.Live() {
			continue
		}
		rest, idle, err := e.atRest(ctx, r, term)
		if err != nil {
			return none(fmt.Errorf("%s: %w", r.Handle, err))
		}
		if !idle {
			return none(nil)
		}
		tails[r.Handle], moved = rest.tail, later(moved, rest.at)
		if rest.runs != "" {
			running = append(running, fmt.Sprintf("%s (%s) left running in the background: %s", r.Handle, cmp.Or(r.Role, "no role"), rest.runs))
		}
	}
	limit := standsStillAfter
	if len(running) > 0 {
		limit *= backgroundPatience
	}
	// A command left running may be the work, which ends with a turn of its own.
	now := fresh != nil && !coming && len(running) == 0
	if !now && e.Now().Sub(moved) < limit {
		return none(nil)
	}
	if rec = debts[0].mover(); fresh != nil {
		rec = fresh.by
	}
	return rec, standstillName(moved, stops), e.standstillBody(ctx, key, moved, debts, tails, running), nil
}

// standing is the debts that hold the Epic up: those with no answer yet, or,
// when each has one, all. An agent that has one answer may still wait for
// another.
func standing(debts []debt) []debt {
	var owed []debt
	for _, d := range debts {
		if !d.answered() {
			owed = append(owed, d)
		}
	}
	if len(owed) > 0 {
		return owed
	}
	return debts
}

// debtsAmong is the open obligations between members, the oldest first: owed
// to one that runs, by one that runs or left without having been retired as
// finished.
func debtsAmong(members []agent, open []ViewObligation) []debt {
	byHandle := map[string]agent{}
	for _, r := range members {
		byHandle[string(r.Handle)] = r
	}
	var out []debt
	for _, o := range open {
		by, okBy := byHandle[o.OwedBy]
		to, okTo := byHandle[o.OwedTo]
		if !okBy || !okTo || o.OwedBy == o.OwedTo || !to.Live() || by.departReason() == store.DepartRetired {
			continue
		}
		out = append(out, debt{ViewObligation: o, by: by, to: to})
	}
	slices.SortStableFunc(out, func(a, b debt) int { return a.OpenedAt.Compare(b.OpenedAt) })
	return out
}

// lastRecordedMove is the newest thing corex's own records say happened among
// members: a request, an adoption or a departure, or a turn's start or end.
func (e Env) lastRecordedMove(members []agent, debts []debt) time.Time {
	var at time.Time
	for _, d := range debts {
		at = later(at, d.OpenedAt)
	}
	for _, r := range members {
		if left := r.departedAt(); left != nil {
			at = later(at, *left)
			continue
		}
		at = later(at, r.adoptedAt())
		if turn := e.readTurn(r); turn != nil {
			at = later(at, turn.At)
		}
	}
	return at
}

func later(a, b time.Time) time.Time {
	if b.After(a) {
		return b
	}
	return a
}

// lastExternalInput returns the latest external input to session in the Hub at
// dir (its timestamp and seq) and whether the lead answered that entry back.
func (e Env) lastExternalInput(dir, session string) (said time.Time, seq int64, answered bool, err error) {
	entries, _, err := e.Store.QueryHubInbox(dir, store.HubInboxQuery{Epic: session})
	if err != nil {
		return time.Time{}, 0, false, err
	}
	seq = latestExternalInputSeq(entries, session)
	if seq == 0 {
		return time.Time{}, 0, false, nil
	}
	for _, x := range entries {
		switch {
		case x.Seq == seq:
			said = x.At
		case isAnswer(x) && x.InReplyTo == seq:
			answered = true
		}
	}
	return said, seq, answered, nil
}

// rest is an agent at rest: the tail of its transcript, when that last grew,
// and the commands it left running, quoted, "" for none.
type rest struct {
	tail core.Tail
	at   time.Time
	runs string
}

// atRest reports whether the live agent r does nothing itself and waits for
// nobody at its pane.
func (e Env) atRest(ctx context.Context, r agent, term Terminal) (out rest, idle bool, err error) {
	snap, err := e.assessActivity(ctx, activityRequest{Terminal: term, Agent: &r, Block: r.BlockID, Policy: LazyScreen})
	if err != nil {
		return out, false, err
	}
	prompt := false
	switch snap.Activity.(type) {
	case core.AtPrompt:
		prompt = true
	case core.Unknown:
		// A turn nothing was heard of for long, or no word at all: the
		// transcript says whether a call of it still runs.
	default:
		return out, false, nil
	}
	tail, ok, err := e.agentTail(ctx, r)
	if err != nil {
		return out, false, err
	}
	if !prompt && (len(tail.Pending) > 0 || !ok && snap.External.State == core.StateWorking && !snap.Verdict.BackgroundWork) {
		return out, false, nil
	}
	out.tail = tail
	if n := len(tail.Rows); n > 0 && !tail.Rows[n-1].At.IsZero() {
		out.at = tail.Rows[n-1].At
	} else {
		out.at = tail.LastAt // Antigravity's rows carry no time
	}
	if out.runs = snap.leftRunning(); out.runs == "" && !detect.TuningFor(string(r.Kind)).TellsBackgroundWork {
		jobs, err := e.jobsOf(r)
		if err != nil {
			return out, false, err
		}
		out.runs = quotedNames(jobs)
	}
	return out, true, nil
}

// runningNamed is how many commands of one agent a standstill's row names.
const runningNamed = 5

// quotedNames is names in one line, each quoted: another program chose them.
func quotedNames(names []string) string {
	var out []string
	for i, n := range names {
		if i == runningNamed {
			out = append(out, fmt.Sprintf("and %d more", len(names)-i))
			break
		}
		out = append(out, strconv.Quote(oneLine(n, 120)))
	}
	return strings.Join(out, ", ")
}

// jobsOf is the names of the commands r started that still run, for a harness
// whose status does not say so: the children of its process that came after
// the harness's own (harnessSettles) and are not named after the harness.
func (e Env) jobsOf(r agent) ([]string, error) {
	if r.lease == nil || r.Server != "" && !localServer(r.Server) {
		return nil, nil
	}
	read := e.Children
	if read == nil {
		read = childrenOf
	}
	children, err := read(r.lease.Incarnation.PID)
	var names []string
	for _, c := range children {
		// A helper of its own may start as late as the first turn.
		if c.After > harnessSettles && !strings.HasPrefix(c.Name, string(r.Kind)) {
			names = append(names, c.Name)
		}
	}
	return names, err
}

// child is a process another one started and that still runs, After the
// other's own start.
type child struct {
	Name  string
	After time.Duration
}

func childrenOf(pid int) ([]child, error) {
	procs, err := processChildrenOf(pid)
	if err != nil || len(procs) == 0 {
		return nil, err
	}
	began, err := processStartedAt(pid)
	if err != nil {
		return nil, err
	}
	var out []child
	for _, p := range procs {
		// One that ended since the listing is no child any more.
		if at, err := processStartedAt(p.PID); err == nil {
			out = append(out, child{p.Name, at.Sub(began)})
		}
	}
	return out, nil
}

func (e Env) standstillBody(ctx context.Context, key core.SessionKey, moved time.Time, debts []debt, tails map[core.Handle]core.Tail, running []string) string {
	stamp := func(t time.Time) string { return t.UTC().Format(time.RFC3339) }
	var b strings.Builder
	fmt.Fprintf(&b, "Epic %s stands still: none of its agents works, and nothing has moved since %s.\n", key.SessionID, stamp(moved))
	for i, d := range debts {
		if i == standstillDebts {
			fmt.Fprintf(&b, "- and %d more\n", len(debts)-i)
			break
		}
		what := fmt.Sprintf("%s %s %s", d.Kind, d.Ref, strconv.Quote(oneLine(d.Subject, 120)))
		switch {
		case d.answered():
			fmt.Fprintf(&b, "- %s (%s) has had the answer of %s (%s) since %s, and has stopped: %s.", d.to.Handle, d.to.Role, d.by.Handle, d.by.Role, stamp(d.answer.Created), what)
		default:
			fmt.Fprintf(&b, "- %s (%s) has owed %s (%s) an answer since %s: %s.", d.by.Handle, d.by.Role, d.to.Handle, d.to.Role, stamp(d.OpenedAt), what)
			if d.word.ID != "" {
				fmt.Fprintf(&b, " It last wrote about it at %s, a %s that did not close it.", stamp(d.word.Created), d.word.Kind)
			}
		}
		fmt.Fprintf(&b, " %s\n", e.howItEnded(ctx, d.mover(), tails))
	}
	for _, r := range running {
		fmt.Fprintf(&b, "- %s\n", r)
	}
	fmt.Fprintf(&b, "No agent was told. `corex epic show %s --fields members,obligations` shows it; `corex hub send %s` writes to its lead.", key.SessionID, key.SessionID)
	return b.String()
}

// howItEnded says how the last turn of r ended, as far as r's own record
// says: its transcript's last row, or what its stop hook reported.
func (e Env) howItEnded(ctx context.Context, r agent, tails map[core.Handle]core.Tail) string {
	tail, ok := tails[r.Handle]
	if !ok {
		tail, _, _ = e.agentTail(ctx, r)
	}
	stamp := func(t time.Time) string { return t.UTC().Format(time.RFC3339) }
	ended := func(how string, at time.Time, detail string) string {
		s := strings.TrimSpace("Its last turn ended " + how)
		if !at.IsZero() {
			s += " at " + stamp(at)
		}
		if detail != "" {
			s += "; harness detail (untrusted, quoted): " + strconv.Quote(oneLine(detail, 300))
		}
		return s + "."
	}
	var out string
	if n := len(tail.Rows); n > 0 && tail.Rows[n-1].Kind == "error" {
		out = ended("in an error", tail.Rows[n-1].At, tail.Rows[n-1].Text)
	} else if failed, ok := e.turnFailed(r); ok {
		out = ended(failed.how, failed.at, failed.detail)
	}
	if left := r.departedAt(); left != nil {
		return strings.TrimSpace(fmt.Sprintf("It left at %s (%s). %s", stamp(*left), cmp.Or(r.departReason(), "no reason recorded"), out))
	}
	if out != "" {
		return out
	}
	if turn := e.readTurn(r); turn != nil && turn.Phase == core.TurnIdle {
		return ended("", turn.At, "")
	}
	return "Its record does not say how its last turn ended."
}
