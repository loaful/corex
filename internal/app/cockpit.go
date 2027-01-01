package app

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/fault"
	"github.com/loaful/corex/internal/fsutil"
	"github.com/loaful/corex/internal/store"
)

// The cockpit is the Operator's read of a Hub's Epics (`epic list`, `epic
// show`, ResolveOperator): the user's or their own program's, from outside Rex, a pane with no
// agent, or a Desktop agent no hook adopted; a personal agent's, from its
// own pane; or a top-level standalone agent's. It reads only: no mail
// moves, no receipt is written, nothing is started. Its scope is the Epics
// linked to one Hub (core.LinkMatchesPersonal), never another Epic, and it
// does not depend on which of the Hub's personal agents are live, or how
// many. A caller that is no Operator, however its environment was trimmed,
// is refused by ResolveOperator. An Operator that is no personal agent
// reads the Hub it names (--hub), the Hub of the personal agent it names
// (--personal), or the default Hub.

// CockpitViewRequest is what `epic list` and `epic show` from outside Rex
// ask: Session, one linked Epic's view; without it, a summary of every
// linked Epic. Hub names the Hub directory for a caller that is not a
// personal agent; Personal narrows to the Epics that personal agent opened
// or prefers (and names its Hub when Hub is not given).
type CockpitViewRequest struct {
	Session       string
	Personal      string
	Hub           string
	IncludeClosed bool
	ClosedWithin  time.Duration
}

// DefaultClosedWithin is the lookback window for `epic list --include-closed`
// when --closed-within is omitted.
const DefaultClosedWithin = 24 * time.Hour

// CockpitView is the summary of a Hub's linked Epics. Personal and
// SessionID are the personal agent read for, when there is one: the caller,
// or the one live personal agent the request matched.
type CockpitView struct {
	Schema    int           `json:"schema"`
	Hub       string        `json:"hub,omitempty"`
	Personal  core.Handle   `json:"personal"`
	SessionID string        `json:"session_id"`
	Epics     []CockpitEpic `json:"epics"`
	// Slots are the Epic worktrees of the scope not yet released: held by
	// an Epic, or a release git-slot kept or that is uncertain (EpicSlot).
	Slots []EpicSlot `json:"slots,omitempty"`
}

// CockpitEpic is one linked (or recently closed, under --include-closed) Epic
// in the summary. HasView says its view was written (read it with
// --session). Progress is nil (serialized as null, never fabricated 0%) when
// the lead has not recorded Slice progress. Obligation is what the Epic
// still asks of its Hub, from its lifecycle alone, whatever mail was read:
// hand_back from the lead's hand-back until the Epic is closed.
// Project is the project that owns the Epic, by its name, "" for none, and
// PreferredPersonal the personal agent its reports ring: the one that owns
// it (ownerOf), or the project's holder, "" while nobody holds it. OpenedBy is
// the program that opened it and drives it for the user (store.EpicOrigin:
// "acp"), "" for an Epic of the Operator's own command. Stopped says a stop
// of its work stands (epicMarks); how far it got is still its Lifecycle's to
// say, a close since the stop included.
type CockpitEpic struct {
	SessionID         string                  `json:"session_id"`
	Server            string                  `json:"server,omitempty"`
	Name              string                  `json:"name,omitempty"`
	Dir               string                  `json:"dir,omitempty"`
	OpenedBy          string                  `json:"opened_by,omitempty"`
	Stopped           bool                    `json:"stopped,omitempty"`
	Project           string                  `json:"project,omitempty"`
	PreferredPersonal core.Handle             `json:"preferred_personal,omitempty"`
	Obligation        string                  `json:"obligation,omitempty"`
	Lifecycle         *ShownLifecycle         `json:"lifecycle,omitempty"`
	HandBack          *store.HandBack         `json:"hand_back,omitempty"`
	GoalPath          string                  `json:"goal_path,omitempty"`
	GrantRevision     int                     `json:"grant_revision,omitempty"`
	Narrative         *ViewNarrative          `json:"narrative,omitempty"`
	Health            *store.SupervisorHealth `json:"health,omitempty"`
	Progress          *store.EpicProgress     `json:"progress"`
	// Observed is what HubSupervisor cached on EpicState since the lead
	// recorded Progress (or since OpenedAt before declaration); absent when
	// nothing was observed.
	Observed *store.ObservedProgress `json:"observed,omitempty"`
	HasView  bool                    `json:"has_view"`
	// Waits is what waits on the Operator, by seq (WaitsOf).
	Waits []EpicWait `json:"waits"`
}

// EpicWait is one thing an Epic waits on the Operator for, with the command
// that comes next. Kind is question, hand_back, amendment, or attention.
type EpicWait struct {
	Kind    string    `json:"kind"`
	Seq     int64     `json:"seq"`
	At      time.Time `json:"at"`
	Text    string    `json:"text"`
	Choices []string  `json:"choices,omitempty"`
	AmendID string    `json:"am_id,omitempty"`
	// Words and Releases are what an amendment asks the user to approve, and
	// Contract says that it changes the contract too (epic amend show has the
	// difference).
	Words    string          `json:"words,omitempty"`
	Releases []store.Release `json:"releases,omitempty"`
	Contract bool            `json:"new_contract,omitempty"`
	Next     string          `json:"next"`
}

// waitTextMax bounds, in characters, what a wait says of a question or an
// alert, handBackTextMax what it says of a report, which epic show has whole.
const (
	waitTextMax     = 1200
	handBackTextMax = 300
)

// WaitsOf sets what each open Epic of the Hub at dir waits on, read from its
// committed EpicState (openWaits). named says that the caller named that Hub,
// so that each next command must too.
func (e Env) WaitsOf(dir string, named bool, epics []CockpitEpic) error {
	hub := ""
	if named {
		hub = " --hub " + core.ShellWord(dir)
	}
	for i := range epics {
		c := &epics[i]
		c.Waits = []EpicWait{}
		if dir == "" || c.Lifecycle != nil && c.Lifecycle.State == store.EpicClosed {
			continue
		}
		waits, stopped, err := e.openWaitsWithStop(dir, c.SessionID)
		if err != nil {
			return err
		}
		for _, ow := range waits {
			w := epicWaitOf(c.SessionID, stopped, ow)
			if err := e.fillWaitOf(&w, dir, c.SessionID, ow.Intervention); err != nil {
				return err
			}
			w.Next += hub
			c.Waits = append(c.Waits, w)
		}
	}
	return nil
}

func epicWaitOf(session string, stopped bool, ow openWait) EpicWait {
	it := ow.Intervention
	next := "corex epic show " + session
	if ow.Addressable && ow.Seq > 0 {
		next = fmt.Sprintf("corex hub reply %d --body \"…\"", ow.Seq)
	}
	w := EpicWait{Kind: "attention", Seq: ow.Seq, At: it.OpenedAt,
		Text: waitText(cmp.Or(it.Summary, interventionSubject(it)), waitTextMax), Choices: slices.Clone(it.Choices), Next: next}
	switch it.Kind {
	case store.InterventionHandBack:
		w.Kind, w.Text, w.Next = "hand_back", it.Summary, "corex epic show "+session
	case store.InterventionAmendment:
		w.Kind, w.AmendID, w.Next = "amendment", it.AmendID, "corex epic amend show "+it.AmendID
	case store.InterventionLeadQuestion:
		w.Kind = "question"
		if ow.Addressable && ow.Source != nil {
			w.Next = fencedReplyNext(ow.Seq, ow.Source.StoreID, it.ID, stopped)
		} else {
			w.Next = "corex epic show " + session
		}
	case store.InterventionLeadFlag:
		if ow.Addressable && ow.Source != nil {
			w.Next = fencedReplyNext(ow.Seq, ow.Source.StoreID, it.ID, stopped)
		} else {
			w.Next = "corex epic show " + session
		}
	}
	return w
}

func fencedReplyNext(seq int64, storeID, interventionID string, stopped bool) string {
	stopState := "running"
	if stopped {
		stopState = "stopped"
	}
	return fmt.Sprintf("corex hub reply %d --expect-store-id %s --expect-intervention %s --expect-stopped %s --op-id <op-id> --body \"…\"",
		seq, core.ShellWord(storeID), core.ShellWord(interventionID), stopState)
}

// fillWaitOf adds what an open intervention only points to: what the stored
// hand-back says is blocked on the user, and what an amendment asks for.
func (e Env) fillWaitOf(w *EpicWait, dir, session string, it store.Intervention) error {
	switch w.Kind {
	case "hand_back":
		if hb, ok, err := e.Store.HandBack(session); err != nil {
			return err
		} else if ok && numbered(hb).Seq == it.HandBackSeq {
			w.Text = handBackSummary(hb.Body)
		}
	case "amendment":
		a, ok, err := e.Store.Amendment(session, dir, it.AmendID)
		if err != nil || !ok {
			return err
		}
		w.Words, w.Releases, w.Contract = waitText(a.Words, waitTextMax), a.Releases, a.ContractSHA256 != nil
	}
	return nil
}

// section is what stands under the heading title of the Markdown text s, up to
// the next heading; "" without one.
func section(s, title string) string {
	var in bool
	var out []string
	for line := range strings.Lines(s) {
		if strings.HasPrefix(line, "#") {
			if in {
				break
			}
			in = strings.EqualFold(strings.TrimSpace(strings.TrimLeft(line, "#")), title)
			continue
		}
		if in {
			out = append(out, line)
		}
	}
	return strings.TrimSpace(strings.Join(out, ""))
}

func waitText(s string, limit int) string {
	r := []rune(strings.TrimSpace(s))
	if len(r) <= limit {
		return string(r)
	}
	return string(r[:limit]) + "…"
}

// ObligationHandBack is a hand-back the Hub has not closed its Epic on.
const ObligationHandBack = "hand_back"

// cockpitScope is what a cockpit read covers: the links of a Hub, by its
// members' endpoints and its directory, narrowed to one personal agent's
// Epics when one is named.
type cockpitScope struct {
	members []core.Endpoint // live personal agents of the Hub read
	hubDir  string          // the Hub directory; "" for a personal agent of no Hub
	// strict is set for an authenticated personal caller inside Rex: its
	// own endpoint (members) is the whole grant (core.LinkMatchesPersonal),
	// and no link is read as the Hub's by its directory or by the Hub its
	// personal session has now.
	strict   bool
	personal core.Handle     // --personal: a filter
	named    []core.Endpoint // the endpoint --personal names, for a session-keyed link
	self     *agent          // the personal caller or the one matched
	// agentSession is the caller's own session when it is an agent
	// (personal or standalone), "" for the user: the Epic worktrees opened
	// with no Hub it may see are those opened from it (scopeSlots).
	agentSession string
}

// matches reports whether link l is in the scope.
func (c cockpitScope) matches(e Env, l core.Link) bool {
	in := slices.ContainsFunc(c.members, func(m core.Endpoint) bool { return core.LinkMatchesPersonal(l, m) })
	if !in && !c.strict && c.hubDir != "" {
		if l.Hub != "" {
			in = l.Hub.Dir() == c.hubDir
		} else if key, err := e.hubOfSession(l.Personal.SessionID); err == nil && key != "" {
			in = key.Dir() == c.hubDir
		}
	}
	if !in || c.personal == "" {
		return in
	}
	if project, owner := e.linkHearer(l); project != "" || owner != "" {
		return owner == c.personal
	}
	return slices.ContainsFunc(c.named, func(m core.Endpoint) bool { return m.Handle == c.personal && m.Session() == l.Personal })
}

// linkHearer is the project that owns l's Epic in l's Hub, "" for none, and the
// personal agent its reports ring: the project's holder, or the agent that owns
// it, live or not.
func (e Env) linkHearer(l core.Link) (project string, personal core.Handle) {
	owner := e.linkOwner(l)
	if owner.Project.IsZero() {
		return "", owner.Handle
	}
	a, _, err := e.hearer(l.Hub, owner, 0)
	if err != nil {
		fmt.Fprintf(Diagnostics, "who holds the project %s: %v\n", owner.Project.Name, err)
	}
	return owner.Project.Name, a.Handle
}

// ReadCockpitView returns, for the caller whose environment getenv reads,
// the view of req.Session, an Epic linked to the Hub in scope, or without
// req.Session the summary of every Epic linked to it.
func (e Env) ReadCockpitView(ctx context.Context, getenv func(string) string, req CockpitViewRequest) (json.RawMessage, error) {
	if req.ClosedWithin != 0 && !req.IncludeClosed {
		return nil, fmt.Errorf("%w: --closed-within requires --include-closed", ErrUsage)
	}
	if req.ClosedWithin < 0 {
		return nil, fault.New(fault.InvalidInput, "--closed-within must be positive")
	}
	op, err := e.ResolveOperator(getenv)
	if err != nil {
		return nil, err
	}
	if !op.Seated() && req.Session != "" && req.Hub == "" && req.Personal == "" {
		// An Epic of no Hub (opened with none configured, NoHub) is no
		// Hub's to scope: the Operator names it.
		if key, ok, err := e.unlinkedEpic(req.Session); err != nil || ok {
			if err != nil {
				return nil, err
			}
			return e.cockpitSession(key)
		}
	}
	scope, err := e.cockpitScope(op, req)
	if err == nil && op.Agent != nil {
		scope.agentSession = op.Agent.SessionID
	}
	if err != nil {
		return nil, err
	}
	links, err := e.Store.Links()
	if err != nil {
		return nil, err
	}
	var linked []core.Link
	seen := map[core.SessionKey]bool{}
	for _, l := range links {
		if !seen[l.Epic] && scope.matches(e, l) {
			seen[l.Epic] = true
			linked = append(linked, l)
		}
	}
	if req.Session != "" {
		for _, l := range linked {
			if l.Epic.SessionID == req.Session {
				return e.cockpitSession(l.Epic)
			}
		}
		return nil, refused(fmt.Sprintf("the cockpit of %s reading the view of %s", cockpitWhose(scope), req.Session), core.Decision{Reason: core.ReasonNotLinked})
	}
	out := CockpitView{Schema: ViewSchema, Hub: scope.hubDir, Epics: []CockpitEpic{}}
	if scope.self != nil {
		out.Personal, out.SessionID = scope.self.Handle, scope.self.SessionID
	}
	var cutoff time.Time
	if req.IncludeClosed {
		within := req.ClosedWithin
		if within <= 0 {
			within = DefaultClosedWithin
		}
		now := time.Now().UTC()
		if e.Now != nil {
			now = e.Now().UTC()
		}
		cutoff = now.Add(-within)
	}
	type closedCandidate struct {
		epic     CockpitEpic
		closedAt time.Time
	}
	seenLive := map[string]bool{}
	seenClosed := map[string]bool{}
	var closedMatched []closedCandidate
	for _, l := range linked {
		c, err := e.cockpitEpic(l.Epic)
		if err != nil {
			return nil, err
		}
		c.Project, c.PreferredPersonal = e.linkHearer(l)
		// A closed Epic that still carries a link from another Hub/session is
		// no longer live: exclude it from default `epic list` and apply the
		// same --include-closed + --closed-within gate while honoring its link.
		if c.Lifecycle != nil && c.Lifecycle.State == store.EpicClosed {
			if req.IncludeClosed && !seenClosed[l.Epic.SessionID] {
				closedAt := closedTimestamp(c.Lifecycle.ClosedAt, c.Lifecycle.UpdatedAt)
				if !closedAt.IsZero() && !closedAt.Before(cutoff) {
					seenClosed[l.Epic.SessionID] = true
					closedMatched = append(closedMatched, closedCandidate{epic: c, closedAt: closedAt})
				}
			}
			continue
		}
		seenLive[l.Epic.SessionID] = true
		out.Epics = append(out.Epics, c)
	}
	if req.IncludeClosed {
		archived, err := e.archivedClosedEpics(scope, seenLive, seenClosed, cutoff)
		if err != nil {
			return nil, err
		}
		for _, a := range archived {
			closedMatched = append(closedMatched, closedCandidate{epic: a.epic, closedAt: a.closedAt})
		}
		slices.SortFunc(closedMatched, func(a, b closedCandidate) int {
			return cmp.Or(b.closedAt.Compare(a.closedAt), cmp.Compare(a.epic.SessionID, b.epic.SessionID))
		})
		for _, m := range closedMatched {
			out.Epics = append(out.Epics, m.epic)
		}
	}
	if out.Slots, err = e.scopeSlots(scope); err != nil {
		return nil, err
	}
	b, err := json.MarshalIndent(out, "", "  ")
	return append(b, '\n'), err
}

// EpicSlot is an Epic worktree (store.SlotAcquisition): on `epic list`,
// one not yet released (held, dispatched with no answer recorded, or a
// release git-slot kept or that is uncertain) with what the operator does
// next; on `epic close`, also one released or ended.
type EpicSlot struct {
	Acquisition    string `json:"acquisition"`
	State          string `json:"state"`
	Repo           string `json:"repo"`
	Slot           string `json:"slot,omitempty"`
	Path           string `json:"path,omitempty"`
	Branch         string `json:"branch"`
	ObservedBranch string `json:"observed_branch,omitempty"`
	SessionID      string `json:"session_id,omitempty"`
	OpID           string `json:"op_id,omitempty"`
	Reason         string `json:"reason,omitempty"`
	Detail         string `json:"detail,omitempty"`
	Next           string `json:"next_action,omitempty"`
	// Record is the acquisition's file.
	Record string `json:"record"`
	// Worktree is how many paths are dirty and commits unpushed in a slot
	// git-slot kept, as epic close found it (epic diff shows them).
	Worktree *WorktreeStatus `json:"worktree,omitempty"`
}

// scopeSlots are the Epic worktrees not yet released of scope's Hub, and
// those opened with no Hub: an agent's own (the session it opened them
// from), or, for the user (a caller that is no agent), every one, so none
// is left unlisted when the agent that opened it is gone.
func (e Env) scopeSlots(scope cockpitScope) ([]EpicSlot, error) {
	all, err := e.Store.SlotAcquisitions()
	if err != nil {
		return nil, err
	}
	var out []EpicSlot
	for _, a := range all {
		if !a.Open() {
			continue
		}
		switch {
		case a.Hub != "":
			if a.Hub != scope.hubDir {
				continue
			}
		case scope.agentSession != "":
			// An Epic opened with no Hub is the agent's that opened it.
			if a.OpenerSessionID != scope.agentSession {
				continue
			}
		}
		out = append(out, e.epicSlot(a))
	}
	return out, nil
}

// epicSlot is a as `epic list` and `epic close` report it.
func (e Env) epicSlot(a store.SlotAcquisition) EpicSlot {
	s := EpicSlot{Acquisition: a.ID, State: a.State, Repo: a.Repo, Slot: a.Slot, Path: a.Path, Branch: a.Branch,
		ObservedBranch: a.ObservedBranch, SessionID: a.SessionID, OpID: a.OpID, Reason: a.Reason, Detail: a.Detail,
		Record: e.Store.SlotAcquisitionPath(a.ID)}
	if a.Open() {
		s.Next = slotNext(a, s.Record)
	}
	return s
}

// slotNext is the operator's next action for an Epic worktree not yet
// released.
func slotNext(a store.SlotAcquisition, record string) string {
	repo := shellQuote(a.Repo)
	park := "git-slot -C " + repo + " park " + shellQuote(a.Slot) + " --lease " + shellQuote(a.Lease)
	switch {
	case a.State == store.AcqHeld && a.SessionID != "":
		return "`corex epic close " + a.SessionID + " --asked \"<the user's words>\"` releases it with the Epic (again, if the Epic is closed already)"
	case a.State == store.AcqHeld:
		return "its open ended before recording a session: once no Epic works in " + shellQuote(a.Path) + ", `" + park + "` releases it"
	case a.State == store.AcqKept && a.SessionID != "":
		return "git-slot kept it (" + a.Reason + "): `corex epic diff " + a.SessionID + "` shows its dirty files and unpushed commits; settle " + shellQuote(a.Path) + " (commit and push, or approve the hook), then retry `corex epic close " + a.SessionID + " --asked \"<the user's words>\"` or run `" + park + "`"
	case a.State == store.AcqKept:
		return "git-slot kept it (" + a.Reason + "): settle " + shellQuote(a.Path) + " (commit and push, or approve the hook), then `" + park + "`"
	case a.Lease != "":
		return "whether it was released is unknown (" + a.Reason + "): `git-slot -C " + repo + " ls` shows it; `" + park + "` releases it only if it is still this occupancy"
	case a.Slot != "":
		return "git-slot changed " + a.Slot + " (" + shellQuote(a.Path) + ") for " + a.Branch + " with no lease (" + a.Reason + "), so nothing proves it is this Epic's: check `git-slot -C " + repo + " ls`, release that slot yourself if it is, then remove " + shellQuote(record)
	}
	return "git-slot may have assigned " + a.Branch + " with no answer recorded, so no lease proves which slot is this Epic's: check `git-slot -C " + repo + " ls`, release that slot yourself if it is, then remove " + shellQuote(record)
}

type archivedClosedEpic struct {
	epic     CockpitEpic
	closedAt time.Time
}

func (e Env) archivedClosedEpics(scope cockpitScope, seenLive, seenClosed map[string]bool, cutoff time.Time) ([]archivedClosedEpic, error) {
	lcs, err := e.Store.EpicLifecycles()
	if err != nil {
		return nil, err
	}
	var out []archivedClosedEpic
	for _, lc := range lcs {
		if lc.SessionID == "" || lc.State != store.EpicClosed || seenLive[lc.SessionID] || seenClosed[lc.SessionID] {
			continue
		}
		closedAt := closedTimestamp(lc.ClosedAt, lc.UpdatedAt)
		if closedAt.IsZero() || closedAt.Before(cutoff) {
			continue
		}
		matched, ok := e.closedGrantMatch(scope, lc)
		if !ok {
			continue
		}
		seenClosed[lc.SessionID] = true
		c, err := e.cockpitEpic(matched.Epic)
		if err != nil {
			return nil, err
		}
		c.Project, c.PreferredPersonal = e.linkHearer(matched)
		out = append(out, archivedClosedEpic{epic: c, closedAt: closedAt})
	}
	return out, nil
}

// closedGrantMatch checks whether scope was authorized for lc when lc closed.
// Only positive grant evidence recorded in lc.ClosedLinks authorizes an
// unlinked closed Epic; pre-upgrade tombstones without ClosedLinks cannot prove
// an opener's grant was still effective at close, so they remain visible only
// through surviving links (handled in ReadCockpitView's linked loop).
func (e Env) closedGrantMatch(scope cockpitScope, lc store.EpicLifecycle) (core.Link, bool) {
	for _, l := range lc.ClosedLinks {
		if scope.matches(e, l) {
			return l, true
		}
	}
	return core.Link{}, false
}

// closedTimestamp is when an Epic closed, or, of a record that does not say,
// when it was last written.
func closedTimestamp(closed *time.Time, updated time.Time) time.Time {
	if closed != nil && !closed.IsZero() {
		return closed.UTC()
	}
	return updated.UTC()
}

func cockpitWhose(s cockpitScope) string {
	switch {
	case s.self != nil:
		return string(s.self.Handle)
	case s.hubDir != "":
		return "the Hub " + s.hubDir
	}
	return "this caller"
}

// cockpitScope is the Hub whose linked Epics op reads and writes.
//
// A personal agent reads its own Hub, by its own endpoint alone
// (core.LinkMatchesPersonal); --personal only narrows that to the Epics the
// named personal agent opened or prefers, live or not (§4.2(8)), so naming
// one outside the scope reads nothing; a directory it does not work in is
// refused. Any other Operator reads the Hub --hub names, else the Hub of
// the live personal agent --personal names, else the default Hub; with none
// of them, it names one. However many of the Hub's personal agents are
// live, none, one, or several, the scope is the same Hub.
func (e Env) cockpitScope(op Operator, req CockpitViewRequest) (cockpitScope, error) {
	recs, err := e.agents()
	if err != nil {
		return cockpitScope{}, err
	}
	if op.Personal() {
		caller := *op.Agent
		if req.Hub != "" && !fsutil.DirWithin(caller.Cwd, req.Hub) {
			return cockpitScope{}, refusal(fault.PermissionDenied, "refused", "%s does not work in %s", caller.Handle, req.Hub)
		}
		me, err := e.gatewayEndpoint(caller)
		if err != nil {
			return cockpitScope{}, err
		}
		own := op.HubDir
		if own == "" {
			own = me.Hub.Dir()
		}
		scope := cockpitScope{members: []core.Endpoint{me}, hubDir: own, strict: true, self: &caller}
		if req.Personal != "" {
			// A filter inside the caller's own scope (§4.2(8)): members
			// stays the caller alone, so naming anyone, live, departed, or
			// unknown, only narrows what the caller may read already.
			scope.personal, scope.named = core.Handle(req.Personal), personalRecord(recs, caller, me, core.Handle(req.Personal))
		}
		return scope, nil
	}
	scope := cockpitScope{personal: core.Handle(req.Personal)}
	if own, ok := op.seatHub(); ok {
		// A seat of a Hub (a pane's personal agent of one, or a registered
		// endpoint): its own Hub, and --hub naming another is refused.
		if req.Hub != "" && !sameHubDir(req.Hub, own) {
			return cockpitScope{}, e.Authorize(op, CapEpicRead, Target{HubDir: req.Hub})
		}
		scope.hubDir = own
	}
	if req.Hub != "" && scope.hubDir == "" {
		if scope.hubDir, err = fsutil.ResolvePath(req.Hub); err != nil {
			return cockpitScope{}, fmt.Errorf("%w: --hub %s: %v", ErrUsage, req.Hub, err)
		}
	}
	var named *agent
	if req.Personal != "" {
		for i, r := range recs {
			if r.Live() && core.IsPersonal(r.Role) && placed(r) && r.Handle == core.Handle(req.Personal) {
				named = &recs[i]
			}
		}
		if named == nil {
			return cockpitScope{}, refusal(fault.PermissionDenied, "refused", "no live %s agent is %s", core.PersonalRole, req.Personal)
		}
		ep, err := e.gatewayEndpoint(*named)
		if err != nil {
			return cockpitScope{}, err
		}
		if scope.hubDir != "" && ep.Hub.Dir() != scope.hubDir && !fsutil.DirWithin(named.Cwd, scope.hubDir) {
			return cockpitScope{}, refusal(fault.PermissionDenied, "refused", "no live %s agent matches %s", core.PersonalRole, cockpitTarget(req))
		}
		if scope.hubDir == "" {
			scope.hubDir = ep.Hub.Dir()
		}
		scope.members, scope.named, scope.self = []core.Endpoint{ep}, []core.Endpoint{ep}, named
		return scope, nil
	}
	if scope.hubDir == "" {
		if scope.hubDir, err = e.defaultHubDir(); err != nil {
			return cockpitScope{}, err
		}
	}
	if scope.hubDir == "" {
		if req.Session == "" && req.Personal == "" {
			// No Hub is configured: the caller reads its own unlinked Epic
			// worktrees (scopeSlots), and no Hub's Epics.
			return scope, nil
		}
		return cockpitScope{}, fmt.Errorf("%w: name the Hub whose Epics to read (--hub DIR) or one of its personal agents (--personal HANDLE); no Hub directory is configured", ErrUsage)
	}
	// The Hub's live personal agents, so the session-keyed links of those
	// that predate Hub links are read too.
	for i, r := range recs {
		if !r.Live() || !core.IsPersonal(r.Role) || !placed(r) {
			continue
		}
		ep, err := e.gatewayEndpoint(r)
		if err != nil {
			return cockpitScope{}, err
		}
		if ep.Hub.Dir() == scope.hubDir || ep.Hub == "" && fsutil.DirWithin(r.Cwd, scope.hubDir) {
			scope.members = append(scope.members, ep)
			scope.self = &recs[i]
		}
	}
	if len(scope.members) != 1 {
		scope.self = nil
	}
	return scope, nil
}

// personalRecord is the endpoint a --personal filter of the personal caller
// (me, its endpoint) names, for matching a session-keyed link by its
// session: the caller itself, or the recorded personal agent h, live or
// departed. None for a handle with no such record: only a link preferring h
// then passes the filter.
func personalRecord(recs []agent, caller agent, me core.Endpoint, h core.Handle) []core.Endpoint {
	if h == caller.Handle {
		return []core.Endpoint{me}
	}
	for _, r := range recs {
		if r.Handle == h && core.IsPersonal(r.Role) && placed(r) {
			return []core.Endpoint{r.Endpoint()}
		}
	}
	return nil
}

func cockpitTarget(req CockpitViewRequest) string {
	var parts []string
	if req.Personal != "" {
		parts = append(parts, "--personal "+req.Personal)
	}
	if req.Hub != "" {
		parts = append(parts, "--hub "+req.Hub)
	}
	return strings.Join(parts, " ")
}

// unlinkedEpic is the Epic session whose lifecycle records no Hub and
// that nothing links to; ok is false for any other session.
func (e Env) unlinkedEpic(session string) (core.SessionKey, bool, error) {
	lc, ok, err := e.Store.EpicLifecycle(session)
	if err != nil || !ok || lc.Hub != "" || lc.PersonalSessionID != "" {
		return core.SessionKey{}, false, err
	}
	links, err := e.linksToEpic(session)
	if err != nil || len(links) > 0 {
		return core.SessionKey{}, false, err
	}
	return core.SessionKey{Server: lc.Server, SessionID: session}, true, nil
}

// cockpitLifecycle resolves the lifecycle for cockpit and session views
// (`epic list`, `epic show`). It uses the committed EpicState snapshot unless
// lifecycle.json already holds the durable closed tombstone while state.json
// still lags behind (a crash between PutEpicLifecycle and projectLifecycle).
// Once the snapshot itself is closed, no extra lifecycle.json read runs.
// Revisioned `epic state` reads keep their strict committed state_seq boundary
// in epicstate.go.
func (e Env) cockpitLifecycle(session string, st store.EpicState, hasState bool) (store.EpicLifecycle, bool, error) {
	if hasState && st.Lifecycle != nil {
		if st.Lifecycle.State == store.EpicClosed {
			return *st.Lifecycle, true, nil
		}
		if lc, ok, err := e.Store.EpicLifecycle(session); err != nil {
			return store.EpicLifecycle{}, false, err
		} else if ok && lc.State == store.EpicClosed {
			return lc, true, nil
		}
		return *st.Lifecycle, true, nil
	}
	return e.Store.EpicLifecycle(session)
}

// cockpitSession is the view of the linked Epic epic, with its stored
// hand-back, lifecycle, and grant. An Epic whose watcher has not written a
// view yet but whose lifecycle is recorded synthesizes a view from those
// stored records alone.
func (e Env) cockpitSession(epic core.SessionKey) (json.RawMessage, error) {
	b, ok, err := e.Store.ReadView(epic.SessionID)
	if err != nil {
		return nil, err
	}
	if ok {
		return e.withStored(epic.SessionID, b)
	}
	st, hasState, err := e.Store.EpicStateOf(epic.SessionID)
	if err != nil {
		return nil, err
	}
	lc, hasLC, err := e.cockpitLifecycle(epic.SessionID, st, hasState)
	if err != nil {
		return nil, err
	}
	if !hasLC {
		return nil, ErrNoView
	}
	v := SessionView{Schema: ViewSchema, Session: ViewSession{Server: epic.Server, SessionID: epic.SessionID, Epic: lc.Name}, Lifecycle: showLifecycle(lc),
		Members: []ViewMember{}, Obligations: []ViewObligation{}, Activity: []ViewMessage{}, ControlPlane: []ViewMessage{},
		CoverageGaps: []CoverageGap{{Kind: GapNoView, Note: "the session's watcher has not written the view yet"}},
		Sources:      []string{"lifecycle.json"}}
	if hasState {
		o, _, err := e.Store.EpicOrigin(epic.SessionID)
		if err != nil {
			return nil, err
		}
		v.OpenedBy, v.Stopped, v.Health, v.Progress, v.Observed, v.GrantRevision = o.OpenedBy, st.Stopped != nil, st.Health, st.Progress, cachedObserved(st), st.GrantRevision
	} else if v.OpenedBy, v.Stopped, err = e.epicMarks(epic.SessionID); err != nil {
		return nil, err
	}
	if hb, ok, err := e.Store.HandBack(epic.SessionID); err != nil {
		return nil, err
	} else if ok {
		hb.Unknown = nil
		v.HandBack = &hb
		v.Sources = append(v.Sources, "hand-back.json")
	}
	if g, ok, err := e.grantHead(epic.SessionID); err != nil {
		return nil, err
	} else if ok {
		v.GoalPath, v.GrantPath, v.GrantRevision = g.Goal, g.Grant, g.Revision
		v.Sources = append(v.Sources, "grant.json")
	}
	out, err := json.Marshal(v)
	return append(out, '\n'), err
}

// epicMarks are what an Epic's two files of its own say of it: the program
// that opened it (store.EpicOrigin), "" for none, and whether a stop of its
// work stands (store.EpicStop).
func (e Env) epicMarks(session string) (openedBy string, stopped bool, err error) {
	o, _, err := e.Store.EpicOrigin(session)
	if err != nil {
		return "", false, err
	}
	_, stopped, err = e.Store.EpicStop(session)
	return o.OpenedBy, stopped, err
}

// cockpitEpic is the summary of the linked (or recently closed) Epic epic.
// A stored view that does not decode adds nothing to it.
func (e Env) cockpitEpic(epic core.SessionKey) (CockpitEpic, error) {
	c, _, err := e.cockpitEpicView(epic)
	if errors.As(err, new(viewUndecodable)) {
		return c, nil
	}
	return c, err
}

// viewUndecodable is a stored view.json that does not decode.
type viewUndecodable struct {
	session string
	err     error
}

func (v viewUndecodable) Error() string {
	return fmt.Sprintf("decode the view of %s: %v", v.session, v.err)
}

func (v viewUndecodable) Unwrap() error { return v.err }

// cockpitEpicView is cockpitEpic with the Epic's stored view, read once and
// decoded: nil when there is none; a view that does not decode is a
// viewUndecodable error, with the summary built from the rest.
func (e Env) cockpitEpicView(epic core.SessionKey) (CockpitEpic, *SessionView, error) {
	c := CockpitEpic{SessionID: epic.SessionID, Server: epic.Server}
	st, hasState, err := e.Store.EpicStateOf(epic.SessionID)
	if err != nil {
		return c, nil, err
	}
	lc, hasLC, err := e.cockpitLifecycle(epic.SessionID, st, hasState)
	if err != nil {
		return c, nil, err
	}
	if hasLC {
		c.Lifecycle, c.Name, c.Dir = showLifecycle(lc), lc.Name, lc.Dir
		if c.Server == "" {
			c.Server = lc.Server
		}
		if lc.State == store.EpicHandBack {
			c.Obligation = ObligationHandBack
		}
	}
	if hasState {
		o, _, err := e.Store.EpicOrigin(epic.SessionID)
		if err != nil {
			return c, nil, err
		}
		c.OpenedBy, c.Stopped = o.OpenedBy, st.Stopped != nil
		c.GrantRevision, c.Health, c.Progress, c.Observed = st.GrantRevision, st.Health, st.Progress, cachedObserved(st)
	} else if c.OpenedBy, c.Stopped, err = e.epicMarks(epic.SessionID); err != nil {
		return c, nil, err
	}
	if hb, ok, err := e.Store.HandBack(epic.SessionID); err != nil {
		return c, nil, err
	} else if ok {
		hb.Unknown = nil
		c.HandBack = &hb
	}
	if g, ok, err := e.grantHead(epic.SessionID); err != nil {
		return c, nil, err
	} else if ok {
		c.GoalPath, c.GrantRevision = g.Goal, g.Revision
	}
	b, ok, err := e.Store.ReadView(epic.SessionID)
	if err != nil {
		return c, nil, err
	}
	c.HasView = ok
	if !ok {
		return c, nil, nil
	}
	var v SessionView
	if err := json.Unmarshal(b, &v); err != nil {
		return c, nil, viewUndecodable{session: epic.SessionID, err: err}
	}
	if v.Schema != ViewSchema {
		// JSON null, an object that is no view, or another version: what
		// it says (its obligations) is unknown, not none.
		return c, nil, viewUndecodable{session: epic.SessionID, err: fmt.Errorf("schema %d, want %d", v.Schema, ViewSchema)}
	}
	if c.Name == "" {
		c.Name = v.Session.Epic
	}
	if c.GoalPath == "" {
		c.GoalPath = v.GoalPath
	}
	c.Narrative = v.Narrative
	if c.Progress == nil {
		c.Progress = v.Progress
	}
	return c, &v, nil
}
