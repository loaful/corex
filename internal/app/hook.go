package app

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/loaful/corex/internal/amq"
	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/install"
	"github.com/loaful/corex/internal/rex"
	"github.com/loaful/corex/internal/store"
)

// Hook event names, as installed on the command line.
const (
	EventSessionStart = "session-start"
	EventPrompt       = "user-prompt-submit"
	EventPostTool     = "post-tool-use"
	// EventPreInvocation is Antigravity's hook before each model call.
	EventPreInvocation = "pre-invocation"
	EventStop          = "stop"
	EventStopFailure   = "stop-failure"
	EventSessionEnd    = "session-end"
	// EventMail and EventSettle come from Pi's extension: its inbox watcher
	// saw mail, and a run is about to settle (agent_before_settle).
	EventMail   = "mail"
	EventSettle = "settle"
)

// Reply is what a hook tells the agent. Notice, when set, is added to the
// agent's context; on a Stop hook it keeps the turn going with Notice as the
// reason. StopReason, when set on a Claude Code Stop reply with Notice empty,
// ends the turn with {"continue":false,"stopReason":...}. Render turns it into
// the harness's output format.
type Reply struct {
	Notice string
	// StopReason ends a Claude Code Stop turn via continue:false; Render
	// ignores it for every other harness and event, and whenever Notice is set.
	StopReason string
	// Inbox is the directory an in-process integration watches for mail;
	// set on session-start for such agents.
	Inbox string
	// Title, when set, is the agent's pane label for its harness to show as
	// its own conversation title (see syncTitle).
	Title string
}

// Ignored reports whether a hook comes from a session the adapter never
// seats, decided from the payload alone, before any state is read or any
// prerequisite is looked for:
//   - Claude Code and Codex subagents carry a non-empty agent_id (never gate
//     on agent_type, which main `claude --agent` sessions may also carry).
//   - Codex internal memory workers send transcript_path: null
//     (https://github.com/openai/codex/issues/52442).
//   - Antigravity subagents carry a non-empty parentConversationId
//     (forward-compatible alongside the brain-directory fallback in Env.Hook).
//   - Pi headless in-process subagents (createAgentSession) send has_ui: false.
func Ignored(event string, kind core.Kind, in HookInput) bool {
	switch kind {
	case core.Claude:
		if in.AgentID != "" {
			if event == EventSessionStart || event == EventSessionEnd {
				fmt.Fprintf(Diagnostics, "ignored Claude subagent %s (session %s, %s)\n", in.AgentID, in.SessionID, event)
			}
			return true
		}
	case core.Codex:
		if in.AgentID != "" {
			if event == EventSessionStart || event == EventSessionEnd {
				fmt.Fprintf(Diagnostics, "ignored Codex subagent %s (session %s, %s)\n", in.AgentID, in.SessionID, event)
			}
			return true
		}
		if bytes.Equal(bytes.TrimSpace(in.TranscriptPath), []byte("null")) {
			if event == EventSessionStart || event == EventSessionEnd {
				fmt.Fprintf(Diagnostics, "ignored Codex session without transcript %s (%s)\n", in.SessionID, event)
			}
			return true
		}
	case core.Agy:
		if in.ParentConversationID != "" {
			if event == EventSessionStart || event == EventSessionEnd {
				fmt.Fprintf(Diagnostics, "ignored Agy subagent %s of %s (%s)\n", cmp.Or(in.SessionID, in.ConversationID), in.ParentConversationID, event)
			}
			return true
		}
	case core.Pi:
		if in.HasUI != nil && !*in.HasUI {
			if event == EventSessionStart || event == EventSessionEnd {
				fmt.Fprintf(Diagnostics, "ignored headless Pi session %s (%s)\n", in.SessionID, event)
			}
			return true
		}
	}
	return false
}

// Hook runs one agent hook.
func (e Env) Hook(ctx context.Context, event string, kind core.Kind, loc Location, in HookInput) (Reply, error) {
	in = normalize(kind, in)
	if Ignored(event, kind, in) {
		return Reply{}, nil
	}
	if kind == core.Claude {
		var shown bool
		if loc, in, shown = e.jobLocation(ctx, event, loc, in); !shown {
			return Reply{}, nil
		}
	}
	// An Antigravity subagent is a conversation of its own inside its
	// parent's process, with hooks of its own: it is not the pane's agent.
	if kind == core.Agy && e.agySubagent(in.SessionID) {
		return Reply{}, nil
	}
	// A Pi in-process subagent (createAgentSession) shares the parent's
	// process and REX_BLOCK; if its hook arrives without has_ui=false, ignore
	// it before adoption, turn updates, or mail announcement.
	if kind == core.Pi && e.piInProcessSubagent(event, loc, in) {
		return Reply{}, nil
	}
	// A harness that a command started under the pane's live agent (its tool
	// shell's `codex exec`, `claude -p`, `agy -p`, `pi -p`) inherited the
	// pane's REX_BLOCK: none of its hooks speaks for the pane (F14).
	if owner, nested := e.startedUnderOwner(kind, loc); nested {
		if event == EventSessionStart || event == EventSessionEnd {
			fmt.Fprintf(Diagnostics, "ignored %s %s started under %s's agent (pid %d) in its pane (%s)\n", kind, in.SessionID, owner.Handle, owner.pid(), event)
		}
		return Reply{}, nil
	}
	switch event {
	case EventSessionStart, EventPrompt, EventPreInvocation:
		// A new turn or session: the agent can act again.
		e.clearTurnError(ctx, kind, loc, in)
	}
	switch event {
	case EventSessionStart:
		return e.sessionStart(ctx, kind, loc, in)
	case EventPrompt:
		return e.announce(ctx, kind, loc, in, event, core.PromptSubmitted, onPrompt)
	case EventPreInvocation:
		// Antigravity has no prompt hook; its first model call after a prompt
		// (invocationNum == 0) is PromptSubmitted, while positive or omitted
		// invocationNum stays ToolFinished. Window notes still ride on every call.
		return e.announce(ctx, kind, loc, in, event, preInvocationEvent(in), onModelCall)
	case EventPostTool:
		if kind == core.Pi {
			return Reply{}, e.refreshTurnWorking(ctx, kind, loc, in)
		}
		return e.announce(ctx, kind, loc, in, event, core.ToolFinished, onToolCall)
	case EventStopFailure:
		detail := joinNotices(in.Error, in.ErrorDetails, in.LastAssistantMessage)
		if err := e.reportTurnError(ctx, kind, loc, in, core.NoticeTurnError, detail); err != nil {
			fmt.Fprintf(Diagnostics, "report turn error: %v\n", err)
		}
		e.recordTurnIdleAt(ctx, kind, loc, in)
		if err := e.SuperviseWaker(ctx, kind, loc, in); err != nil {
			fmt.Fprintf(Diagnostics, "supervise waker: %v\n", err)
		}
		return Reply{}, nil
	case EventStop, EventSettle:
		if code, detail, abnormal := e.abnormalStop(ctx, kind, loc, in); abnormal {
			if code != "" {
				if err := e.reportTurnError(ctx, kind, loc, in, code, detail); err != nil {
					fmt.Fprintf(Diagnostics, "report turn error: %v\n", err)
				}
			}
			e.recordTurnIdleAt(ctx, kind, loc, in)
			if err := e.SuperviseWaker(ctx, kind, loc, in); err != nil {
				fmt.Fprintf(Diagnostics, "supervise waker: %v\n", err)
			}
			return Reply{}, nil
		}
		e.clearTurnError(ctx, kind, loc, in)
		r, err := e.announce(ctx, kind, loc, in, event, core.TurnEnding, onTurnEnd)
		if err != nil {
			return r, err
		}
		// Supervision is housekeeping: its failure must not change the reply.
		if err := e.SuperviseWaker(ctx, kind, loc, in); err != nil {
			fmt.Fprintf(Diagnostics, "supervise waker: %v\n", err)
		}
		return r, nil
	case EventSessionEnd:
		return Reply{}, e.Depart(ctx, loc, in)
	case EventMail:
		// Pi's watcher turns a notice into a turn of its own; window notes
		// and bounces wait for its next run instead.
		return e.announce(ctx, kind, loc, in, event, core.PromptSubmitted, onMail)
	}
	return Reply{}, fmt.Errorf("unknown hook event %q", event)
}

// normalize maps a harness's payload onto the fields the adapter reads.
// Antigravity names the session conversationId. Live probing on agy v1.5.18
// showed that Stop's continuationActive stays false even on executionNum=1
// after a {"decision":"continue"} reply (both -p and interactive -i), so
// treating every agy Stop as already continued remains the safe loop guard:
// Stop blocks only for mail never yet announced and cannot loop.
func normalize(kind core.Kind, in HookInput) HookInput {
	if kind == core.Agy {
		if in.SessionID == "" {
			in.SessionID = in.ConversationID
		}
		if in.Prompt == "" {
			in.Prompt = in.LastUserInput
		}
		in.StopHookActive = true
	}
	return in
}

func (e Env) abnormalStop(ctx context.Context, kind core.Kind, loc Location, in HookInput) (code, detail string, abnormal bool) {
	detail = joinNotices(in.TerminationReason, in.ErrorMessage, in.Error)
	switch core.ClassifyStop(in.TerminationReason, in.Outcome) {
	case core.StopCancelled:
		return "", "", true
	case core.StopLimit:
		return core.NoticeTurnLimit, detail, true
	case core.StopError:
		if detail == "" {
			detail = in.Outcome
		}
		return core.NoticeTurnError, detail, true
	}
	if kind == core.Codex {
		if detail, ok := e.codexTurnError(ctx, loc, in); ok {
			return core.NoticeTurnError, detail, true
		}
	}
	return "", "", false
}

func (e Env) sessionStart(ctx context.Context, kind core.Kind, loc Location, in HookInput) (Reply, error) {
	a, err := e.adopt(ctx, loc, kind, in)
	if errors.Is(err, ErrStartedInPane) {
		// Not the pane's agent, and nothing is wrong: it gets no identity.
		fmt.Fprintf(Diagnostics, "%v\n", err)
		return Reply{}, nil
	}
	if dup, ok := refusedDuplicate(err); ok {
		// Another pane runs this conversation: this one is told it has no
		// identity, and why.
		return Reply{Notice: dup.Error()}, nil
	}
	if hr, ok := refusedHub(err); ok {
		// Refused admission (C25): no identity, and the agent hears why.
		return Reply{Notice: hr.Notice}, nil
	}
	if err != nil {
		return Reply{}, err
	}
	unread := e.filterStillUnread(a.Agent, a.unreadMail)
	mail, merr := e.mailSentence(unread)
	if merr != nil {
		// Deliver the identity reply without an invalid mail sentence (§1
		// Outputs / S5), report the failure, and leave mail unannounced.
		fmt.Fprintf(Diagnostics, "render start mail notice for %s: %v\n", a.Agent.Handle, merr)
	}
	parts := e.identityParts(ctx, a, mail)
	if drift := e.hookDrift(kind); drift != "" {
		// Inline in the tail, ahead of a lead's Goal and Grant lines,
		// which end the notice.
		fmt.Fprintf(Diagnostics, "%s\n", drift)
		parts.Tail = strings.TrimSuffix(drift+"\n\n"+parts.Tail, "\n\n")
	}
	r := Reply{Notice: core.StartNotice(parts), Title: e.syncTitle(ctx, kind, EventSessionStart, a.Agent, in.SessionID)}
	if kind.InProcess() {
		// The extension delivers waiting mail itself, with a turn of its own,
		// from the first scan of this inbox; marking it announced here would
		// leave an idle agent never told.
		r.Inbox = amq.Inbox(e.Paths.Root(), string(a.Agent.Handle))
		return r, nil
	}
	if merr == nil && len(unread) > 0 {
		// Mark only the ids rendered in this start notice, never a re-listed
		// inbox that could include mail arriving after render (G9).
		e.markAnnounced(ctx, e.Paths.Root(), a.Agent, admittedIDs(unread), e.Now())
	}
	return r, nil
}

// hookDrift is the warning a SessionStart adds when it cannot confirm that
// the hooks install setup installed for kind are the ones this binary
// installs (install.HookDigest): setup recorded another digest (the binary
// was upgraded and setup has not run since), or none (setup last ran under
// a corex that recorded none, or never stamped the state directory). It
// only warns: the hooks that did run still answer. A stamp a later corex
// wrote, or one that does not decode, says nothing here: `corex install
// status` fails on it.
func (e Env) hookDrift(kind core.Kind) string {
	st, err := e.Paths.ReadStateStamp()
	if err != nil || st.Status == store.StampNewer || st.Status == store.StampOther {
		return ""
	}
	recorded, ok := st.Hooks[string(kind)]
	switch {
	case ok && recorded == install.HookDigest(kind):
		return ""
	case ok:
		return fmt.Sprintf("corex: the %s hooks installed are not the ones this corex installs (it was upgraded since `corex install setup` ran); ask the user to run `corex install setup`, then start a new session.", kind)
	}
	return fmt.Sprintf("corex: the %s hooks installed are unverified (`corex install setup` has not run since this corex was installed, so it recorded no hook version); ask the user to run `corex install setup` once.", kind)
}

// PrerequisiteNotice is what a SessionStart that failed for a missing
// prerequisite tells the agent, as its context, besides logs/hooks.log: no
// amq, an amq too old, no rex, or a Rex server it cannot reach. Every other
// failure stays log-only ("").
func PrerequisiteNotice(err error) string {
	const lead = "corex did not adopt this session, so it has no AMQ identity or mail: "
	switch {
	case errors.Is(err, amq.ErrAmqTooOld):
		return lead + "amq is older than " + amq.MinVersion + ". Ask the user to run `brew update && brew upgrade amq`, then start a new session."
	case errors.Is(err, amq.ErrNoBinary):
		return lead + "no amq binary was found. Ask the user to install it (`brew install loaful/tap/corex`) or set COREX_AMQ, then start a new session."
	case errors.Is(err, rex.ErrNoBinary):
		return lead + "no rex binary was found. Ask the user to install Rex or set COREX_REX, then start a new session."
	case errors.Is(err, rex.ErrUnreachable):
		return lead + "the Rex server did not answer. Ask the user to check that Rex is running, then start a new session."
	}
	return ""
}

// announce is the in-band fast path: one record read, two directory reads,
// the ledger, and for each unread message its header and provenance (the
// arrival gate, admit). No subprocess runs unless the agent has just sent
// mail, so it is cheap on every tool call.
//
// An agent without a finished adoption is adopted here first. That happens
// when SessionStart never ran the adapter: Codex runs new hooks only after the
// user approves them, which is usually after the session started, and an
// adapter installed mid-session misses SessionStart too. It also finishes an
// adoption that stopped after writing its record. An agent in that state has a
// mailbox, so a failed retry does not silence its mail.
func (e Env) announce(ctx context.Context, kind core.Kind, loc Location, in HookInput, hook string, event core.HookEvent, may announcing) (Reply, error) {
	rec, ok, err := e.agentIn(loc)
	if err != nil {
		return Reply{}, err
	}
	var identity *core.StartParts
	var refusalNotice string
	adoptedHere := false
	f := own
	if ok {
		f = e.recordFit(kind, rec, in)
	}
	// The turn a revive's own prompt starts, the first of the process it
	// started, is no word from the user: it ends no stop. An idle look at the
	// mailbox (EventMail) opens no turn, and Pi starts one with what it says.
	opensTurn := hook == EventPrompt || hook == EventPreInvocation && event == core.PromptSubmitted
	revives := func(rec agent) bool { return in.Revived && opensTurn && e.firstTurn(rec) }
	if !ok || !rec.Adopted() || f != own || opensTurn && !revives(rec) && e.turnSettles(ctx, kind, rec, in) {
		// The record's mailbox is this agent's own once the hook is proven to
		// run in the record's process: otherwise a failed adoption leaves it
		// nothing to read, whatever session it names.
		hasMailbox := ok && rec.Live() && f != foreign
		a, adopted, err := e.adoptOnce(ctx, kind, loc, in)
		switch {
		case adopted:
			rec, adoptedHere = a.Agent, true
			if !a.Known || !a.Agent.Project.IsZero() {
				// An agent of a project hears at every adoption whether it
				// holds it: that is what this one decided.
				p := e.identityParts(ctx, a, "")
				identity = &p
			}
		case !hasMailbox && errors.Is(err, ErrStartedInPane):
			return Reply{}, nil
		case errors.Is(err, ErrHubRefused):
			// Refused admission (C25): logged to hooks.log, and told why at
			// each prompt or Antigravity turn start. Only the lease's own live
			// process (f == own) keeps reading its existing mailbox; a new
			// process with a stale or foreign record has no admitted identity
			// here and stops before turn/mail handling.
			hr, okRefusal := refusedHub(err)
			if !hasMailbox || f != own {
				if okRefusal && refusalSurfaced(hook, in) {
					return Reply{Notice: hr.Notice}, nil
				}
				return Reply{}, nil
			}
			if okRefusal && refusalSurfaced(hook, in) {
				refusalNotice = hr.Notice
			}
		case errors.As(err, new(*DuplicateSessionError)):
			// A refused process is not the record's agent, whatever the
			// record's fit: it reads none of its mail. It hears why at each
			// prompt or Antigravity turn start; any other hook says nothing
			// (a Stop that spoke would keep the turn going).
			dup, _ := refusedDuplicate(err)
			if refusalSurfaced(hook, in) {
				return Reply{Notice: dup.Error()}, nil
			}
			return Reply{}, nil
		case !hasMailbox:
			return Reply{}, err
		case err != nil:
			fmt.Fprintf(Diagnostics, "finish adopting %s: %v\n", rec.Handle, err)
		}
	}
	reviveTurn := revives(rec)
	switch hook {
	case EventPrompt:
		if pending := e.recordTurn(ctx, rec, core.TurnWorking, in, true); len(pending) > 0 {
			e.flushPendingThrash(ctx, rec, pending)
		}
		if !reviveTurn {
			e.resumeStopped(rec)
		}
	case EventPreInvocation:
		forceOpen := in.InvocationNum != nil && *in.InvocationNum == 0
		e.recordTurn(ctx, rec, core.TurnWorking, in, forceOpen)
		if forceOpen && !reviveTurn {
			e.resumeStopped(rec)
		}
	case EventPostTool:
		if pending := e.recordTurn(ctx, rec, core.TurnWorking, in, false); len(pending) > 0 {
			e.flushPendingThrash(ctx, rec, pending)
		}
	}
	var sent []string
	if may.undelivered {
		sent = e.checkableSent(ctx, rec)
	}
	// The pane-label request joins the reply after it is composed, so the
	// reply keeps room for it (core.HookReply).
	reserve := 0
	if identity == nil && hook == EventPrompt {
		reserve = core.ContextLen(core.TaskNotice(rec.Handle, rec.Role, e.SelfBin+" agent title", "")) + 1
	}
	r, mailMeta, err := e.announceMailWithMeta(ctx, rec, in, event, identity, may.window, sent, core.ContextCap-reserve)
	switch {
	case err == nil:
		r.Title = e.syncTitle(ctx, kind, hook, rec, in.SessionID)
		if adoptedHere && kind.InProcess() {
			// An in-process harness watches its inbox from the reply that
			// adopted it: a Pi refused at its session start and admitted at a
			// later prompt (its window's conflict gone) would otherwise never
			// hear idle mail.
			r.Inbox = amq.Inbox(e.Paths.Root(), string(rec.Handle))
		}
		// An identity notice carries the request already: it counts as asked.
		if ask := e.askTask(ctx, kind, hook, rec, in.SessionID); identity == nil {
			r.Notice = joinNotices(r.Notice, ask)
		}
		if refusalNotice != "" {
			r.Notice = joinNotices(refusalNotice, r.Notice)
		}
		if reviveTurn {
			r.Notice = joinNotices(e.revivedUnderStop(rec), r.Notice)
		}
	case refusalNotice != "":
		// Mailbox fallback failed after a turn-start refusal was already known:
		// log the mailbox error and still surface the refusal notice instead of
		// dropping it behind an error reply.
		fmt.Fprintf(Diagnostics, "announce mail for %s: %v\n", rec.Handle, err)
		return Reply{Notice: refusalNotice}, nil
	}
	// On Claude Code Stop, evaluate the deterministic Stop gate and thrash
	// detector (recording corex's own block too, even when TurnIdle is not
	// written). Every other harness and event keeps today's idle record.
	if kind == core.Claude && hook == EventStop {
		r = e.finishClaudeStop(ctx, rec, in, r, err, mailMeta)
	} else if (hook == EventStop || hook == EventSettle) && (err != nil || r.Notice == "") {
		e.recordTurn(ctx, rec, core.TurnIdle, in, false)
	}
	return r, err
}

// preInvocationEvent classifies Antigravity's PreInvocation hook:
// invocationNum == 0 starts a turn (PromptSubmitted); positive or omitted stays
// ToolFinished (G10).
func preInvocationEvent(in HookInput) core.HookEvent {
	if in.InvocationNum != nil && *in.InvocationNum == 0 {
		return core.PromptSubmitted
	}
	return core.ToolFinished
}

// refusalSurfaced reports whether hook is a turn-start point where an adoption
// refusal (HubRefusal, DuplicateSessionError) should be returned as a Notice:
// UserPromptSubmit, or Antigravity's PreInvocation at turn start
// (invocationNum == 0, or omitted on older payloads). Mid-turn model calls
// (invocationNum > 0), PostToolUse, and Stop stay silent.
func refusalSurfaced(hook string, in HookInput) bool {
	if hook == EventPrompt {
		return true
	}
	return hook == EventPreInvocation && (in.InvocationNum == nil || *in.InvocationNum == 0)
}

// recordTurnIdleAt writes Phase=idle for the pane's live agent when the hook
// passes recordFit != foreign (used on StopFailure and abnormal Stop/settle).
func (e Env) recordTurnIdleAt(ctx context.Context, kind core.Kind, loc Location, in HookInput) {
	rec, ok, err := e.agentIn(loc)
	if err != nil || !ok || !rec.Live() || e.recordFit(kind, rec, in) == foreign {
		return
	}
	e.recordTurn(ctx, rec, core.TurnIdle, in, false)
}

// refreshTurnWorking advances At on rec's live-incarnation TurnWorking record
// without incrementing Seq or reopening a settled turn. Pi's extension calls
// EventPostTool as a throttled mid-turn progress heartbeat; keeping it off the
// announce path avoids leaking notices or consuming mail and undelivered
// warnings that Pi delivers through its own watcher and settle hooks.
func (e Env) refreshTurnWorking(ctx context.Context, kind core.Kind, loc Location, in HookInput) error {
	rec, ok, err := e.agentIn(loc)
	if err != nil {
		return err
	}
	if !ok || !rec.Live() || e.recordFit(kind, rec, in) != own || rec.lease == nil {
		return nil
	}
	inc := rec.lease.Incarnation
	sid := hookSessionID(rec, in)
	now := e.now().UTC()
	next := func(prev store.TurnRecord, ok bool) (store.TurnRecord, bool) {
		if !ok || !prev.Incarnation.Same(inc) || prev.Phase != core.TurnWorking {
			return store.TurnRecord{}, false
		}
		if prev.SessionID != "" && sid != "" && prev.SessionID != sid {
			return store.TurnRecord{}, false
		}
		if prev.At.After(now) {
			return store.TurnRecord{}, false
		}
		if !now.After(prev.At) && (sid == "" || prev.SessionID == sid) {
			return store.TurnRecord{}, false
		}
		prev.At = now
		if sid != "" {
			prev.SessionID = sid
		}
		return prev, true
	}
	if err := e.writeOccupied(ctx, rec, func() error { return e.Store.UpdateTurn(ctx, rec.Handle, next) }); err != nil {
		fmt.Fprintf(Diagnostics, "write turn ledger of %s: %v\n", rec.Handle, err)
	}
	return nil
}

// recordTurn updates rec's hook turn ledger under a writer-only flock so
// concurrent hook and callback writers never interleave or roll back Seq
// (read paths stay lock-free against WriteAtomic snapshots). Seq increments on
// turn open (transitioning from absent/idle/other-incarnation to working, or
// when forceNewTurn signals an explicit new prompt/turn start). Any pending
// stop_thrash occurrences surviving on the record are returned for the caller
// to flush after the turn-ledger locks are released.
func (e Env) recordTurn(ctx context.Context, rec agent, phase core.TurnPhase, in HookInput, forceNewTurn bool) []store.PendingThrash {
	if rec.lease == nil {
		return nil
	}
	inc := rec.lease.Incarnation
	sid := hookSessionID(rec, in)
	now := e.now()
	var pending []store.PendingThrash
	var ended uint64
	next := func(prev store.TurnRecord, ok bool) (store.TurnRecord, bool) {
		seq := uint64(0)
		if ok {
			seq = prev.Seq
		}
		if phase == core.TurnWorking {
			if !ok || !prev.Incarnation.Same(inc) || prev.Phase != core.TurnWorking || forceNewTurn {
				seq++
			}
		} else if ok && prev.Incarnation.Same(inc) && prev.Phase == core.TurnWorking {
			// A turn that ended: the occurrences this very turn took up and
			// left open escalate.
			ended = seq
		}
		out := store.TurnRecord{
			Seq:         seq,
			Phase:       phase,
			At:          now.UTC(),
			Incarnation: inc,
			SessionID:   sid,
		}
		if ok && len(prev.PendingThrash) > 0 {
			out.PendingThrash = slices.Clone(prev.PendingThrash)
			pending = slices.Clone(prev.PendingThrash)
		}
		if rec.Kind == core.Claude {
			p := nextPromptState(prev, ok, rec, sid, in.PromptID, forceNewTurn)
			out.Prompt = &p
		}
		return out, true
	}
	if err := e.writeOccupied(ctx, rec, func() error { return e.Store.UpdateTurn(ctx, rec.Handle, next) }); err != nil {
		fmt.Fprintf(Diagnostics, "write turn ledger of %s: %v\n", rec.Handle, err)
		return nil
	}
	if ended > 0 {
		e.turnEnded(ctx, rec.Handle, ended, incarnationKey(inc))
	}
	return pending
}

// firstTurn reports whether rec's process has had no turn yet, as its turn
// ledger tells before this hook's is recorded. A ledger that cannot be read
// tells of none.
func (e Env) firstTurn(rec agent) bool {
	if rec.lease == nil {
		return false
	}
	prev, ok, err := e.Store.Turn(rec.Handle)
	return err == nil && (!ok || !prev.Incarnation.Same(rec.lease.Incarnation))
}

// adoptOnce adopts the agent in loc, reporting whether it was. Adoption
// holds the lifecycle lock for local file I/O only and asks Rex a fixed
// number of questions, so a failing one is tried again at the next hook.
func (e Env) adoptOnce(ctx context.Context, kind core.Kind, loc Location, in HookInput) (Adoption, bool, error) {
	a, err := e.adopt(ctx, loc, kind, in)
	return a, err == nil, err
}

// mailAnnounceMeta carries what announceMailWithMeta observed under the ledger
// lock for the Claude Stop gate: whether rec still held its lease, and whether
// any wake-eligible unread mail existed in the admitted, still-live set before
// hold filtering (r.Notice == "" alone does not prove there is none).
type mailAnnounceMeta struct {
	leased            bool
	hasEligibleUnread bool
}

// announceMail is rec's reply to event: identity's start notice (nil for
// none), its queued window notes when window is set, and its mail notice,
// within budget (withWindowNotes). The full reply is composed before the
// announcement ledger is persisted so a composition failure (such as unreadable
// window notes) leaves mail unannounced for the next hook (G8).
func (e Env) announceMail(ctx context.Context, rec agent, in HookInput, event core.HookEvent, identity *core.StartParts, window bool, sent []string, budget int) (Reply, error) {
	r, _, err := e.announceMailWithMeta(ctx, rec, in, event, identity, window, sent, budget)
	return r, err
}

func (e Env) announceMailWithMeta(ctx context.Context, rec agent, in HookInput, event core.HookEvent, identity *core.StartParts, window bool, sent []string, budget int) (Reply, mailAnnounceMeta, error) {
	// The gate before the ledger lock: its quarantines take the lifecycle
	// lock, which `agent join` holds while it takes a ledger lock.
	unread, err := e.admitMail(ctx, rec)
	if err != nil {
		return Reply{}, mailAnnounceMeta{}, err
	}
	unlock, err := e.Store.LockLedger(ctx, rec.Handle)
	if err != nil {
		return Reply{}, mailAnnounceMeta{}, err
	}
	defer unlock()
	// A hook that outlived its agent's lease (the handle forgotten, or taken
	// by another) announces nothing and writes nothing for the handle.
	if held, err := e.stillLeased(rec); err != nil || !held {
		return Reply{}, mailAnnounceMeta{}, err
	}
	ledger, err := e.Store.Announced(rec.Handle)
	if err != nil {
		return Reply{}, mailAnnounceMeta{}, err
	}
	allUnread := unread
	now, live, hasLive, unread := e.holdBack(rec, unread, ledger.IDs)
	if hasLive {
		allUnread = intersectUnread(allUnread, live)
	}
	meta := mailAnnounceMeta{
		leased:            true,
		hasEligibleUnread: len(wakeEligible(allUnread)) > 0,
	}
	if event == core.TurnEnding || in.Idle {
		// Passive-only mail must never block Stop to force a continuation or
		// wake an idle agent to start a new turn.
		unread = wakeEligible(unread)
	}
	in2 := core.AnnounceInput{Event: event, Unread: admittedIDs(unread), Announced: ledger.IDs, StopHookActive: in.StopHookActive, Idle: in.Idle}
	if !ledger.At.IsZero() {
		in2.Since = now.Sub(ledger.At)
	}
	a := core.DecideAnnounce(in2)
	mail := ""
	if a.Speak {
		var merr error
		mail, merr = e.mailSentence(unread)
		if merr != nil {
			// Refuse a non-printable mail sentence (§1 Outputs / S5) before
			// consuming queued window notes or marking mail announced.
			return Reply{}, meta, merr
		}
	}
	mail = joinNotices(e.takeUndelivered(rec, sent), mail)
	// A Stop hook never blocks only to state the identity.
	if mail == "" && event == core.TurnEnding {
		return Reply{}, meta, nil
	}
	r, err := e.withWindowNotes(rec.Handle, window, identity, mail, budget)
	if err != nil {
		return Reply{}, meta, err
	}
	if a.Speak {
		if err := e.Store.SetAnnounced(rec.Handle, core.MergeAnnounced(ledger.IDs, admittedIDs(unread), admittedIDs(allUnread)), now); err != nil {
			// Reply is composed and queued window notes were already consumed;
			// deliver the reply and log the ledger write failure so neither
			// notes nor mail are dropped (next hook repeats mail at most once).
			fmt.Fprintf(Diagnostics, "record announced mail for %s: %v\n", rec.Handle, err)
		}
	}
	return r, meta, nil
}

var errInvalidMailSentence = errors.New("rendered mail sentence contains bytes outside printable ASCII")

// mailSentence renders the one sender-aware mail sentence for msgs using this
// process's PATH-resolved command (S7) and rejects any output containing bytes
// outside printable ASCII (S5 / §1 Outputs).
func (e Env) mailSentence(msgs []admitted) (string, error) {
	if len(msgs) == 0 {
		return "", nil
	}
	// A sentence too wide for a typed doorbell is still said here: the
	// hooks are where such mail is announced.
	s, _ := core.MailSentence(len(msgs), sendersOf(msgs), e.noticeCmd())
	if !core.PrintableASCII(s) {
		return "", errInvalidMailSentence
	}
	return s, nil
}

// filterStillUnread drops messages whose file vanished from rec's inbox/new
// since admission, using one directory read (no header or provenance reads).
func (e Env) filterStillUnread(rec agent, msgs []admitted) []admitted {
	if len(msgs) == 0 {
		return nil
	}
	live, err := amq.Unread(e.Paths.Root(), string(rec.Handle))
	if err != nil {
		return msgs
	}
	return intersectUnread(msgs, live)
}

func intersectUnread(msgs []admitted, live []string) []admitted {
	if len(msgs) == 0 || len(live) == 0 {
		return nil
	}
	have := make(map[string]struct{}, len(live))
	for _, id := range live {
		have[id] = struct{}{}
	}
	out := make([]admitted, 0, len(msgs))
	for _, m := range msgs {
		if _, ok := have[m.id]; ok {
			out = append(out, m)
		}
	}
	return out
}

// wakeEligible filters unread down to messages that are eligible to wake an
// idle agent or continue a turn (wakes).
func wakeEligible(unread []admitted) []admitted {
	var out []admitted
	for _, m := range unread {
		if wakes(m.passive, m.priority) {
			out = append(out, m)
		}
	}
	return out
}

// wakes reports whether a message wakes an idle agent: every message but a
// non-urgent passive one (urgent mail always wakes).
func wakes(passive bool, priority string) bool {
	return !passive || priority == core.PriorityUrgent
}

// holdBack leaves out of unread the messages not yet announced while rec's
// doorbell hold (its .wake.settings, which its waker applies too) still
// holds them, so a hook or Pi's mail watcher tells of routine mail no sooner
// than the waker would ring for it; urgent mail is never held. A hold that
// cannot be read holds nothing: it batches, it guards nothing.
//
// After reading e.Now(), it takes one live inbox listing and applies it to
// both the hold candidates (before HoldUntil, so a vanished urgent message
// cannot release a still-held normal message) and the returned unread cohort,
// returning (now, live, hasLive, filteredUnread) for announceMail to reuse.
func (e Env) holdBack(rec agent, unread []admitted, announced map[string]bool) (time.Time, []string, bool, []admitted) {
	root, h := e.Paths.Root(), string(rec.Handle)
	refreshOnly := func() (time.Time, []string, bool, []admitted) {
		now := e.Now()
		live, lerr := amq.Unread(root, h)
		if lerr == nil {
			unread = intersectUnread(unread, live)
			return now, live, true, unread
		}
		return now, nil, false, unread
	}
	normal, low, err := amq.ReadHolds(root, h)
	if err != nil {
		fmt.Fprintf(Diagnostics, "read the doorbell hold of %s: %v\n", h, err)
		return refreshOnly()
	}
	if normal <= 0 && low <= 0 {
		return refreshOnly()
	}
	type holdCandidate struct {
		id string
		w  core.Waiting
	}
	var candidates []holdCandidate
	for _, m := range unread {
		if announced[m.id] {
			continue
		}
		info, serr := os.Stat(filepath.Join(amq.Inbox(root, h), m.id+".md"))
		if errors.Is(serr, fs.ErrNotExist) {
			continue // drained or quarantined since admission
		}
		w := core.Waiting{Priority: core.PriorityUrgent}
		if m.readable && serr == nil {
			if m.passive && m.priority != core.PriorityUrgent {
				continue
			}
			w = core.Waiting{Priority: m.priority, Arrived: info.ModTime()}
		}
		candidates = append(candidates, holdCandidate{id: m.id, w: w})
	}
	now := e.Now()
	live, lerr := amq.Unread(root, h)
	hasLive := lerr == nil
	var fresh []core.Waiting
	if hasLive {
		have := make(map[string]struct{}, len(live))
		for _, id := range live {
			have[id] = struct{}{}
		}
		for _, c := range candidates {
			if _, ok := have[c.id]; ok {
				fresh = append(fresh, c.w)
			}
		}
		unread = intersectUnread(unread, live)
	} else {
		for _, c := range candidates {
			fresh = append(fresh, c.w)
		}
	}
	if _, held := core.HoldUntil(fresh, normal, low, now); !held {
		return now, live, hasLive, unread
	}
	var out []admitted
	for _, m := range unread {
		if announced[m.id] {
			out = append(out, m)
		}
	}
	return now, live, hasLive, out
}

// withWindowNotes builds the reply, taking h's queued window notes when
// window is set, the whole of it within budget (core.HookReply).
// Taking them is the last step that can fail, so a hook that fails earlier
// leaves them queued for the next prompt. The caller holds h's ledger lock.
func (e Env) withWindowNotes(h core.Handle, window bool, identity *core.StartParts, mail string, budget int) (Reply, error) {
	var notes []string
	if window {
		var err error
		if notes, err = e.Store.TakeWindowNotes(h); err != nil {
			return Reply{}, err
		}
	}
	return Reply{Notice: core.HookReply(budget, identity, notes, mail)}, nil
}

// identityParts are the parts of a's start notice, for the allocator to
// compose (core.StartNotice, core.HookReply).
func (e Env) identityParts(ctx context.Context, a Adoption, unreadMail string) core.StartParts {
	mates := core.MatesNotice(a.Mates)
	if !core.RoleCaps(a.Agent.Role).Announced {
		// A personal agent mails only its Hub's personal agents (its role
		// prompt says how): it is not told to reach its session's agents.
		mates = ""
	}
	// After the briefing, so it reads as the word on whom "the human" means;
	// a lead hears this from its own role prompt. The Goal and
	// Grant lines end it, where a lead's brief tells it to look.
	var tail []string
	if core.RoleCaps(a.Agent.Role).Announced {
		tail = append(tail, core.LeadNotice(a.Mates))
	}
	said, held := e.projectNotice(a.Agent)
	tail = append(tail, said, e.obligationNotice(ctx, a.Agent))
	g, lead := e.leadGrant(a.Agent)
	var receipt *core.GrantReceipt
	if lead {
		r := grantReceipt(g)
		receipt = &r
		tail = append(tail, leadAttentionGuidance, grantLines(g))
	}
	var kept []string
	for _, t := range tail {
		if t != "" {
			kept = append(kept, t)
		}
	}
	return core.StartParts{
		Head:     core.SessionNotice(a.Agent.Handle, a.Agent.Role, e.SelfBin, unreadMail),
		Mates:    mates,
		Task:     core.TaskNotice(a.Agent.Handle, a.Agent.Role, e.SelfBin+" agent title", a.Agent.Task),
		Briefing: e.briefing(ctx, a),
		Receipt:  receipt,
		Held:     held,
		Tail:     strings.Join(kept, "\n\n"),
	}
}

// obligationNotice is what a personal agent's start notice adds: how many
// Epics linked to its Hub hold a hand-back they were not closed on (their
// lifecycles, whatever mail was read), but for those another live agent owns,
// and how many wait with no live owner, for it to take over; "" for neither.
// An Epic of a project is in neither count: it waits for the project's holder, whom
// projectNotice tells by name. An agent that does not hold its project takes none over, so it is
// told of none.
// Like the briefing it is advice: what cannot be read is reported and left
// out.
func (e Env) obligationNotice(ctx context.Context, rec agent) string {
	if !core.IsPersonal(rec.Role) || rec.offProject() {
		return ""
	}
	me, err := e.gatewayEndpoint(rec)
	if err != nil {
		fmt.Fprintf(Diagnostics, "read the Epics of %s: %v\n", rec.Handle, err)
		return ""
	}
	links, err := e.linkedEpics(me)
	if err != nil {
		fmt.Fprintf(Diagnostics, "read the Epics of %s: %v\n", rec.Handle, err)
		return ""
	}
	n, unowned := 0, 0
	for _, l := range links {
		if !e.linkOwner(l).Project.IsZero() {
			continue
		}
		if l.Hub != "" {
			_, ok, err := e.unowned(ctx, l.Hub, l.Epic.SessionID)
			if err != nil {
				fmt.Fprintf(Diagnostics, "whether %s waits with no owner: %v\n", l.Epic.SessionID, err)
			}
			if ok {
				unowned++
				continue
			}
		}
		lc, ok, err := e.epicLifecycleOf(l.Epic.SessionID)
		if err != nil || !ok || lc.State != store.EpicHandBack {
			continue
		}
		if owner, live, err := e.liveOwner(ctx, me.Hub, l.Epic.SessionID); err == nil && live && owner.Handle != rec.Handle {
			continue
		}
		n++
	}
	return strings.TrimSpace(core.ObligationNotice(n) + " " + core.UnownedNotice(unowned))
}

// leadAttentionGuidance is appended to an Epic lead's start notice before its
// Goal and Grant lines.
const leadAttentionGuidance = "If the user types into your pane something only the Hub may do (such as approving an amendment), flag the Hub once with `corex epic attention --reason in_pane_reply --summary \"…\"`, tell the user approval happens in their Hub, and wait for the verified revision (`corex epic grant`). `epic attention` never replaces a final blocked `corex epic handback`."

// grantLines is the Goal and Grant lines naming g, the grant's head.
func grantLines(g GrantRead) string {
	if g.Revision > 1 && g.Proposal != nil {
		am, via := "", ""
		if g.Approval != nil {
			am, via = g.Proposal.AmID, g.Approval.ApprovedVia
		}
		return core.GrantRevisionNotice(ptrOr(g.Contract), g.GrantPath, g.Revision, am, via)
	}
	return core.GrantNotice(ptrOr(g.Contract), g.GrantPath, g.RelayedBy, g.RelayedRole)
}

// leadGrant is the grant of rec's session, at its head revision, when rec
// leads it (sessionLead); ok is false for every other agent and a session
// with no grant. It reads the store only, never mail. Like the briefing it
// is advice: what cannot be read is reported and left out.
func (e Env) leadGrant(rec agent) (GrantRead, bool) {
	lead, err := e.sessionLead(rec)
	if err != nil {
		fmt.Fprintf(Diagnostics, "%v\n", err)
	}
	if !lead {
		return GrantRead{}, false
	}
	chain, ok, err := e.Store.GrantChain(rec.SessionID)
	if err != nil {
		fmt.Fprintf(Diagnostics, "read the grant of %s: %v\n", rec.SessionID, err)
	}
	if err != nil || !ok {
		return GrantRead{}, false
	}
	return e.grantRead(chain), true
}

// grantReceipt is the receipt of g, the grant's head, its contract checked
// against the bytes it has now and its chain verified. A grant that names
// no contract has nothing to check.
func grantReceipt(g GrantRead) core.GrantReceipt {
	r := core.GrantReceipt{
		SessionID: g.SessionID, RelayedBy: g.RelayedBy, RelayedRole: g.RelayedRole, RelayedAt: g.RelayedAt,
		GrantPath: g.GrantPath, ContractPath: ptrOr(g.Contract), ContractSHA256: ptrOr(g.ContractSHA256),
		ContractOK: g.Contract == nil || g.ContractSHA256OK, Asked: g.Words, Revision: g.Revision, ChainBroken: !g.ChainOK,
	}
	for _, rel := range g.Releases {
		r.Releases = append(r.Releases, core.GrantRelease{Item: rel.Item, Target: rel.Target})
	}
	switch {
	case g.Proposal != nil && g.Approval != nil:
		r.AmID, r.ProposedBy, r.ApprovedVia = g.Proposal.AmID, g.Proposal.ProposedBy, g.Approval.ApprovedVia
		if g.Approval.ApprovedBy != nil {
			r.ApprovedBy = *g.Approval.ApprovedBy
		}
	case g.Proposal != nil && g.Revision > 1:
		// A control-plane revision in one phase: who relayed the user's words
		// stands in for who proposed it, and no approval is named.
		r.RelayedBy, r.RelayedRole, r.RelayedAt = g.Proposal.ProposedBy, g.Proposal.ProposedRole, g.Proposal.ProposedAt
	}
	return r
}

// briefing finds the agent's crew (its Rex session's, sessionCrew) and its
// role prompt. Like session-mates it is advice: what cannot be read is
// reported and left out, and the agent keeps its handle.
func (e Env) briefing(ctx context.Context, a Adoption) core.Briefing {
	return e.briefingIn(ctx, a.Agent, a.Role, e.sessionCrew(a.Session, a.Role))
}

// briefingIn is rec's briefing as role in the crew named name ("" for none).
func (e Env) briefingIn(ctx context.Context, rec agent, role, name string) core.Briefing {
	b := core.Briefing{Role: role, Crew: name, Harness: rec.Kind}
	if e.Crews == nil {
		return b
	}
	lib := e.Crews(e.agentDir(ctx, rec))
	if p, ok, err := lib.Conventions(b.Crew); err != nil {
		fmt.Fprintf(Diagnostics, "read the conventions of crew %s: %v\n", b.Crew, err)
	} else if ok {
		b.Conventions, b.ConventionsPath = p.Text, p.Path
		b.ConventionsLocal, b.ConventionsLocalPath = p.Local, p.Additions
	}
	if p, ok, err := lib.Role(b.Crew, b.Role); err != nil {
		fmt.Fprintf(Diagnostics, "read the prompt of role %s: %v\n", b.Role, err)
	} else if ok {
		b.RolePrompt, b.RolePath = p.Text, p.Path
		b.RoleLocal, b.RoleLocalPath = p.Local, p.Additions
	}
	// A local prompt file the briefing would read but may not (a protected
	// role's, an unsafe one) is said, not skipped in silence.
	if ignored, err := lib.IgnoredFor(b.Crew, b.Role); err != nil {
		fmt.Fprintf(Diagnostics, "list the local prompt files of role %s: %v\n", b.Role, err)
	} else {
		for _, ig := range ignored {
			fmt.Fprintf(Diagnostics, "%s is not read: %s\n", ig.Path, ig.Reason)
		}
	}
	return b
}

// agentDir is the directory rec's agent works in: where its crews are
// looked up. "" when Rex cannot say.
func (e Env) agentDir(ctx context.Context, rec agent) string {
	p, ok, err := e.Rex.Foreground(ctx, rec.BlockID)
	if err != nil {
		fmt.Fprintf(Diagnostics, "read the directory of %s: %v\n", rec.Handle, err)
		return ""
	}
	if !ok {
		return ""
	}
	return p.Cwd
}

// joinNotices joins the non-empty notices into one line.
func joinNotices(notices ...string) string {
	var out []string
	for _, n := range notices {
		if n != "" {
			out = append(out, n)
		}
	}
	return strings.Join(out, " ")
}

// announcing is what a hook may do besides announcing mail.
type announcing struct {
	// window: deliver notes about agents joining or leaving the window. Set
	// where the agent takes a prompt, so the news never interrupts a turn.
	window bool
	// undelivered: tell of mail the agent sent that no agent will read. Like
	// window notes it is advice, which must not start a turn of its own.
	undelivered bool
}

var (
	onPrompt    = announcing{window: true, undelivered: true}
	onModelCall = announcing{window: true, undelivered: true} // Antigravity's PreInvocation: every model call
	onToolCall  = announcing{undelivered: true}               // PostToolUse
	onMail      = announcing{}                                // Pi's mail watcher
	onTurnEnd   = announcing{undelivered: true}               // Stop; Pi's settle
)

// adopt runs Adopt for a hook and reports a label that could not be set.
// Collection is not its business: the session watcher and agent collect
// run it, and a resumed session takes its handle back from a lease whose
// holder is gone (holderGone), so no hook waits for every record on the host.
func (e Env) adopt(ctx context.Context, loc Location, kind core.Kind, in HookInput) (Adoption, error) {
	a, err := e.Adopt(ctx, loc, kind, in)
	if err != nil {
		return Adoption{}, err
	}
	if a.LabelErr != nil {
		fmt.Fprintf(Diagnostics, "show handle %s as the pane label: %v\n", a.Agent.Handle, a.LabelErr)
	}
	return a, nil
}

// Render writes r in the output format of kind's hook for event.
//
// Claude Code and Codex: SessionStart prints plain text, which becomes
// context; other hooks add context through hookSpecificOutput; Stop blocks
// with a reason; nothing to say prints nothing.
//
// Pi's extension reads {"notice", "inbox"} and delivers through its API.
//
// Antigravity always reads a JSON object: SessionStart and PreInvocation
// inject steps (a persistent system message for the identity, an ephemeral
// one for mail); Stop continues with a reason; nothing to say is {}.
func Render(kind core.Kind, event string, r Reply) (string, error) {
	var v any
	switch {
	case kind == core.Pi:
		// Pi's extension reads {"notice", "inbox", "title"}; an empty object
		// means nothing to deliver.
		out := map[string]string{}
		if r.Notice != "" {
			out["notice"] = r.Notice
		}
		if r.Inbox != "" {
			out["inbox"] = r.Inbox
		}
		if r.Title != "" {
			out["title"] = r.Title
		}
		v = out
	case kind == core.Agy && r.Notice == "":
		return "{}\n", nil
	case kind == core.Claude && event == EventStop && r.Notice == "" && r.StopReason != "":
		v = struct {
			Continue   bool   `json:"continue"`
			StopReason string `json:"stopReason"`
		}{Continue: false, StopReason: r.StopReason}
	case r.Notice == "" && r.Title == "":
		return "", nil
	case kind == core.Agy && event == EventStop:
		v = map[string]string{"decision": "continue", "reason": r.Notice}
	case kind == core.Agy && event == EventSessionStart:
		v = map[string]any{"injectSteps": []any{map[string]any{"systemMessage": map[string]string{"systemMessage": r.Notice}}}}
	case kind == core.Agy:
		v = map[string]any{"injectSteps": []any{map[string]string{"ephemeralMessage": r.Notice}}}
	case event == EventSessionStart && r.Title == "":
		return r.Notice + "\n", nil
	case event == EventStop:
		v = map[string]string{"decision": "block", "reason": r.Notice}
	default:
		// Claude Code's sessionTitle names the conversation; only
		// SessionStart and UserPromptSubmit carry one (titleCarried).
		out := map[string]string{"hookEventName": hookEventNames[event]}
		if r.Notice != "" {
			out["additionalContext"] = r.Notice
		}
		if r.Title != "" {
			out["sessionTitle"] = r.Title
		}
		v = map[string]any{"hookSpecificOutput": out}
	}
	b, err := json.Marshal(v)
	if err != nil {
		return "", err
	}
	return string(b) + "\n", nil
}

// hookEventNames are the Claude Code and Codex names hookSpecificOutput
// must carry.
var hookEventNames = map[string]string{
	EventSessionStart: "SessionStart",
	EventPrompt:       "UserPromptSubmit",
	EventPostTool:     "PostToolUse",
}
