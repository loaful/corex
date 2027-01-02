package app

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"slices"
	"strconv"
	"time"

	"github.com/loaful/corex/internal/amq"
	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/rex"
	"github.com/loaful/corex/internal/store"
	"github.com/loaful/corex/internal/transcript"
)

// The watchdog's second look at every live agent of a led session,
// mail or no mail: the agent's own transcript, for what no hook reports
// because the turn has not ended: a tool call with no result (hung) and a
// working agent whose transcript stopped growing (stalled). A turn that ends
// in an error or a limit is reported by its stop hook (reportTurnError), with
// the harness's own reason. Only the harness's structural flags are read
// (core.Assess); the rows go to the lead verbatim, as quoted data, and
// it decides what they mean. Each finding is told once (store.HealthMark).

func (e Env) healthWithTracker(ctx context.Context, orch agent, s Session, term Terminal, rec agent, tracker *attentionRingTracker) error {
	tail, ok, err := e.agentTail(ctx, rec)
	if err != nil || !ok {
		return err
	}
	working := false
	assessed := false
	var snap activitySnapshot
	if s, err := e.assessActivity(ctx, activityRequest{Terminal: term, Agent: &rec, Block: rec.BlockID, Policy: NoScreen}); err == nil {
		assessed = true
		snap = s
		switch a := snap.Activity.(type) {
		case core.InTurn:
			working = true
		case core.Unknown:
			working = a.Why == "stale_quiet"
		case core.AwaitingUser:
			// Its open call waits for the user, who was told (tellDialog).
			if a.Dialog() {
				return nil
			}
		}
	}
	h := core.Assess(tail, working, e.Now())
	if assessed && !h.Stalled && rec.Handle == orch.Handle {
		// Resolve lead_stalled only on affirmative recovery (active non-stalled
		// turn or settled prompt with positive at-rest or post-stall turn
		// evidence); unreadable status, Unknown, or AwaitingUser never clears
		// an open stall.
		if st, ok, serr := e.Store.EpicStateOf(rec.SessionID); serr == nil && ok {
			var openAt time.Time
			hasOpen := false
			for _, it := range st.Interventions {
				if it.Status == store.InterventionOpen && it.Kind == store.InterventionLeadStalled && it.By == rec.Handle {
					hasOpen = true
					openAt = later(openAt, it.OpenedAt)
				}
			}
			if hasOpen {
				recovered := false
				switch snap.Activity.(type) {
				case core.InTurn:
					recovered = true
				case core.AtPrompt:
					recovered = snap.External.State.AtRest() || (snap.Turn != nil && snap.Turn.At.After(openAt))
				}
				if recovered {
					if rerr := e.resolveLeadStalled(ctx, rec.SessionID, rec.Handle, e.incarnationOf(rec.Handle), e.Now()); rerr != nil {
						fmt.Fprintf(Diagnostics, "resolve lead_stalled of %s: %v\n", rec.SessionID, rerr)
					}
				}
			}
		}
	}
	if h.Hung == nil && !h.Stalled {
		return nil
	}
	screen := e.screenLines(ctx, term, rec)
	desktop, err := e.tellFindings(ctx, orch, s, rec, tail, h, screen)
	for _, text := range desktop {
		e.desktop(ctx, rec.pane(), "corex", text)
	}
	// Forward a fresh stall of the session's lead to its Hub inbox outside
	// LockHealth, independent of whether a peer notice succeeded, keyed by
	// lease epoch and the transcript's last row time (never historical LastStallAt).
	if h.Stalled && rec.Handle == orch.Handle && !tail.LastAt.IsZero() {
		e.noteLeadStalled(ctx, rec, tail.LastAt, tracker)
	}
	return err
}

func (e Env) noteLeadStalled(ctx context.Context, rec agent, lastAt time.Time, tracker *attentionRingTracker) {
	key := fmt.Sprintf("e%d:%s", rec.lease.Epoch, lastAt.UTC().Format(time.RFC3339Nano))
	body := fmt.Sprintf("%s (%s), lead of Epic %s, appears stalled in its turn (last transcript row at %s). Check `corex epic show %s --fields lifecycle,hand_back,members,progress`.",
		rec.Handle, rec.Role, rec.SessionID, lastAt.UTC().Format(time.RFC3339), rec.SessionID)
	kept, added, err := e.keepFencedAttentionInHub(ctx, rec, attentionLeadStalled, key, body)
	if err != nil {
		fmt.Fprintf(Diagnostics, "keep %s of %s in the Hub's inbox: %v\n", attentionLeadStalled, rec.Handle, err)
		return
	}
	if kept != nil && added {
		e.ringTracked(ctx, *kept, tracker)
	}
}

// tellFindings tells each finding of h not yet told about rec's agent run,
// and records it only once it is sent, so a failed send is tried again on
// the next poll. Rex is read before and the desktop told after, never under
// LockHealth; it returns what the desktop should hear.
func (e Env) tellFindings(ctx context.Context, orch agent, s Session, rec agent, tail core.Tail, h core.Health, screen []string) (desktop []string, err error) {
	unlock, err := e.Store.LockHealth(ctx, rec.BlockID)
	if err != nil {
		return nil, err
	}
	defer unlock()
	mark, err := e.Store.HealthMark(rec.BlockID)
	if err != nil {
		return nil, err
	}
	if key := turnKey(rec); mark.HealthBy != key {
		// Another run's findings: this run starts clean.
		mark.HealthBy, mark.LastHungID, mark.LastStallAt = key, "", time.Time{}
	}
	if h.Hung != nil && h.Hung.ToolID != mark.LastHungID {
		text, err := e.healthNotice(ctx, orch, s, rec, core.NoticeToolHung, tail, h, screen)
		if err != nil {
			return desktop, err
		}
		desktop = append(desktop, text...)
		mark.LastHungID = h.Hung.ToolID
		if err := e.Store.PutHealthMark(rec.BlockID, mark); err != nil {
			return desktop, err
		}
	}
	if h.Stalled && !tail.LastAt.Equal(mark.LastStallAt) {
		text, err := e.healthNotice(ctx, orch, s, rec, core.NoticeStalled, tail, h, screen)
		if err != nil {
			return desktop, err
		}
		desktop = append(desktop, text...)
		mark.LastStallAt = tail.LastAt
		if err := e.Store.PutHealthMark(rec.BlockID, mark); err != nil {
			return desktop, err
		}
	}
	return desktop, nil
}

// healthNotice mails the finding in rec's name to the lead; a finding
// about the lead itself goes to a live agent of another model family,
// or, when there is none, to the user's desktop: it returns that text for the
// caller to show once it holds no lock.
func (e Env) healthNotice(ctx context.Context, orch agent, s Session, rec agent, code string, tail core.Tail, h core.Health, screen []string) (desktop []string, err error) {
	subject, body := core.HealthNotice(peerOf(rec), code, tail, h, screen, e.Now())
	to, ok := e.findingRecipient(s, rec, orch)
	if !ok {
		e.wdLog(orch, rec, "notice-desktop", "", code+": no other family in the session")
		return []string{string(rec.Handle) + ": " + code + ", and no agent of another model family is in the session"}, nil
	}
	if to != orch.Handle {
		body += "\n\nSent to you because the finding is about the lead " + string(orch.Handle) + " itself."
	}
	if err := e.sendSystem(ctx, rec.Handle, to, subject, body); err != nil {
		return nil, err
	}
	e.wdLog(orch, rec, "notice", "", fmt.Sprintf("%s -> %s (%d rows)", code, to, len(tail.Rows)))
	return nil, nil
}

// turnKey names one agent run in a pane: a new agent in the same pane, or a
// new session of the same agent, does not inherit its predecessor's mark.
func turnKey(rec agent) string {
	return string(rec.Handle) + "/" + rec.Session()
}

// flagged reports whether rec's own last turn ended in an error recently
// enough that it may still be unable to act (a usage limit on its account);
// its next turn, or core.StalledFor, ends that.
func (e Env) flagged(rec agent) bool {
	te, ok, err := e.Store.TurnError(rec.Handle)
	return err == nil && ok && te.By == turnKey(rec) && e.Now().Sub(te.At) < core.StalledFor
}

// agentTail is rec's transcript tail for the watchdog: the file its harness
// reported when the lease was taken, else the one its session names in the
// harness's directories.
func (e Env) agentTail(ctx context.Context, rec agent) (core.Tail, bool, error) {
	if l := rec.lease; l != nil && l.TranscriptPath != "" {
		t, ok, err := transcript.ReadPath(ctx, l.TranscriptPath, rec.Kind, core.TailRows)
		if err == nil && ok {
			return t, true, nil
		}
		if err := ctx.Err(); err != nil {
			return core.Tail{}, false, err
		}
		if err != nil {
			fmt.Fprintf(Diagnostics, "the session file %s reported: %v; reading its harness's directory\n", rec.Handle, err)
		}
	}
	return transcript.Read(ctx, e.harnessDirs(), rec.Kind, rec.Session(), core.TailRows)
}

func (e Env) readHookTail(ctx context.Context, kind core.Kind, in HookInput, rec agent) (core.Tail, bool) {
	if path, err := in.transcript(); err == nil && path != "" {
		if t, ok, err := transcript.ReadPath(ctx, path, kind, core.TailRows); err == nil && ok {
			return t, true
		}
	}
	sid := in.SessionID
	if sid == "" {
		sid = rec.Session()
	}
	t, ok, err := transcript.Read(ctx, e.harnessDirs(), kind, sid, core.TailRows)
	if err != nil {
		return core.Tail{}, false
	}
	return t, ok
}

// codexTurnError reports whether a Codex Stop hook is ending an errored turn.
// Codex runs Stop on normal completion and on a turn error alike, after
// writing the error row to its rollout; an error it recovered from within
// the turn is followed by more rows, so only a last row that is the turn's
// own error counts. A Stop after a turn that wrote no row finds the earlier
// turn's error last again: a row already told for this agent run
// (store.CodexErrorTold, which the hook alone writes, lock-free) is not an
// error of this turn.
func (e Env) codexTurnError(ctx context.Context, loc Location, in HookInput) (detail string, ok bool) {
	rec, has, _ := e.agentIn(loc)
	if has && e.recordFit(core.Codex, rec, in) == foreign {
		rec = agent{} // another agent's rollout is not this hook's
	}
	tail, found := e.readHookTail(ctx, core.Codex, in, rec)
	if !found || len(tail.Rows) == 0 {
		return "", false
	}
	last := tail.Rows[len(tail.Rows)-1]
	if !last.Error || last.Kind != "error" {
		return "", false
	}
	if in.TurnID != "" && last.ToolID != "" && last.ToolID != in.TurnID {
		return "", false
	}
	if rec.Handle != "" {
		// Every field the rollout gives the row: its ordinal, its time, and
		// its turn tell two rows apart even when their text is the same.
		sum := sha256.Sum256([]byte(last.Text))
		told := store.CodexErrorTold{By: turnKey(rec), Row: last.ID, At: last.At, Turn: last.ToolID, Digest: hex.EncodeToString(sum[:])}
		if was, ok, err := e.Store.CodexErrorTold(rec.Handle); err == nil && ok && was.By == told.By && was.Row == told.Row && was.At.Equal(told.At) && was.Turn == told.Turn && was.Digest == told.Digest {
			return "", false
		}
		if err := e.Store.PutCodexErrorTold(rec.Handle, told); err != nil {
			fmt.Fprintf(Diagnostics, "note the Codex error told for %s: %v\n", rec.Handle, err)
		}
	}
	return last.Text, true
}

// clearTurnError ends the pane agent's error and limit marks when a new turn
// of it starts or ends normally, touching disk only when one is set. A hook
// from another agent (a `claude -p` the pane's agent runs, a Codex thread of a
// shared daemon) leaves them alone. Clearing a mark ends the fault segment
// that mark recorded: the lead's interventions of it are resolved as recovered.
//
// The recovery is committed to the Epic's state before the mark that witnesses
// the segment is discarded: a commit that fails leaves the mark set, so the
// next healthy hook of the agent records the same recovery instead of the
// segment being left open to be escalated as still broken.
func (e Env) clearTurnError(ctx context.Context, kind core.Kind, loc Location, in HookInput) {
	rec, ok, err := e.agentIn(loc)
	if err != nil || !ok || e.recordFit(kind, rec, in) == foreign {
		return
	}
	_, hasError, _ := e.Store.TurnError(rec.Handle)
	_, hasLimit, _ := e.Store.TurnLimit(rec.Handle)
	hasStalled := false
	if st, ok, err := e.Store.EpicStateOf(rec.SessionID); err == nil && ok {
		hasStalled = slices.ContainsFunc(st.Interventions, func(it store.Intervention) bool {
			return it.Status == store.InterventionOpen && it.Kind == store.InterventionLeadStalled && it.By == rec.Handle
		})
	}
	if !hasError && !hasLimit && !hasStalled {
		return
	}
	if hasStalled {
		if err := e.resolveLeadStalled(ctx, rec.SessionID, rec.Handle, e.incarnationOf(rec.Handle), e.Now()); err != nil {
			fmt.Fprintf(Diagnostics, "resolve lead_stalled of %s: %v\n", rec.SessionID, err)
		}
	}
	if !hasError && !hasLimit {
		return
	}
	if err := e.resolveFaultInterventions(ctx, rec.SessionID, rec.Handle, e.incarnationOf(rec.Handle), e.Now()); err != nil {
		fmt.Fprintf(Diagnostics, "resolve the fault interventions of %s: %v\n", rec.SessionID, err)
		return
	}
	if hasError {
		_ = e.Store.ClearTurnError(rec.Handle)
	}
	if hasLimit {
		_ = e.Store.ClearTurnLimit(rec.Handle)
	}
}

// reportTurnError tells the agent that should act (core.ErrorRecipient) that
// rec's turn ended in an error or hit a limit, with the harness's own reason
// and the last transcript rows. A stop hook runs once per turn, so it is
// reported once; when the mail cannot be sent, the user's desktop hears.
func (e Env) reportTurnError(ctx context.Context, kind core.Kind, loc Location, in HookInput, code, detail string) error {
	rec, ok, err := e.agentIn(loc)
	if err != nil {
		return err
	}
	// The pane's agent only, as announce decides it: a hook from another
	// agent that cannot be adopted here reports nothing in its name.
	f := own
	if ok {
		f = e.recordFit(kind, rec, in)
	}
	if !ok || !rec.Adopted() || f != own {
		a, adopted, _ := e.adoptOnce(ctx, kind, loc, in)
		switch {
		case adopted:
			rec, ok = a.Agent, true
		case f == foreign:
			return nil
		}
	}
	if !ok || !rec.Live() {
		return nil
	}
	tail, _ := e.readHookTail(ctx, kind, in, rec)
	if detail == "" {
		if h := core.Assess(tail, false, e.Now()); len(h.Errors) > 0 {
			detail = h.Errors[len(h.Errors)-1].Text
		}
	}
	summary := string(rec.Handle) + ": " + code
	if detail != "" {
		summary += ": " + detail
	}
	switch code {
	case core.NoticeTurnError:
		if err := e.markTurnErrorDetail(ctx, rec, detail); err != nil {
			// Unmarked, the agent would be routed further error notices
			// though it may be unable to act: the user hears instead.
			e.desktop(ctx, rec.pane(), "corex", summary+" (turn-error flag failed: "+err.Error()+")")
			return err
		}
	case core.NoticeTurnLimit:
		if err := e.markTurnLimit(ctx, rec, detail); err != nil {
			fmt.Fprintf(Diagnostics, "turn-limit mark for %s: %v\n", rec.Handle, err)
		}
	}
	e.coordinatorStopped(ctx, rec)
	peers, byHandle, crewLead := e.sessionPeersForError(rec)
	to, why, found := core.ErrorRecipient(e.leadPeer(rec), peers, crewLead, code, func(h core.Handle) bool {
		cand, ok := byHandle[h]
		return ok && e.flagged(cand)
	})
	if !found {
		e.desktop(ctx, rec.pane(), "corex", summary)
		return nil
	}
	subject, body := core.ErrorNotice(peerOf(rec), code, detail, why, tail)
	// The mail leaves the desktop the end of the hook's budget: a send that
	// takes it all would leave the fallback none.
	mctx, cancel := reserveFor(ctx, desktopReserve)
	err = e.sendSystem(mctx, rec.Handle, to.Handle, subject, body)
	cancel()
	if err != nil {
		e.desktop(ctx, rec.pane(), "corex", summary+" (mail to "+string(to.Handle)+" failed)")
		return err
	}
	return nil
}

// coordinatorStopped has the askers of the tasks that wait for rec, a Coordinator
// whose turn ended in an error or at a limit, told so (owedWords), by a process that
// outlives the hook.
func (e Env) coordinatorStopped(ctx context.Context, rec agent) {
	if !rec.holds(rec.Project) {
		return
	}
	if _, stands, err := e.appointed(rec.Project); err != nil {
		fmt.Fprintf(Diagnostics, "the appointment of the project %s: %v\n", rec.Project.Name, err)
	} else if stands {
		e.startProjectKeeper(ctx, rec.Project.Hub)
	}
}

// failedTurn is how a turn ended that did not end by itself: the code its stop hook
// reported, at which moment, in words, and with what detail of its harness.
type failedTurn struct {
	code        string
	at          time.Time
	how, detail string
}

// turnFailed is how rec's last turn ended, as its stop hook reported it, when it
// ended in an error or at a limit; its next turn clears that.
func (e Env) turnFailed(rec agent) (failedTurn, bool) {
	if te, ok, err := e.Store.TurnError(rec.Handle); err == nil && ok && te.By == turnKey(rec) {
		return failedTurn{code: core.NoticeTurnError, at: te.At, how: "in an error", detail: te.Detail}, true
	}
	if tl, ok, err := e.Store.TurnLimit(rec.Handle); err == nil && ok && tl.By == turnKey(rec) {
		return failedTurn{code: core.NoticeTurnLimit, at: tl.At, how: "at a limit of its harness", detail: tl.Detail}, true
	}
	return failedTurn{}, false
}

// quotedDetail is a harness's own words in one line, quoted, "" for none.
func quotedDetail(detail string) string {
	if detail == "" {
		return ""
	}
	return strconv.Quote(oneLine(detail, 300))
}

// doorbellComing reports whether a doorbell is on its way to the live agent rec:
// mail that wakes it is unread, and no turn of it has run since it was told of that
// mail, or nothing has told it yet. A doorbell counts as rung before the turn that
// it starts is recorded, and one that was told in a turn and did not read is not
// rung for it again.
func (e Env) doorbellComing(rec agent) (bool, error) {
	root, h := e.Paths.Root(), string(rec.Handle)
	ids, err := amq.Unread(root, h)
	if err != nil || len(ids) == 0 {
		return false, err
	}
	told, err := e.Store.Announced(rec.Handle)
	if err != nil {
		return false, err
	}
	turn := e.readTurn(rec)
	starting := turn != nil && turn.Phase == core.TurnIdle && told.At.After(turn.At)
	for _, id := range ids {
		if told.IDs[id] && !starting {
			continue
		}
		x, err := amq.ReadHeader(root, h, amq.BoxUnread, id)
		if errors.Is(err, fs.ErrNotExist) {
			continue // read, or refused to it, meanwhile
		} else if err != nil {
			fmt.Fprintf(Diagnostics, "whether %s rings %s: %v\n", id, h, err)
			continue
		}
		if wakes(x.Passive(), x.Priority) {
			return true, nil
		}
	}
	return false, nil
}

// desktopReserve is what a hook keeps of its budget for the desktop when
// the mail before it fails.
const desktopReserve = 500 * time.Millisecond

// reserveFor is ctx ending reserve (at most a third of what is left) before
// ctx's deadline; ctx itself when it has none.
func reserveFor(ctx context.Context, reserve time.Duration) (context.Context, context.CancelFunc) {
	dl, ok := ctx.Deadline()
	if !ok {
		return context.WithCancel(ctx)
	}
	return context.WithDeadline(ctx, dl.Add(-min(reserve, time.Until(dl)/3)))
}

// markTurnError records that rec's turn ended in an error, for flagged.
func (e Env) markTurnError(ctx context.Context, rec agent) error {
	return e.markTurnErrorDetail(ctx, rec, "")
}

func (e Env) markTurnErrorDetail(ctx context.Context, rec agent, detail string) error {
	return e.writeOccupied(ctx, rec, func() error {
		return e.Store.PutTurnError(rec.Handle, store.TurnError{At: e.Now().UTC(), By: turnKey(rec), Detail: oneLine(detail, 300)})
	})
}

// markTurnLimit records that rec's turn hit a harness limit, separate from
// TurnError so turn_limit never marks an agent flagged for routing (F5).
func (e Env) markTurnLimit(ctx context.Context, rec agent, detail string) error {
	return e.writeOccupied(ctx, rec, func() error {
		return e.Store.PutTurnLimit(rec.Handle, store.TurnLimit{At: e.Now().UTC(), By: turnKey(rec), Detail: oneLine(detail, 300)})
	})
}

// sessionPeersForError reads only stored records (no Rex IPC inside the stop
// hook budget): peers in rec's session via together(), and rec's crew lead from
// its session's crew (sessionCrew) and rec.Cwd. An agent its role does not
// supervise (RoleCaps) is never told of another's error, and its own goes to
// the desktop: no worker hears of it.
func (e Env) sessionPeersForError(rec agent) ([]core.Peer, map[core.Handle]agent, string) {
	if !core.RoleCaps(rec.Role).Supervised {
		return nil, nil, ""
	}
	recs, err := e.agents()
	if err != nil {
		return nil, nil, ""
	}
	rule, err := e.leadRuleOf(rec.Endpoint().Session())
	if err != nil {
		return nil, nil, ""
	}
	byHandle := make(map[core.Handle]agent, len(recs))
	var peers []core.Peer
	for _, r := range recs {
		if !r.Live() || r.Handle == rec.Handle || !together(r, rec) || !core.RoleCaps(r.Role).Supervised {
			continue
		}
		byHandle[r.Handle] = r
		peers = append(peers, leadPeerOf(r, rule))
	}
	crewLead := ""
	if name := e.sessionCrew(rec.SessionID, rec.Role); name != "" && e.Crews != nil {
		if c, ok, err := e.Crews(rec.Cwd).Crew(name); err == nil && ok {
			crewLead = c.Lead
		}
	}
	return peers, byHandle, crewLead
}

// findingRecipient is who hears a watchdog finding about rec: the
// lead, or, for a finding about the lead itself, a live agent
// of another model family in s. ok is false when the finding is about the
// lead and no such agent exists: the caller tells the desktop.
func (e Env) findingRecipient(s Session, rec, orch agent) (to core.Handle, ok bool) {
	if rec.Handle != orch.Handle {
		return orch.Handle, true
	}
	other, ok := e.otherFamily(s, rec, orch)
	return other.Handle, ok
}

// otherFamily finds a live agent in s of a model family other than rec's and
// the lead's, whose own last turn did not end in an error. Only a crew
// member (RoleCaps) takes over a stalled goal.
func (e Env) otherFamily(s Session, rec, orch agent) (agent, bool) {
	recs, err := e.agents()
	if err != nil {
		return agent{}, false
	}
	for _, r := range recs {
		if r.Live() && s.holds(r) && core.RoleCaps(r.Role).Crew() && r.Kind != rec.Kind && r.Kind != orch.Kind && r.Handle != rec.Handle && !e.flagged(r) {
			return r, true
		}
	}
	return agent{}, false
}

// sendSystem mails a report or notice in from's name as system mail
// (amq.SystemLabel), which the bounce check never reads as from's own.
func (e Env) sendSystem(ctx context.Context, from, to core.Handle, subject, body string) error {
	return e.sendAs(ctx, from, to, true, "--kind", "status", "--notify", "wake", "--priority", "normal", "--labels", amq.SystemLabel, "--subject", subject, "--body", body)
}

// notify shows text on the user's desktop. A click on the notice leads to
// pane, where the user has something to do about it; the zero pane is for one
// that is about none. When Rex cannot show it from there, it is shown as one
// that leads nowhere. Its error says the user was not shown it: errDesktopOff
// when COREX_NO_DESKTOP is set.
func (e Env) notify(ctx context.Context, pane Location, title, text string) error {
	if e.Notify != nil {
		return e.Notify(pane, title, text)
	}
	if desktopOS == "darwin" && pane.Block != "" && os.Getenv("COREX_NO_DESKTOP") == "" {
		err := e.notifyFrom(ctx, pane, title, text)
		if err == nil {
			return nil
		}
		fmt.Fprintf(Diagnostics, "desktop notice %q leads to no pane: %v\n", title, err)
	}
	return notifyDesktop(ctx, title, text)
}

// paneNoticeFor bounds the try to show a notice from its pane: one whose
// program does not stop drawing for so long gets none.
const paneNoticeFor = 2 * time.Second

// notifyFrom shows the notice from pane (rex.Client.Notify), in at most half of
// what ctx leaves: the notifier it falls back to needs the rest, and has at
// least desktopReserve. With less than that for each the pane is not asked. Its
// error says that nothing was shown, so a notice is never shown twice.
func (e Env) notifyFrom(ctx context.Context, pane Location, title, text string) error {
	on, err := e.rexOf(pane.Server)
	if err != nil {
		return err
	}
	most := paneNoticeFor
	if dl, ok := ctx.Deadline(); ok {
		most = min(most, (time.Until(dl)-rex.CancelGrace)/2)
	}
	if most < desktopReserve {
		return errors.New("no time to ask its pane")
	}
	ctx, cancel := context.WithTimeout(ctx, most)
	defer cancel()
	return on.Notify(ctx, pane.Block, title, text)
}

// desktop is notify for an alert nothing retries. A notification that cannot
// be shown is logged: the desktop is often the last place an alert goes, so
// its failure is the one left to read.
func (e Env) desktop(ctx context.Context, pane Location, title, text string) {
	if err := e.notify(ctx, pane, title, text); err != nil && !errors.Is(err, errDesktopOff) {
		fmt.Fprintf(Diagnostics, "desktop notice %q not shown: %v\n", title, err)
	}
}
