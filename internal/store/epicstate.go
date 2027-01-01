package store

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"hash/crc32"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/fsutil"
)

// An Epic's state is the one record corex commits the Epic's facts into and
// publishes its changes from: sessions/<id>/state.json (EpicState), written
// whole once per commit under the Epic's own lock (LockEpicState) — a temp
// file, fsutil.Sync, and a rename — carrying what the Epic is now, the
// revision that says so (StateSeq), and the changes of that commit that still
// have to reach their Hubs (PendingOutbox).
//
// What a consumer reads as the change stream is a Hub's journal
// (extensions/hub-journal/<hash>/journal.jsonl): a line per change of one of
// the Hub's Epics, numbered from 1 (JournalEntry.Seq is its cursor). The
// cursor is the Hub's publication order: a publisher appends the changes of
// its Epic in that Epic's commit order, and two Epics published at once are
// ordered by whichever append went first. Nothing promises the order of one
// Epic's commit against another's. The journal is a published derivative, never a commit point: the
// publisher appends a pending change under its own (Session, OutSeq) key —
// the same key again appends nothing — and only then advances the state's
// Applied watermark for that Hub. A crash between the two leaves the change
// pending; the next publish finds it in the journal and appends nothing.
//
// A journal line is "<length> <crc32> <json>\n". A reader stops before a line
// whose length, checksum, or newline is not whole (one a writer died
// writing), and the next append cuts such a tail off, as a Hub's inbox does.

// EpicStateSchema is the version of the state record and of a journal line.
const EpicStateSchema = 1

// Journal line kinds: an Epic of the Hub now stands as this commit says
// (JournalUpsert), or it is gone from the Hub (JournalRemove: closed and
// unlinked, its links tombstoned).
const (
	JournalUpsert = "upsert"
	JournalRemove = "remove"
	// JournalSeat is a seat event: a change that is no Epic's state, but a
	// notice to a channel seat (a registered endpoint, which has no mailbox
	// and no pane) in the Hub's journal alone.
	JournalSeat = "seat"
)

// JournalMaxLine bounds a journal line, newline included: a longer one is
// refused before it is written, so every line written is one a reader can read.
const JournalMaxLine = 1 << 20

// Intervention kinds: the closed set of what an Epic waits on or suffers.
// A kind a later corex adds is shown and takes no action from an older one.
const (
	InterventionDialogWait         = "dialog_wait"
	InterventionLeadQuestion       = "lead_question"
	InterventionAmendment          = "amendment"
	InterventionHandBack           = "hand_back"
	InterventionStandstill         = "standstill"
	InterventionLeadStalled        = "lead_stalled"
	InterventionLeadDeparted       = "lead_departed"
	InterventionLeadTurnError      = "lead_turn_error"
	InterventionLeadTurnLimit      = "lead_turn_limit"
	InterventionStopThrash         = "stop_thrash"
	InterventionLeadFlag           = "lead_flag"
	InterventionReconcilerDegraded = "reconciler_degraded"
)

// Intervention severities: one that asks someone to act, and one that only
// warns (stop_thrash).
const (
	SeverityActionRequired = "action_required"
	SeverityWarning        = "warning"
)

// An intervention's status: open until corex resolves it, then resolved with
// the reason it (ResolvedReason) — never open again.
const (
	InterventionOpen     = "open"
	InterventionResolved = "resolved"
)

// Audience tiers: for the user alone at once (human_only), or for the Epic's
// owner first and the user only when the route proves no owner or the TTL
// ran out (owner_then_human).
const (
	TierHumanOnly      = "human_only"
	TierOwnerThenHuman = "owner_then_human"
)

// A claim's states: offered to the Epic's owner when the occurrence opened (or
// after an escalation handed it back to the owner), and active once the owner
// took it up.
const (
	ClaimOffered = "offered"
	ClaimActive  = "active"
)

// A delivery slot's states: chosen when an occurrence entered the human queue,
// begun once its endpoint took it to send, accepted when the endpoint recorded
// that it went out, and uncertain when an attempt was made and its outcome is
// not known. Only one slot is active for an occurrence.
const (
	SlotChosen    = "chosen"
	SlotBegun     = "begun"
	SlotAccepted  = "accepted"
	SlotUncertain = "uncertain"
)

// InterventionClaim is the one claim on an occurrence: who may dispose of it,
// under which work epoch, and when the claim ends. A claim is offered to the
// Epic's owner when an owner_then_human occurrence opens; the owner's explicit
// claim makes it active. An escalation clears the claim and advances the
// occurrence's work epoch, so a worker holding the epoch before it cannot
// dispose of the occurrence afterwards.
type InterventionClaim struct {
	// Seat is the seat the claim is offered to or held by: pane:<handle> for
	// an agent adopted in a pane, channel:<id> for a registered endpoint.
	Seat string `json:"seat,omitempty"`
	// Generation is the endpoint binding's generation the claim was made
	// under, and Hub the Hub directory that binding is of, for a channel
	// seat: an endpoint id is of one Hub, and two Hubs may each have an
	// endpoint of one id.
	Generation int    `json:"generation,omitempty"`
	Hub        string `json:"hub,omitempty"`
	// Incarnation is the pane agent the claim was made to, for a pane seat:
	// the process that ran its handle then. An agent of another incarnation
	// is not the one the claim names.
	Incarnation  string     `json:"incarnation,omitempty"`
	WorkEpoch    int64      `json:"work_epoch,omitempty"`
	State        string     `json:"state"`
	ClaimedAt    *time.Time `json:"claimed_at,omitempty"`
	ExpiresAt    *time.Time `json:"expires_at,omitempty"`
	HardDeadline *time.Time `json:"hard_deadline,omitempty"`
	// Unknown is what a later corex wrote here (unknown.go).
	Unknown jsontext.Value `json:",embed"`
}

// InterventionHandoff is what the owner leaves the human queue when an
// occurrence escalates: its summary, the choices it offers, what blocks it,
// the checks it ran, and the hand-back it rests on.
type InterventionHandoff struct {
	By string `json:"by,omitempty"`
	// Reason is why the occurrence entered the human queue: what the owner
	// decided (owner_escalated), the ceiling (ceiling), no live owner
	// (no_live_owner), a ring that failed (ring_failed), the owner's seat
	// departing (owner_departed), or the owner's turn ending with the
	// occurrence still open (turn_ended).
	Reason   string   `json:"reason,omitempty"`
	Summary  string   `json:"summary,omitempty"`
	Choices  []string `json:"choices,omitempty"`
	Blocked  []string `json:"blocked_items,omitempty"`
	Checks   []string `json:"checks,omitempty"`
	ChecksOK bool     `json:"checks_ok,omitempty"`
	// GrantRevision, HandBackSeq, and HandBackDigest are the publication
	// tuple the handoff rests on, as the occurrence recorded it when it
	// opened: 0 and "" for evidence unknown.
	GrantRevision  int    `json:"grant_revision,omitempty"`
	HandBackSeq    int    `json:"hand_back_seq,omitempty"`
	HandBackDigest string `json:"hand_back_digest,omitempty"`
	// Unknown is what a later corex wrote here (unknown.go).
	Unknown jsontext.Value `json:",embed"`
}

// InterventionTurn is the turn of the owner that took the occurrence up: the
// handle whose turn ledger it is, the seq of that turn, and the incarnation
// the owner ran as. The end of that very turn (the same handle, seq, and
// incarnation) with the occurrence still open escalates it; the end of any
// other turn does not.
type InterventionTurn struct {
	Handle      core.Handle `json:"handle,omitempty"`
	Seq         uint64      `json:"seq,omitempty"`
	Incarnation string      `json:"incarnation,omitempty"`
	// Unknown is what a later corex wrote here (unknown.go).
	Unknown jsontext.Value `json:",embed"`
}

// InterventionDelivery is the single slot an occurrence in the human queue is
// pushed from: the endpoint chosen, the generation it was chosen under, the
// attempt, and what came of it. Choosing the slot is not sending it: the
// endpoint's own begin CAS comes before anything leaves, and an attempt whose
// outcome is unknown is reconciled as the same attempt, never re-sent to a
// second endpoint.
type InterventionDelivery struct {
	// Hub is the Hub directory the chosen endpoint belongs to: an endpoint
	// id is of one Hub, and two Hubs may each have an endpoint of one id.
	Hub string `json:"hub,omitempty"`
	// Endpoint is the endpoint id of the slot, of the occurrence's Hub.
	Endpoint   string `json:"endpoint,omitempty"`
	Generation int    `json:"generation,omitempty"`
	Attempt    int    `json:"attempt,omitempty"`
	// Selection is the token of this choice of the slot: chosen again (its
	// lease ran out, its endpoint could not be told, its facts changed), the
	// slot is another choice, and the begin of the choice before it is
	// refused (delivery_slot_moved).
	Selection string     `json:"selection,omitempty"`
	State     string     `json:"state"`
	ChosenAt  time.Time  `json:"chosen_at,omitzero"`
	BegunAt   *time.Time `json:"begun_at,omitempty"`
	ExpiresAt *time.Time `json:"expires_at,omitempty"`
	// Ref is the endpoint's own reference for what it sent.
	Ref string `json:"ref,omitempty"`
	// Unknown is what a later corex wrote here (unknown.go).
	Unknown jsontext.Value `json:",embed"`
}

// InterventionAudience is who an open intervention asks: the tier, the owner
// it is routed to first (OwnerTarget, with OwnerHub, the Hub directory of a
// channel owner's endpoint: an endpoint id is of one Hub, and the same id in
// another Hub is another seat), the recorded reason of that route
// (RouteReason, what an escalation is decided from — never a fresh guess),
// when it escalates if it is still open (EscalateAt), and whether it has
// escalated to the human queue (EscalatedToHuman). The owner it names stands
// after an escalation clears the claim: the delivery slot ranks an endpoint
// told what it owns by it.
type InterventionAudience struct {
	Tier             string     `json:"tier"`
	OwnerTarget      string     `json:"owner_target,omitempty"`
	OwnerHub         string     `json:"owner_hub,omitempty"`
	RouteReason      string     `json:"route_reason,omitempty"`
	EscalateAt       *time.Time `json:"escalate_at,omitempty"`
	EscalatedToHuman bool       `json:"escalated_to_human,omitempty"`
	// Unknown is what a later corex wrote here (unknown.go).
	Unknown jsontext.Value `json:",embed"`
}

// InterventionSource is the Hub inbox entry an intervention is about: the Hub
// directory, the id of the inbox store that numbers its entries, and the
// entry's seq. Every part counts: an entry of another Hub, or the seq of
// another store (one whose log started over), is another object, and nothing
// said about it resolves this intervention. Key names the source in an
// occurrence id: it is the same for the same entry for good, and another one
// for any other.
type InterventionSource struct {
	Hub     string `json:"hub"`
	StoreID string `json:"store_id"`
	Seq     int64  `json:"seq"`
	// Unknown is what a later corex wrote here (unknown.go).
	Unknown jsontext.Value `json:",embed"`
}

// Key is the source as an occurrence id names it: the Hub directory hashed,
// the store id, and the seq.
func (src InterventionSource) Key() string {
	return hubDirHash(src.Hub) + ":" + src.StoreID + ":" + strconv.FormatInt(src.Seq, 10)
}

// Is reports whether src is the entry of the Hub directory hub, in the inbox
// store storeID, at seq.
func (src InterventionSource) Is(hub, storeID string, seq int64) bool {
	return src.Hub == hub && src.StoreID == storeID && src.Seq == seq
}

// Intervention is one thing an Epic waits on or suffers, first-class: its
// stable occurrence id (ID), what it is (Kind, Severity), whether it is open
// (Status), whom it asks (Audience), where its evidence is (By, Pane,
// Sources, AmendID, HandBackSeq), and how corex resolved it (ResolvedAt,
// ResolvedReason). Only corex writes a resolution, and only for the object the
// intervention is about: a plain message or another object's approval never
// resolves it.
//
// Sources are the Hub inbox entries the intervention is about, in the order
// they came: the first is the entry that opened it (its Key is in ID), and a
// fault of the lead's turns adds each later report of the same segment as it
// arrives, so that what a later report says is bound to the occurrence that
// accepted it. Incarnation is the process of the agent By that the
// intervention belongs to, where one does: a fault of a lead's turns is of
// that lead's process, and another process of the same handle is another land
// of the same handle.
type Intervention struct {
	ID          string               `json:"id"`
	Kind        string               `json:"kind"`
	Severity    string               `json:"severity"`
	Status      string               `json:"status"`
	Audience    InterventionAudience `json:"audience"`
	By          core.Handle          `json:"by,omitempty"`
	Incarnation string               `json:"incarnation,omitempty"`
	Pane        string               `json:"pane,omitempty"`
	Hub         string               `json:"hub,omitempty"`
	Sources     []InterventionSource `json:"sources,omitempty"`
	AmendID     string               `json:"amend_id,omitempty"`
	HandBackSeq int                  `json:"hand_back_seq,omitempty"`
	// HandBackDigest and GrantRevision are the publication tuple the
	// occurrence is about, recorded as it opened: for an occurrence about a
	// hand-back, the digest of the report and the grant revision it declared
	// (1 for an undeclared one); for any other, the grant head it opened
	// against and no digest. A tuple the record carried no digest for is
	// unknown evidence: digest "" and revision 0, never a revision guessed
	// from the grant head then. A factual handoff names this tuple.
	HandBackDigest string   `json:"hand_back_digest,omitempty"`
	GrantRevision  int      `json:"grant_revision,omitempty"`
	Subject        string   `json:"subject,omitempty"`
	Summary        string   `json:"summary,omitempty"`
	Choices        []string `json:"choices,omitempty"`
	// Answer is the answer admitted for an occurrence a reply answers (a
	// lead's question, a lead's flag): the one reply allowed to answer it.
	// Once one reply holds it, no other answers it, whoever asks. nil for an
	// intervention no reply answers, or none has taken it yet.
	Answer *InterventionAnswer `json:"answer,omitempty"`
	// Refused names the operations refused as stale for this occurrence —
	// a fence that no longer stood — before anything was delivered: an
	// answer taken under that fence is retired, and the refusal is kept for
	// good, whatever stop stands later. The occurrence waits for another
	// operation's answer.
	Refused []InterventionRefusal `json:"refused,omitempty"`
	// WorkEpoch counts the escalation edges of the occurrence: a worker that
	// holds the epoch from before an escalation cannot dispose of it after
	// it (stale_work_epoch).
	WorkEpoch int64 `json:"work_epoch,omitempty"`
	// Claim is the one claim on the occurrence: offered to its owner when an
	// owner_then_human occurrence opens, active once the owner took it up,
	// and cleared by an escalation.
	Claim *InterventionClaim `json:"claim,omitempty"`
	// Handoff is what the owner left the human queue when it escalated.
	Handoff *InterventionHandoff `json:"handoff,omitempty"`
	// Delivery is the single active delivery slot of the human queue for
	// this occurrence.
	Delivery *InterventionDelivery `json:"delivery,omitempty"`
	// OwnerTurn is the turn of the owner the occurrence was rung to: the
	// owner's turn ledger when the ring reached the owner. A turn that was
	// already running then is not the occurrence's: one that began after it
	// is, and its end with the occurrence still open escalates it.
	OwnerTurn      *InterventionTurn `json:"owner_turn,omitempty"`
	OpenedAt       time.Time         `json:"opened_at"`
	ResolvedAt     *time.Time        `json:"resolved_at,omitempty"`
	ResolvedReason string            `json:"resolved_reason,omitempty"`
	// Unknown is what a later corex wrote here (unknown.go).
	Unknown jsontext.Value `json:",embed"`
}

// HasSource reports whether the intervention is about the Hub inbox entry of
// the Hub directory hub, in the inbox store storeID, at seq (one of its
// Sources).
func (x Intervention) HasSource(hub, storeID string, seq int64) bool {
	return slices.ContainsFunc(x.Sources, func(src InterventionSource) bool { return src.Is(hub, storeID, seq) })
}

// InterventionAnswer is the answer admitted for an intervention's occurrence:
// the one reply allowed to answer it, named by its operation (Op: the name
// the reply's Hub inbox entry is kept under), the Hub whose operator
// namespace that name is one of (Hub: the same scope as the inbox key
// operator:<op> every operator send of it writes under), the digest of the
// request it was admitted for (Request: the Epic, the entry's source, the
// occurrence, the body, and the fence when there is one), when it was
// admitted (At), and the stop fence the request came with (Fence, nil for an
// ordinary unfenced answer). An occurrence is answered once, whatever
// operation or channel asks; a reply to it after another operation's answer
// holds it answers nothing and says what became of that answer. The operation
// that holds the answer is bound to that one request — another request under
// its name is refused, never served from the answer. What became of the
// answer is not kept here: the answer's reply in the Hub inbox and its
// delivery record say it (sending, confirmed, or uncertain).
type InterventionAnswer struct {
	Op string `json:"op"`
	// Hub is the Hub whose operator namespace the operation names: an
	// operation is one request there, the same scope as the inbox key it
	// sends under (operator:<op>).
	Hub     string    `json:"hub,omitempty"`
	Request string    `json:"request,omitempty"`
	At      time.Time `json:"at"`
	// Fence is the stop the answer was taken under. An unfenced answer has
	// none, and no stop's change retires it.
	Fence *AnswerFence `json:"fence,omitempty"`
	// Unknown is what a later corex wrote here (unknown.go).
	Unknown jsontext.Value `json:",embed"`
}

// AnswerFence is the stop expectation a fenced reply came with, as the answer
// taken under it keeps it: Stopped says the reply expected the Epic stopped,
// and Against is the stop that stood when the answer was taken — the stop
// its send may end — or none, when the reply expected the Epic not stopped.
// The fence stands while the Epic's stop is what it accepted: that very stop
// still standing, or its clear this answer's own operation's (a send that
// ended it and died); or no stop standing, for a fence expecting none.
type AnswerFence struct {
	Stopped bool `json:"stopped"`
	// Against is the stop accepted when Stopped is true; nil for a fence
	// expecting the Epic not stopped.
	Against *EpicStop `json:"against,omitempty"`
	// Epoch is the stop transition the fence expecting the Epic not stopped
	// was taken at: the clear of the last stop (EpicState.StopEpoch). A stop
	// set and cleared again since is another transition, and the fence
	// stands for neither. 0 for a fence recorded before the epoch was kept.
	Epoch int64 `json:"epoch,omitempty"`
	// Unknown is what a later corex wrote here (unknown.go).
	Unknown jsontext.Value `json:",embed"`
}

// InterventionRefusal is an operation refused as stale from answering an
// intervention: Op names the operation, Hub the Hub whose operator namespace
// it is one of, and Request the digest of the request it was refused for.
// The refusal is for good: the operation stays refused whatever stop stands
// later — it neither answers the occurrence nor ends a stop for it — and
// under any other request its name is refused as taken.
type InterventionRefusal struct {
	Op      string    `json:"op"`
	Hub     string    `json:"hub,omitempty"`
	Request string    `json:"request,omitempty"`
	At      time.Time `json:"at"`
	// Unknown is what a later corex wrote here (unknown.go).
	Unknown jsontext.Value `json:",embed"`
}

// Resolution names an intervention a commit resolved, and the reason it did.
type Resolution struct {
	ID     string `json:"id"`
	Reason string `json:"resolved_reason"`
	// Unknown is what a later corex wrote here (unknown.go).
	Unknown jsontext.Value `json:",embed"`
}

// Change is what one commit says happened to one Epic: upsert or remove, the
// event's stable code, and the interventions it opened, resolved, escalated
// to the human queue, or otherwise changed what is visible of one (Updated:
// its audience, the owner it went to and why).
type Change struct {
	Kind      string       `json:"kind"`
	Event     string       `json:"event"`
	Opened    []string     `json:"opened,omitempty"`
	Resolved  []Resolution `json:"resolved,omitempty"`
	Escalated []string     `json:"escalated,omitempty"`
	Updated   []string     `json:"updated,omitempty"`
	// ToSeat and FromSeat name the seats a change is for and from, when it is
	// a seat event: a message for a channel seat (one with no mailbox and no
	// pane), or the Epic moving from one seat to another. HubSeq is the Hub
	// inbox entry a seat message is about, 0 for none.
	ToSeat   core.Seat `json:"to_seat,omitempty"`
	FromSeat core.Seat `json:"from_seat,omitempty"`
	HubSeq   int64     `json:"hub_seq,omitempty"`
	// NoteKey is the stable identity of a seat event (the ring or the
	// ownership transfer it tells of): the journal keeps one line per key,
	// however many times a retry publishes the same note.
	NoteKey string `json:"note_key,omitempty"`
}

// OutboxEntry is one immutable change of an Epic state, with the Hubs whose
// journals it has to reach (Targets, the Hub directories; none for an Epic of
// no Hub, which lives in its state alone). Seq numbers the Epic's outbox
// entries from 1 and is the key a Hub's journal dedupes on.
type OutboxEntry struct {
	Seq       int64        `json:"seq"`
	Rev       int64        `json:"rev"`
	At        time.Time    `json:"at"`
	Kind      string       `json:"kind"`
	Event     string       `json:"event"`
	Opened    []string     `json:"opened,omitempty"`
	Resolved  []Resolution `json:"resolved,omitempty"`
	Escalated []string     `json:"escalated,omitempty"`
	Updated   []string     `json:"updated,omitempty"`
	ToSeat    core.Seat    `json:"to_seat,omitempty"`
	FromSeat  core.Seat    `json:"from_seat,omitempty"`
	HubSeq    int64        `json:"hub_seq,omitempty"`
	NoteKey   string       `json:"note_key,omitempty"`
	Targets   []string     `json:"targets,omitempty"`
	// Unknown is what a later corex wrote here (unknown.go).
	Unknown jsontext.Value `json:",embed"`
}

// EpicState is sessions/<id>/state.json: the Epic's one committed record.
// StateSeq is its revision, bumped by every commit that changes it;
// Lifecycle, Progress, Observed, Health, and Interventions are what the Epic
// is now; PendingOutbox are the changes of recent commits not yet in every
// target Hub's journal, and Applied is the highest outbox Seq each Hub's
// journal has kept (its watermark).
type EpicState struct {
	Schema    int       `json:"schema"`
	SessionID string    `json:"session_id"`
	StateSeq  int64     `json:"state_seq"`
	UpdatedAt time.Time `json:"updated_at"`

	Lifecycle *EpicLifecycle `json:"lifecycle,omitempty"`
	// Stopped is the Epic's stop latch as this record holds it: the stop that
	// stands until something is said to the lead again, nil for none. It is
	// the projection's `stopped`, and the record is where it is read from
	// (store.EpicStop keeps the latch the writers read).
	Stopped *EpicStop `json:"stopped,omitempty"`
	// StopEpoch counts the Epic's stop transitions: each stop set and each
	// lift advances it, so a lift that read an older epoch cannot clear a
	// stop set after it (the ABA a blind lift would take).
	StopEpoch int64 `json:"stop_epoch,omitempty"`

	// OriginContract and OriginContractSHA256 are the contract path and its
	// digest as revision 1 of the grant recorded them: the Epic's identity
	// across revisions.
	OriginContract       string `json:"origin_contract,omitempty"`
	OriginContractSHA256 string `json:"origin_contract_sha256,omitempty"`
	// GrantRevision is the head revision of the Epic's grant.
	GrantRevision int `json:"grant_revision,omitempty"`
	// WorkEpoch counts the Epic's escalation edges: every escalation of any
	// of its occurrences advances it, so a delivery claim taken under the
	// epoch before is stale after it, and two escalations of two occurrences
	// move the token twice (the max of per-occurrence epochs would not).
	WorkEpoch int64 `json:"work_epoch,omitempty"`
	// Delivery is the Epic's delivery claim, its publication attempt, and
	// its publication_in_flight reservation (store.DeliveryPublication).
	Delivery *DeliveryPublication `json:"delivery,omitempty"`

	// Interventions is every intervention of the Epic, open ones and
	// resolved ones, in the order they opened.
	Interventions []Intervention `json:"interventions"`
	// Health is the latest supervision health published by HubSupervisor
	// (checked_at + ttl_seconds so consumers detect staleness explicitly).
	Health *SupervisorHealth `json:"health,omitempty"`
	// Progress is what the lead declared (`epic progress`); nil until it
	// declares any.
	Progress *EpicProgress `json:"progress,omitempty"`
	// Observed is what HubSupervisor observed from git branches and review
	// mail since Progress.UpdatedAt (or OpenedAt when Progress is nil).
	Observed *ObservedProgress `json:"observed,omitempty"`

	OutboxSeq     int64         `json:"outbox_seq,omitempty"`
	PendingOutbox []OutboxEntry `json:"pending_outbox,omitempty"`
	// Applied is each target Hub's published watermark: the highest outbox
	// Seq its journal has kept.
	Applied map[string]int64 `json:"applied_seq,omitempty"`

	// Unknown is what a later corex wrote here (unknown.go).
	Unknown jsontext.Value `json:",embed"`
}

// SupervisorHealth is the supervision freshness and reachability published by
// HubSupervisor onto EpicState. A consumer treats health as stale once
// now > CheckedAt + TTLSeconds*time.Second rather than fabricating healthy or
// closed state.
type SupervisorHealth struct {
	CheckedAt        time.Time      `json:"checked_at"`
	TTLSeconds       int            `json:"ttl_seconds"`
	LastReconciledAt *time.Time     `json:"last_reconciled_at,omitempty"`
	RexReachable     bool           `json:"rex_reachable"`
	DegradedReason   string         `json:"degraded_reason,omitempty"`
	Unknown          jsontext.Value `json:",embed"`
}

// Note records c as a change of this commit, for the Hubs given (deduplicated
// and sorted; none for an Epic of no Hub), appends it to the pending outbox,
// and returns its outbox Seq. The caller commits the state that carries it
// (CommitEpicState): the change is committed with the facts it describes.
func (st *EpicState) Note(at time.Time, targets []string, c Change) int64 {
	st.OutboxSeq++
	e := OutboxEntry{Seq: st.OutboxSeq, Rev: st.StateSeq + 1, At: at.UTC(), Kind: c.Kind, Event: c.Event,
		Opened: slices.Clip(slices.Clone(c.Opened)), Resolved: slices.Clip(slices.Clone(c.Resolved)),
		Escalated: slices.Clip(slices.Clone(c.Escalated)), Updated: slices.Clip(slices.Clone(c.Updated)),
		ToSeat: c.ToSeat, FromSeat: c.FromSeat, HubSeq: c.HubSeq, NoteKey: c.NoteKey}
	for _, t := range targets {
		if t != "" && !slices.Contains(e.Targets, t) {
			e.Targets = append(e.Targets, t)
		}
	}
	slices.Sort(e.Targets)
	st.PendingOutbox = append(st.PendingOutbox, e)
	return e.Seq
}

// Intervention returns the intervention of id, nil for none.
func (st *EpicState) Intervention(id string) *Intervention {
	if i := slices.IndexFunc(st.Interventions, func(x Intervention) bool { return x.ID == id }); i >= 0 {
		return &st.Interventions[i]
	}
	return nil
}

// OpenInterventions is the interventions still open, in the order they opened.
func (st EpicState) OpenInterventions() []Intervention {
	var out []Intervention
	for _, x := range st.Interventions {
		if x.Status == InterventionOpen {
			out = append(out, x)
		}
	}
	return out
}

// Paths of the state record and of a Hub's journal.

func (p Paths) StatePath(id string) string {
	return filepath.Join(p.SessionDir(id), "state.json")
}

func (p Paths) stateLockPath(id string) string {
	return filepath.Join(p.SessionDir(id), "state.lock")
}

func (p Paths) hubJournalDir(dir string) string {
	return filepath.Join(p.Extensions(), "hub-journal", hubDirHash(dir))
}

// HubJournalPath is the change journal of the Hub directory dir.
func (p Paths) HubJournalPath(dir string) string {
	return filepath.Join(p.hubJournalDir(dir), "journal.jsonl")
}

// LockEpicState serialises the writers of session id's state record and the
// publisher of its outbox. It is held across one read, change, and write of
// state.json, and while a journal line is appended; a journal lock is taken
// inside it and never the other way around.
func (s Store) LockEpicState(ctx context.Context, id string) (func(), error) {
	return fsutil.Flock(ctx, s.P.stateLockPath(id))
}

// LockHubJournal serialises the appends to the journal of the Hub directory
// dir. It is a leaf: its holder does file I/O to the journal alone.
func (s Store) LockHubJournal(ctx context.Context, dir string) (func(), error) {
	base := s.P.hubJournalDir(dir)
	if err := os.MkdirAll(base, 0o700); err != nil {
		return nil, err
	}
	return fsutil.Flock(ctx, filepath.Join(base, "journal.lock"))
}

// EpicStateOf reads session id's state record; ok is false when none was
// committed. It takes no lock.
func (s Store) EpicStateOf(id string) (EpicState, bool, error) {
	var st EpicState
	ok, err := readJSON(s.P.StatePath(id), &st)
	if err != nil {
		return st, false, fmt.Errorf("the state of %s: %w", id, err)
	}
	if ok && (st.Schema != EpicStateSchema || st.SessionID != id) {
		return st, false, fmt.Errorf("the state of %s: schema %d of %q", id, st.Schema, st.SessionID)
	}
	return st, ok, nil
}

// EpicStates reads every committed state record under the sessions
// directory, sorted by session id. A record that cannot be read is an error,
// never skipped: a reader of the projection must see every Epic.
func (s Store) EpicStates() ([]EpicState, error) {
	entries, err := os.ReadDir(s.P.SessionsDir())
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("list Epic states: %w", err)
	}
	var out []EpicState
	for _, ent := range entries {
		if !ent.IsDir() || strings.HasPrefix(ent.Name(), ".") {
			continue
		}
		var st EpicState
		ok, err := readJSON(filepath.Join(s.P.SessionsDir(), ent.Name(), "state.json"), &st)
		if err != nil {
			return nil, fmt.Errorf("the state in %s: %w", ent.Name(), err)
		}
		if !ok {
			continue
		}
		if st.Schema != EpicStateSchema || st.SessionID == "" {
			return nil, fmt.Errorf("the state in %s: schema %d of %q", ent.Name(), st.Schema, st.SessionID)
		}
		out = append(out, st)
	}
	slices.SortFunc(out, func(a, b EpicState) int { return strings.Compare(a.SessionID, b.SessionID) })
	return out, nil
}

// stateSync, when set, is called after each durable write the state record and
// the journals make: the commit of a state, the append of a journal line, and
// the commit that advances the applied watermark. A test crashes the store at
// every one of them (TestEpicStateCrashAtEveryBoundary); production leaves it
// nil.
var stateSync func(point string)

func stateSyncPoint(point string) {
	if stateSync != nil {
		stateSync(point)
	}
}

// flushJournal is fsutil.Sync, the journal's flush. A test fails it to prove
// that a publish whose flush fails keeps its change pending, and that a retry
// flushes a frame it finds already written before it acknowledges it.
var flushJournal = fsutil.Sync

// CommitEpicState changes session id's state record under its lock: it reads
// the record (a fresh one for an Epic that has none), lets fn change it,
// bumps StateSeq and UpdatedAt when the record changed, and writes it whole.
// fn returning an error writes nothing and returns that error. An unchanged
// record is not written and keeps its revision.
func (s Store) CommitEpicState(ctx context.Context, id string, at time.Time, fn func(*EpicState) error) (EpicState, error) {
	unlock, err := s.LockEpicState(ctx, id)
	if err != nil {
		return EpicState{}, err
	}
	defer unlock()
	st, ok, err := s.EpicStateOf(id)
	if err != nil {
		return st, err
	}
	if !ok {
		st = EpicState{Schema: EpicStateSchema, SessionID: id}
	}
	before, err := json.Marshal(st)
	if err != nil {
		return st, err
	}
	if err := fn(&st); err != nil {
		return st, err
	}
	after, err := json.Marshal(st)
	if err != nil {
		return st, err
	}
	if ok && string(before) == string(after) {
		return st, nil
	}
	st.Schema = EpicStateSchema
	st.SessionID = id
	st.StateSeq++
	st.UpdatedAt = at.UTC()
	if err := st.checkOutboxable(); err != nil {
		return st, err
	}
	if err := s.putEpicState(st, "commit"); err != nil {
		return st, err
	}
	return st, nil
}

// checkOutboxable refuses a pending change whose journal line would not fit
// JournalMaxLine when it is published: a change that can never be published
// must fail its own commit, never be committed to block every later change of
// the Epic behind it. The line is sized with the widest cursor a journal can
// reach.
func (st *EpicState) checkOutboxable() error {
	for _, e := range st.PendingOutbox {
		if len(e.Targets) == 0 {
			continue
		}
		if _, err := journalLine(journalFor(st.SessionID, e, math.MaxInt64)); err != nil {
			return fmt.Errorf("the change %d of %s cannot be published: %w", e.Seq, st.SessionID, err)
		}
	}
	return nil
}

// putEpicState writes st whole, atomically (fsutil.WriteAtomic: a temp file,
// fsutil.Sync, and a rename). The caller holds LockEpicState.
func (s Store) putEpicState(st EpicState, why string) error {
	if st.Schema != EpicStateSchema || st.SessionID == "" || st.StateSeq < 1 {
		return fmt.Errorf("an Epic state needs its schema, its session, and a revision, not %d %q %d", st.Schema, st.SessionID, st.StateSeq)
	}
	b, err := json.Marshal(st)
	if err != nil {
		return err
	}
	if err := fsutil.WriteAtomic(s.P.StatePath(st.SessionID), append(b, '\n')); err != nil {
		return err
	}
	stateSyncPoint(why + ":" + st.SessionID)
	return nil
}

// PublishEpicState publishes session id's pending outbox entries to the
// journals of their target Hubs, then advances each Hub's applied watermark
// and drops the entries every target has kept. It is idempotent: a change
// already in a journal (its Session and Seq are) is not appended again, and a
// crash before the watermark is written is made good by the next publish. An
// entry with no target (an Epic of no Hub) is only dropped. It returns the
// number of journal lines appended.
func (s Store) PublishEpicState(ctx context.Context, id string) (int, error) {
	unlock, err := s.LockEpicState(ctx, id)
	if err != nil {
		return 0, err
	}
	defer unlock()
	st, ok, err := s.EpicStateOf(id)
	if err != nil || !ok || len(st.PendingOutbox) == 0 {
		return 0, err
	}
	added := 0
	for i := range st.PendingOutbox {
		e := &st.PendingOutbox[i]
		for _, hub := range e.Targets {
			if st.Applied[hub] >= e.Seq {
				continue
			}
			n, err := s.appendJournal(ctx, hub, id, *e)
			if err != nil {
				return added, err
			}
			added += n
			if st.Applied == nil {
				st.Applied = map[string]int64{}
			}
			st.Applied[hub] = e.Seq
		}
	}
	pending := st.PendingOutbox[:0:0]
	for _, e := range st.PendingOutbox {
		if slices.ContainsFunc(e.Targets, func(hub string) bool { return st.Applied[hub] < e.Seq }) {
			pending = append(pending, e)
		}
	}
	st.PendingOutbox = pending
	if err := s.putEpicState(st, "applied"); err != nil {
		return added, err
	}
	return added, nil
}

// JournalEntry is one change of one of a Hub's Epics, as the Hub's journal
// keeps it: its cursor (Seq, numbered from 1 in the journal), when it was
// published, the Epic (Session), the state revision it came from (Rev), the
// outbox Seq it is (OutSeq, what a repeat of the same change is told apart
// by), and the change itself.
type JournalEntry struct {
	Schema    int          `json:"schema"`
	Seq       int64        `json:"seq"`
	At        time.Time    `json:"at"`
	Session   string       `json:"session"`
	Rev       int64        `json:"rev"`
	OutSeq    int64        `json:"out_seq"`
	Kind      string       `json:"kind"`
	Event     string       `json:"event,omitempty"`
	Opened    []string     `json:"opened,omitempty"`
	Resolved  []Resolution `json:"resolved,omitempty"`
	Escalated []string     `json:"escalated,omitempty"`
	Updated   []string     `json:"updated,omitempty"`
	ToSeat    core.Seat    `json:"to_seat,omitempty"`
	FromSeat  core.Seat    `json:"from_seat,omitempty"`
	HubSeq    int64        `json:"hub_seq,omitempty"`
	NoteKey   string       `json:"note_key,omitempty"`
	// Extras are the members of the pending change this corex has no field
	// for, kept under a name of their own (journalFor): a member a later corex
	// added to a change never stands where the journal's own fields are.
	Extras jsontext.Value `json:"extras,omitempty"`
	// Unknown is what a later corex wrote here (unknown.go).
	Unknown jsontext.Value `json:",embed"`
}

// journalFor is the journal entry the pending change e of session publishes at
// cursor seq: the one conversion both the commit preflight (checkOutboxable)
// and the append use, so what is sized at commit is what is written.
func journalFor(session string, e OutboxEntry, seq int64) JournalEntry {
	return JournalEntry{Schema: EpicStateSchema, Seq: seq, At: e.At.UTC(), Session: session, Rev: e.Rev, OutSeq: e.Seq,
		Kind: e.Kind, Event: e.Event, Opened: e.Opened, Resolved: e.Resolved, Escalated: e.Escalated, Updated: e.Updated,
		ToSeat: e.ToSeat, FromSeat: e.FromSeat, HubSeq: e.HubSeq, NoteKey: e.NoteKey, Extras: slices.Clip(e.Unknown)}
}

// journalLine is e as a journal keeps it: "<length> <crc32> <json>\n".
func journalLine(e JournalEntry) ([]byte, error) {
	b, err := json.Marshal(e)
	if err != nil {
		return nil, err
	}
	line := fmt.Appendf(nil, "%d %08x ", len(b), crc32.ChecksumIEEE(b))
	line = append(line, b...)
	line = append(line, '\n')
	if len(line) > JournalMaxLine {
		return nil, fmt.Errorf("a journal line is at most %d bytes, and this one is %d", JournalMaxLine, len(line))
	}
	return line, nil
}

// parseJournal reads the whole lines of a journal: the entries, the length of
// the prefix they came from, and an error for a line that cannot be trusted.
//
// A trailing line with no newline is torn — a writer died writing it — and is
// not an error: the entries before it stand, whole is where they end, and the
// next append cuts the tail off. A line that ends in a newline is whole, so a
// line that does not check out (malformed header, a length or checksum that
// disagrees, a schema this corex does not know) is an error: a journal of
// another version or one corrupted in the middle is reported, never truncated
// and never read past.
func parseJournal(b []byte) (entries []JournalEntry, whole int, err error) {
	var prev int64
	for len(b) > 0 {
		nl := bytes.IndexByte(b, '\n')
		if nl < 0 {
			return entries, whole, nil
		}
		e, err := parseJournalLine(b[:nl])
		if err != nil {
			return entries, whole, fmt.Errorf("the journal line at offset %d: %w", whole, err)
		}
		if e.Seq <= prev {
			return entries, whole, fmt.Errorf("the journal line at offset %d has cursor %d after %d", whole, e.Seq, prev)
		}
		prev = e.Seq
		entries = append(entries, e)
		whole += nl + 1
		b = b[nl+1:]
	}
	return entries, whole, nil
}

// parseJournalLine reads one whole journal line, without its newline:
// "<length> <crc32 hex> <json>". The declared length is bounded before it is
// used for anything.
func parseJournalLine(line []byte) (JournalEntry, error) {
	var e JournalEntry
	if len(line)+1 > JournalMaxLine {
		return e, fmt.Errorf("it is %d bytes, past the %d a journal line may be", len(line)+1, JournalMaxLine)
	}
	i := bytes.IndexByte(line, ' ')
	if i <= 0 {
		return e, errors.New("no length")
	}
	n, err := strconv.Atoi(string(line[:i]))
	if err != nil || n <= 0 || n > JournalMaxLine {
		return e, fmt.Errorf("its length is %q", line[:i])
	}
	rest := line[i+1:]
	if len(rest) < 9 || rest[8] != ' ' {
		return e, errors.New("no checksum")
	}
	sum, err := strconv.ParseUint(string(rest[:8]), 16, 32)
	if err != nil {
		return e, fmt.Errorf("its checksum is %q", rest[:8])
	}
	payload := rest[9:]
	if len(payload) != n {
		return e, fmt.Errorf("it declares %d bytes and has %d", n, len(payload))
	}
	if crc32.ChecksumIEEE(payload) != uint32(sum) {
		return e, errors.New("its checksum does not match")
	}
	if err := json.Unmarshal(payload, &e); err != nil {
		return e, fmt.Errorf("its payload: %w", err)
	}
	if e.Schema != EpicStateSchema {
		return e, fmt.Errorf("schema %d, not %d", e.Schema, EpicStateSchema)
	}
	if e.Seq < 1 || e.Session == "" && e.Kind != JournalSeat {
		return e, errors.New("it has no cursor or no session")
	}
	return e, nil
}

// appendJournal appends e to the journal of the Hub directory hub unless the
// journal already has an entry of the same Epic at this outbox Seq or past it.
// It returns how many lines it appended (0 or 1). Either way the journal is
// flushed before it returns: a reader that is told the change is kept can
// trust the disk to hold it. A journal it cannot read is its error, and
// nothing is written or cut.
func (s Store) appendJournal(ctx context.Context, hub, session string, e OutboxEntry) (int, error) {
	unlock, err := s.LockHubJournal(ctx, hub)
	if err != nil {
		return 0, err
	}
	defer unlock()
	path := s.P.HubJournalPath(hub)
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return 0, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return 0, err
	}
	buf := make([]byte, st.Size())
	if _, err := f.ReadAt(buf, 0); err != nil && st.Size() > 0 {
		return 0, err
	}
	entries, whole, err := parseJournal(buf)
	if err != nil {
		return 0, fmt.Errorf("the journal of %s: %w", hub, err)
	}
	if int64(whole) < st.Size() {
		// A torn tail: the line a dead writer did not finish. Cut it off, so
		// what is appended follows the last whole line.
		if err := f.Truncate(int64(whole)); err != nil {
			return 0, err
		}
	}
	var seq int64
	for _, x := range entries {
		if x.Seq > seq {
			seq = x.Seq
		}
		if x.Session == session && x.OutSeq >= e.Seq {
			// Already kept, by a publish that died before its watermark was
			// written. Flush before the caller acknowledges it.
			if err := flushJournal(f); err != nil {
				return 0, err
			}
			return 0, nil
		}
		if e.NoteKey != "" && x.NoteKey == e.NoteKey {
			// The same note, published again by a retry that committed a new
			// outbox entry for it: the journal keeps it once.
			if err := flushJournal(f); err != nil {
				return 0, err
			}
			return 0, nil
		}
	}
	if seq == math.MaxInt64 {
		return 0, fmt.Errorf("the journal of %s has reached its last cursor", hub)
	}
	j := journalFor(session, e, seq+1)
	line, err := journalLine(j)
	if err != nil {
		return 0, err
	}
	if _, err := f.WriteAt(line, int64(whole)); err != nil {
		return 0, err
	}
	stateSyncPoint(fmt.Sprintf("journal-written:%s:%d", hub, j.Seq))
	if err := flushJournal(f); err != nil {
		return 0, err
	}
	stateSyncPoint(fmt.Sprintf("journal:%s:%d", hub, j.Seq))
	return 1, nil
}

// AppendSeatEvent appends e, a seat event (Kind JournalSeat), to the journal
// of the Hub directory hub: one line a channel seat reads with `corex hub
// watch`. It is no Epic's state change, so it takes no Epic's outbox: its
// cursor numbers the journal, and its OutSeq is that cursor. It returns the
// cursor.
func (s Store) AppendSeatEvent(ctx context.Context, hub string, e JournalEntry) (int64, error) {
	if e.Kind != JournalSeat || e.Event == "" || e.ToSeat == "" {
		return 0, errors.New("a seat event needs its kind, its event, and the seat it is for")
	}
	unlock, err := s.LockHubJournal(ctx, hub)
	if err != nil {
		return 0, err
	}
	defer unlock()
	path := s.P.HubJournalPath(hub)
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return 0, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return 0, err
	}
	buf := make([]byte, st.Size())
	if _, err := f.ReadAt(buf, 0); err != nil && st.Size() > 0 {
		return 0, err
	}
	entries, whole, err := parseJournal(buf)
	if err != nil {
		return 0, fmt.Errorf("the journal of %s: %w", hub, err)
	}
	if int64(whole) < st.Size() {
		if err := f.Truncate(int64(whole)); err != nil {
			return 0, err
		}
	}
	var seq int64
	for _, x := range entries {
		if x.Seq > seq {
			seq = x.Seq
		}
		if e.NoteKey != "" && x.NoteKey == e.NoteKey {
			// The same note again: the journal keeps one line per key, and
			// the retry is told where the line it wrote is. A readable frame
			// is no durable receipt yet: the line is flushed before the
			// caller is told it is kept, as the append does.
			if err := flushJournal(f); err != nil {
				return 0, err
			}
			return x.Seq, nil
		}
	}
	if seq == math.MaxInt64 {
		return 0, fmt.Errorf("the journal of %s has reached its last cursor", hub)
	}
	e.Schema, e.Seq, e.OutSeq = EpicStateSchema, seq+1, seq+1
	line, err := journalLine(e)
	if err != nil {
		return 0, err
	}
	if _, err := f.WriteAt(line, int64(whole)); err != nil {
		return 0, err
	}
	stateSyncPoint(fmt.Sprintf("journal-written:%s:%d", hub, e.Seq))
	if err := flushJournal(f); err != nil {
		return 0, err
	}
	stateSyncPoint(fmt.Sprintf("journal:%s:%d", hub, e.Seq))
	return e.Seq, nil
}

// JournalSince reads the changes of the journal of the Hub directory dir after
// the cursor since: at most limit of them (0 for all), the cursor of the last
// entry in the whole journal, and whether since is a cursor the journal cannot
// honour (gap). They must be the very next changes after since, with no hole
// between: a journal that starts after since, has a hole in the range that is
// read, or ends before since, is a gap. A reader that gets one must take the
// snapshot and start again from its cursor, never guess the changes it
// missed. A journal that cannot be trusted to the end is an error. Nothing is
// written.
func (s Store) JournalSince(dir string, since int64, limit int) (entries []JournalEntry, last int64, gap bool, err error) {
	b, err := os.ReadFile(s.P.HubJournalPath(dir))
	if errors.Is(err, fs.ErrNotExist) {
		b, err = nil, nil
	}
	if err != nil {
		return nil, 0, false, err
	}
	all, _, err := parseJournal(b)
	if err != nil {
		return nil, 0, false, fmt.Errorf("the journal of %s: %w", dir, err)
	}
	for _, x := range all {
		if x.Seq > last {
			last = x.Seq
		}
	}
	if since < 0 || since > last {
		return nil, last, true, nil
	}
	cursor := since
	for _, x := range all {
		if x.Seq <= cursor {
			continue
		}
		if limit > 0 && len(entries) == limit {
			break
		}
		if uint64(x.Seq)-uint64(cursor) != 1 {
			return nil, last, true, nil
		}
		entries = append(entries, x)
		cursor = x.Seq
	}
	return entries, last, false, nil
}

// Journal reads every entry the journal of the Hub directory dir holds, from
// its first cursor whatever that is. (A reader that resumes from a cursor is
// JournalSince, which names a gap when the journal does not hold the very
// next changes after it.)
func (s Store) Journal(dir string) ([]JournalEntry, error) {
	b, err := os.ReadFile(s.P.HubJournalPath(dir))
	if errors.Is(err, fs.ErrNotExist) {
		b, err = nil, nil
	}
	if err != nil {
		return nil, err
	}
	e, _, err := parseJournal(b)
	if err != nil {
		return nil, fmt.Errorf("the journal of %s: %w", dir, err)
	}
	return e, nil
}
