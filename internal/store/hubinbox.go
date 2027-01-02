package store

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"time"

	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/fsutil"
)

// A Hub's inbox is what its Epics told its Operator, kept whatever personal
// agent was live: an append-only JSON Lines file per Hub, keyed by the Hub's
// canonical directory alone (a Hub's key also names its Rex server, which a
// reader outside Rex does not know and which a restarted server changes),
// so reading it needs no Rex at all. Entries are written whole, one line
// each, under the inbox's own lock, which is a leaf: its holder takes no
// other lock and does no Rex or amq I/O. Readers take no lock and stop at a
// trailing line with no newline, which a writer is still writing or died
// writing; the next writer cuts such a line off before it appends.

// HubInboxSchema is the version of an inbox entry.
const HubInboxSchema = 1

// HubInboxMaxLine bounds an entry's line, newline included: an entry
// longer is refused before it is written, and every line written is one a
// reader can read. A body of cli.BodyMax JSON-escaped at its worst (six
// bytes a character) fits.
const HubInboxMaxLine = 2 << 20

// Kinds of inbox entry.
const (
	InboxHandBack  = "handback"  // a lead handed back (its seq and digest)
	InboxOperator  = "operator"  // the Operator's message to an Epic's lead
	InboxAttention = "attention" // a wait on the user, or the lead's departure
	InboxAmendment = "amendment" // an amendment proposed, approved, dropped, or void
	InboxNotice    = "notice"    // an event of a program of the user's (hub notify), of no Epic
	InboxMessage   = "message"   // a message to a project (project send), or the answer to one, of no Epic
)

// Forms of a reply to a task (HubInboxEntry.Reply), which decide who is rung
// for it (hubbell.go): a word on the way says that the task is taken up, a question
// asks for an answer, and a task that cannot be done is over.
const (
	ReplyProgress = "progress"
	ReplyQuestion = "question"
	ReplyCannot   = "cannot"
)

// DeliveryState is what became of an inbox entry kept before its amq
// delivery (Delivery != ""). Derived from its delivery record (or recovered
// from the sender's sent mail by the app); never stored in inbox.jsonl.
type DeliveryState string

const (
	DeliveryNone      DeliveryState = ""          // no deferred delivery
	DeliveryPending   DeliveryState = "pending"   // kept before delivery; no AMQ attempt recorded
	DeliveryAttempted DeliveryState = "attempted" // AMQ send started; outcome unresolved until reconciled
	DeliveryUncertain DeliveryState = "uncertain" // delivery sidecar could not be read or was structurally invalid
	DeliveryHubOnly   DeliveryState = "hub_only"  // settled without amq delivery (no live personal agent)
	DeliveryDelivered DeliveryState = "delivered" // settled with amq delivery (MsgID set)
)

// HubInboxEntry is one entry of a Hub's inbox. Seq numbers the Hub's
// entries from 1; DedupeKey names the event, so writing it again (a retry
// after a failure part way) appends nothing.
type HubInboxEntry struct {
	Schema int       `json:"schema"`
	Seq    int64     `json:"seq"`
	At     time.Time `json:"at"`
	// Epic is the session of the Epic the entry is of; "" for a notice and a
	// message.
	Epic string `json:"epic"`
	// Project is the project a message is for, and To the personal agent of no project
	// that an answer is for; both "" for an answer to the user. FromProject is
	// the project its sender (By) held. Asked is the user's own words, as the
	// sender relayed them.
	Project string      `json:"desk,omitempty"`
	To      core.Handle `json:"to,omitempty"`
	// FromSeat is the seat that sent the entry, and ToSeat the seat it is
	// for when that is not a pane's agent: channel:<id> for a registered
	// endpoint, which has no handle. Empty for a record an earlier version
	// wrote, and for the user's own shell.
	FromSeat    core.Seat `json:"from_seat,omitempty"`
	ToSeat      core.Seat `json:"to_seat,omitempty"`
	FromProject string    `json:"from_desk,omitempty"`
	Asked       string    `json:"asked,omitempty"`
	// Informs is a message that only informs the project: it asks for no answer,
	// opens no Coordinator, starts no clock and is not listed as unanswered.
	// An older corex wrote it as no_open.
	Informs bool `json:"no_open,omitempty"`
	// OnTheWay is a word on the message InReplyTo names that does not settle it:
	// its answer is still to come.
	OnTheWay bool `json:"on_the_way,omitempty"`
	// Reply is what an answer to a task asks of its sender (ReplyProgress,
	// ReplyQuestion, or ReplyCannot); "" for the settled answer itself, and
	// for every entry that is no reply.
	Reply string `json:"reply,omitempty"`
	// HubKey names the Hub, its Rex server included; one of no Epic names no
	// server, since whoever made it may run where none is known.
	HubKey core.HubKey `json:"hub_key,omitempty"`
	Kind   string      `json:"kind"`
	// MsgID is the amq message the entry is, when it is one; Thread its
	// thread. For an entry kept before its delivery, they are read from
	// its delivery record (Delivery, PutHubInboxDelivery).
	MsgID   string `json:"msg_id,omitempty"`
	Thread  string `json:"thread,omitempty"`
	Subject string `json:"subject,omitempty"`
	// HandBackSeq is the Epic's latest hand-back when the entry was
	// written (for a handback entry, the one it records), 0 for none.
	HandBackSeq int `json:"hand_back_seq,omitempty"`
	// Digest is a handback entry's report digest.
	Digest string `json:"digest,omitempty"`
	Body   string `json:"body,omitempty"`
	// Choices are the answers a lead's question offers, which Body numbers
	// from 1; none for a question with no choices and every other entry.
	Choices []string `json:"choices,omitempty"`
	// InReplyTo is the Seq of the entry this one answers, 0 for none.
	InReplyTo int64 `json:"in_reply_to,omitempty"`
	// AmendID and AmendState are an amendment entry's am-N and the state it
	// records (AmendProposed, AmendApproved, AmendDropped, or AmendVoid).
	// GrantRevision is the revision an approval
	// made, or on a handback entry the revision it declared (GrantSHA256
	// its digest); 0 and "" for an undeclared hand-back.
	AmendID       string      `json:"amend_id,omitempty"`
	AmendState    string      `json:"amend_state,omitempty"`
	GrantRevision int         `json:"grant_revision,omitempty"`
	GrantSHA256   string      `json:"grant_sha256,omitempty"`
	By            core.Handle `json:"by"`
	DedupeKey     string      `json:"dedupe_key"`
	// Delivery is the immutable durable correlation token of an entry kept
	// before its amq delivery; "" for none. Separate from DeliveryState and
	// never cleared on read.
	Delivery string `json:"delivery,omitempty"`
	// StoreID is the inbox store whose numbering this entry's Seq belongs
	// to, as the read (or the append) that produced the entry saw it
	// (hubInboxMeta.StoreID). It is never written to inbox.jsonl: a reader
	// of another generation of the log never sees this entry at all.
	StoreID string `json:"-"`
	// Answer, on an operator reply that answered a lead's question or flag
	// (an intervention of an occurrence), is what it answered: the
	// occurrence, the entry's source as selected, and the fence it came with.
	// It is the receipt's half of the request identity the reply's operation
	// is bound to (InterventionAnswer.Request), so a replay is compared whole
	// and an operation is never served to another request. nil for every
	// other entry.
	Answer *HubInboxAnswer `json:"answer,omitempty"`
	// DeliveryState, DeliveryRoutedTo, and DeliveryReroutedFrom hold the
	// resolved delivery outcome in memory (never written to inbox.jsonl).
	DeliveryState        DeliveryState `json:"-"`
	DeliveryRoutedTo     core.Handle   `json:"-"`
	DeliveryReroutedFrom core.Handle   `json:"-"`
}

// HubInboxAnswer is what an operator reply to a lead's question or flag
// answered: the occurrence (its intervention id), the Hub inbox entry it
// answered as selected (the store that numbered it, and its seq), and the
// fence it came with (Fenced, with the Epic's stop it expected, nil when it
// named none).
type HubInboxAnswer struct {
	Intervention string `json:"intervention"`
	StoreID      string `json:"store_id"`
	Seq          int64  `json:"seq"`
	Fenced       bool   `json:"fenced,omitempty"`
	Stopped      *bool  `json:"expected_stopped,omitempty"`
}

// hubInboxDir is where the inbox of the Hub directory dir is kept.
func (p Paths) hubInboxDir(dir string) string {
	return filepath.Join(p.Extensions(), "hub-inbox", hubDirHash(dir))
}

// hubDirHash names the Hub directory dir in a path.
func hubDirHash(dir string) string {
	sum := sha256.Sum256([]byte(dir))
	return hex.EncodeToString(sum[:12])
}

// HubDirHash returns the stable directory hash used to scope Hub-local keys.
func HubDirHash(dir string) string { return hubDirHash(dir) }

// HubInboxPath is the inbox file of the Hub directory dir (canonical).
func (p Paths) HubInboxPath(dir string) string {
	return filepath.Join(p.hubInboxDir(dir), "inbox.jsonl")
}

// AppendHubInbox appends e to the inbox of the Hub directory dir unless an
// entry with its DedupeKey is there already, which it returns with added
// false. A new entry gets the next Seq, the schema, and its time (e.At,
// else now). The inbox lock is held for the file I/O alone.
func (s Store) AppendHubInbox(ctx context.Context, dir string, e HubInboxEntry, now time.Time) (HubInboxEntry, bool, error) {
	if dir == "" || e.DedupeKey == "" || (e.Epic == "") != (e.Kind == InboxNotice || e.Kind == InboxMessage) || e.Kind == "" {
		return e, false, errors.New("a Hub inbox entry needs its Hub, kind, dedupe key, and, but for a notice or a message, its Epic")
	}
	base := s.P.hubInboxDir(dir)
	if err := os.MkdirAll(base, 0o700); err != nil {
		return e, false, err
	}
	unlock, err := fsutil.Flock(ctx, filepath.Join(base, "inbox.lock"))
	if err != nil {
		return e, false, err
	}
	defer unlock()
	path := filepath.Join(base, "inbox.jsonl")
	// The store whose numbering the entry's seq will be: settled here, under
	// the lock that numbers the log, so the id this entry carries is its own.
	meta, err := settleHubInboxID(base, dir)
	if err != nil {
		return e, false, fmt.Errorf("name the store of %s: %w", path, err)
	}
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return e, false, err
	}
	defer f.Close()
	whole, err := cutTornHubInboxLine(f)
	if err != nil {
		return e, false, fmt.Errorf("cut the torn last line of %s: %w", path, err)
	}
	ix, old, found, err := openHubInboxIndexer(base, f, whole, e.DedupeKey)
	if errors.Is(err, errHubInboxIndexStale) {
		// Damage the check of the last ref did not catch: index the log anew.
		if err = removeHubInboxIndex(base); err == nil {
			ix, old, found, err = openHubInboxIndexer(base, f, whole, e.DedupeKey)
		}
	}
	var logErr hubInboxLogError
	if errors.As(err, &logErr) {
		return e, false, logErr.err
	}
	if err != nil {
		// The index is derived: one that cannot be read or written leaves
		// the log, read whole, to decide, as before there was an index.
		ix, old, found, err = unindexedHubInbox(base, f, whole, e.DedupeKey)
		if errors.As(err, &logErr) {
			return e, false, logErr.err
		}
		if err != nil {
			return e, false, err
		}
	}
	defer ix.close()
	if found {
		old.StoreID = meta.StoreID
		return old, false, nil
	}
	last := ix.last
	e.Schema, e.Seq = HubInboxSchema, last+1
	if e.At.IsZero() {
		e.At = now.UTC()
	}
	line, err := hubInboxEntryLine(e)
	if err != nil {
		return e, false, err
	}
	if _, err := f.WriteAt(append(line, '\n'), whole); err != nil {
		return e, false, err
	}
	if err := fsutil.Sync(f); err != nil {
		return e, false, err
	}
	ix.add(e, whole, len(line)+1)
	if whole == 0 {
		// Ties the id to the line just written. Best effort: the line is the
		// record, and the next read ties the same id to it.
		if m, err := settleHubInboxID(base, dir); err == nil {
			meta = m
		}
	}
	e.StoreID = meta.StoreID
	if e.Delivery != "" {
		if e.MsgID != "" {
			e.DeliveryState = DeliveryDelivered
		} else {
			e.DeliveryState = DeliveryPending
		}
	}
	return e, true, nil
}

// hubInboxEntryLine is the line AppendHubInbox would write for e (without its
// newline), refused for what e itself says: the fields an entry needs, and a
// line no longer than HubInboxMaxLine.
func hubInboxEntryLine(e HubInboxEntry) ([]byte, error) {
	if e.DedupeKey == "" || (e.Epic == "") != (e.Kind == InboxNotice || e.Kind == InboxMessage) || e.Kind == "" {
		return nil, errors.New("a Hub inbox entry needs its Hub, kind, dedupe key, and, but for a notice or a message, its Epic")
	}
	line, err := json.Marshal(e)
	if err != nil {
		return nil, err
	}
	if len(line)+1 > HubInboxMaxLine {
		return nil, fmt.Errorf("a Hub inbox entry is at most %d bytes, and this one is %d", HubInboxMaxLine, len(line)+1)
	}
	return line, nil
}

// CheckHubInboxEntry reports whether AppendHubInbox would refuse e for what e
// itself says — its fields, or the line it makes being longer than a line may
// be — before anything is claimed or kept for it. The seq and the time are
// counted at their widest, so an entry it passes is one the append takes
// whatever numbers it.
func CheckHubInboxEntry(e HubInboxEntry) error {
	e.Schema, e.Seq = HubInboxSchema, math.MaxInt64
	if e.At.IsZero() {
		e.At = time.Date(9999, 12, 31, 23, 59, 59, 999999999, time.UTC)
	}
	_, err := hubInboxEntryLine(e)
	return err
}

// cutTornHubInboxLine cuts off a last line of the log f with no newline, one
// a writer died writing, and returns the length of its whole lines.
func cutTornHubInboxLine(f *os.File) (int64, error) {
	st, err := f.Stat()
	if err != nil {
		return 0, err
	}
	whole, err := wholeHubInboxLength(f)
	if err != nil || whole == st.Size() {
		return whole, err
	}
	return whole, f.Truncate(whole)
}

// LockHubInboxOp serialises lookup, inbox append, amq delivery, and delivery
// recording for one Operator op-id request (scoped by Hub dir, Epic session,
// and opID). It is taken outside inbox.lock (which stays a leaf lock for
// inbox.jsonl file I/O alone) and outside any lifecycle lock.
func (s Store) LockHubInboxOp(ctx context.Context, dir, epic, opID string) (func(), error) {
	if dir == "" || epic == "" || opID == "" {
		return nil, errors.New("a Hub inbox op lock needs Hub, Epic, and op id")
	}
	base := filepath.Join(s.P.hubInboxDir(dir), "ops")
	if err := os.MkdirAll(base, 0o700); err != nil {
		return nil, err
	}
	sum := sha256.Sum256([]byte(strconv.Itoa(len(epic)) + ":" + epic + ":" + opID))
	return fsutil.Flock(ctx, filepath.Join(base, hex.EncodeToString(sum[:16])+".lock"))
}

// HubInboxQuery selects entries of a Hub's inbox: those after Since, of
// Epic and of Kind when given, at most Limit (0 for no limit).
type HubInboxQuery struct {
	Since int64
	Epic  string
	Kind  string
	Limit int
	// Newest selects the last Limit entries, not the first.
	Newest bool
}

// QueryHubInbox reads the entries of the inbox of the Hub directory dir
// that q selects, taking no lock: in Seq order, none for a Hub that has
// none, truncated when more than q.Limit match. A trailing line with no
// newline is not read. Through the index it parses only the lines q may
// select and reads the delivery record only of an entry it returns.
func (s Store) QueryHubInbox(dir string, q HubInboxQuery) ([]HubInboxEntry, bool, error) {
	out, truncated, _, err := s.queryHubInbox(dir, q)
	return out, truncated, err
}

// queryHubInbox is QueryHubInbox, returning the log it read too.
func (s Store) queryHubInbox(dir string, q HubInboxQuery) ([]HubInboxEntry, bool, fsutil.FileInstance, error) {
	epic, kind := hubInboxHash(q.Epic), hubInboxKindCode(q.Kind)
	keep := func(r hubInboxRef) bool {
		return (q.Epic == "" || r.Epic == epic) && (q.Kind == "" || r.Kind == kind || r.Kind == 0)
	}
	var out []HubInboxEntry
	truncated := false
	read := readHubInbox
	if s.ro {
		read = readHubInboxReadOnly
	}
	log, err := read(s.P.hubInboxDir(dir), q.Since, keep, func() func(HubInboxEntry) bool {
		out, truncated = nil, false
		return func(x HubInboxEntry) bool { return takeHubInboxEntry(q, x, &out, &truncated) }
	})
	if err != nil {
		return nil, false, log, err
	}
	for i := range out {
		s.resolveHubInboxDelivery(dir, &out[i])
	}
	return out, truncated, log, nil
}

// takeHubInboxEntry adds x to out if q selects it, reporting whether to
// read on; truncated is set when q.Limit leaves some out.
func takeHubInboxEntry(q HubInboxQuery, x HubInboxEntry, out *[]HubInboxEntry, truncated *bool) bool {
	if q.Epic != "" && x.Epic != q.Epic || q.Kind != "" && x.Kind != q.Kind {
		return true
	}
	if q.Limit > 0 && len(*out) == q.Limit {
		*truncated = true
		if !q.Newest {
			return false
		}
		*out = (*out)[1:]
	}
	*out = append(*out, x)
	return true
}

// HubInbox reads every entry of the inbox of the Hub directory dir
// (QueryHubInbox with no selection).
func (s Store) HubInbox(dir string) ([]HubInboxEntry, error) {
	out, _, err := s.QueryHubInbox(dir, HubInboxQuery{})
	return out, err
}

// HubInboxByKey reads the entry of the inbox of the Hub directory dir kept
// under dedupe key key, taking no lock; ok is false for none.
func (s Store) HubInboxByKey(dir, key string) (HubInboxEntry, bool, error) {
	read := readHubInbox
	if s.ro {
		// The log alone: neither the index nor its repair is the read's to
		// write.
		read = readHubInboxReadOnly
	} else if x, found, usable, err := readHubInboxKey(s.P.hubInboxDir(dir), key); err != nil {
		return HubInboxEntry{}, false, err
	} else if usable {
		if !found {
			return HubInboxEntry{}, false, nil
		}
		s.resolveHubInboxDelivery(dir, &x)
		return x, true, nil
	}
	h := hubInboxHash(key)
	var x HubInboxEntry
	found := false
	_, err := read(s.P.hubInboxDir(dir), 0, func(r hubInboxRef) bool { return r.Dedupe == h }, func() func(HubInboxEntry) bool {
		found = false
		return func(y HubInboxEntry) bool {
			x, found = y, y.DedupeKey == key
			return !found
		}
	})
	if err != nil || !found {
		return HubInboxEntry{}, false, err
	}
	s.resolveHubInboxDelivery(dir, &x)
	return x, true, nil
}

// HubInboxBySeq reads the entry of the inbox of the Hub directory dir
// numbered seq, taking no lock; ok is false for none.
func (s Store) HubInboxBySeq(dir string, seq int64) (HubInboxEntry, bool, error) {
	read := readHubInbox
	if s.ro {
		read = readHubInboxReadOnly
	}
	return s.hubInboxBySeq(dir, seq, read)
}

// hubInboxBySeqRead is HubInboxBySeq over a read that writes nothing: the log
// alone is read, and the derived index is neither consulted, built, nor
// repaired. A preview reads with it.
func (s Store) hubInboxBySeqRead(dir string, seq int64) (HubInboxEntry, bool, error) {
	return s.hubInboxBySeq(dir, seq, readHubInboxReadOnly)
}

func (s Store) hubInboxBySeq(dir string, seq int64, read func(string, int64, func(hubInboxRef) bool, func() func(HubInboxEntry) bool) (fsutil.FileInstance, error)) (HubInboxEntry, bool, error) {
	var x HubInboxEntry
	found := false
	_, err := read(s.P.hubInboxDir(dir), seq-1, func(r hubInboxRef) bool { return r.Seq == seq }, func() func(HubInboxEntry) bool {
		found = false
		return func(y HubInboxEntry) bool {
			x, found = y, y.Seq == seq
			return !found
		}
	})
	if err != nil || !found {
		return HubInboxEntry{}, false, err
	}
	s.resolveHubInboxDelivery(dir, &x)
	return x, true, nil
}

// resolveHubInboxDelivery sets what became of x's deferred delivery from
// its delivery record. An unreadable or structurally invalid record stays
// DeliveryUncertain (never downgraded to clean DeliveryPending) while
// keeping its durable Delivery token intact so callers can reconcile from
// mailboxes or fail closed instead of auto-resending.
func (s Store) resolveHubInboxDelivery(dir string, x *HubInboxEntry) {
	if x.Delivery == "" {
		return
	}
	if x.MsgID != "" {
		x.DeliveryState = DeliveryDelivered
		return
	}
	d, ok, err := s.HubInboxDelivery(dir, x.Delivery)
	switch {
	case err != nil:
		x.DeliveryState = DeliveryUncertain
	case !ok:
		x.DeliveryState = DeliveryPending
	case d.State == DeliveryDelivered:
		x.DeliveryState = DeliveryDelivered
		x.MsgID = d.MsgID
		if x.Thread == "" {
			x.Thread = d.Thread
		}
		x.DeliveryRoutedTo = d.RoutedTo
		x.DeliveryReroutedFrom = d.ReroutedFrom
	case d.State == DeliveryHubOnly:
		x.DeliveryState = DeliveryHubOnly
		x.DeliveryRoutedTo = d.RoutedTo
		x.DeliveryReroutedFrom = d.ReroutedFrom
	case d.State == DeliveryAttempted:
		x.DeliveryState = DeliveryAttempted
		x.DeliveryRoutedTo = d.RoutedTo
		x.DeliveryReroutedFrom = d.ReroutedFrom
	}
}

// HubInboxDelivery is the delivery record of an entry kept before delivery:
// DeliveryAttempted (in-flight / unresolved AMQ attempt naming AttemptedTo),
// DeliveryDelivered (with MsgID, To, Subject, and public Receipt JSON), or
// DeliveryHubOnly (settled without AMQ because no live personal agent took it).
type HubInboxDelivery struct {
	State        DeliveryState   `json:"state"`
	MsgID        string          `json:"msg_id,omitempty"`
	Thread       string          `json:"thread,omitempty"`
	To           []string        `json:"to,omitempty"`
	Subject      string          `json:"subject,omitempty"`
	RoutedTo     core.Handle     `json:"routed_to,omitempty"`
	ReroutedFrom core.Handle     `json:"rerouted_from,omitempty"`
	AttemptedTo  []core.Handle   `json:"attempted_to,omitempty"`
	Receipt      json.RawMessage `json:"receipt,omitempty"`
}

func (s Store) hubInboxDeliveryPath(dir, delivery string) string {
	return filepath.Join(s.P.hubInboxDir(dir), "delivered", fileKey(delivery)+".json")
}

// normalizeHubInboxDelivery maps legacy empty-state sidecars and rejects
// structurally inconsistent records so callers fail closed instead of treating
// a damaged sidecar as absent.
func normalizeHubInboxDelivery(d HubInboxDelivery) (HubInboxDelivery, error) {
	if d.State == "" {
		// Legacy sidecar written before explicit state.
		if d.MsgID != "" {
			d.State = DeliveryDelivered
		} else {
			d.State = DeliveryHubOnly
		}
	}
	switch d.State {
	case DeliveryDelivered:
		if d.MsgID == "" {
			return HubInboxDelivery{}, errors.New("delivered record missing amq message id")
		}
	case DeliveryHubOnly:
		if d.MsgID != "" {
			return HubInboxDelivery{}, errors.New("hub_only record carries an amq message id")
		}
	case DeliveryAttempted:
		if d.MsgID != "" || len(d.AttemptedTo) == 0 {
			return HubInboxDelivery{}, errors.New("attempted record needs attempted recipients and no message id")
		}
	default:
		return HubInboxDelivery{}, fmt.Errorf("unknown delivery state %q", d.State)
	}
	return d, nil
}

// HubInboxDelivery reads and validates the delivery record for delivery in the
// Hub dir. A genuinely absent file returns (zero, false, nil); unreadable,
// corrupt, or structurally inconsistent files return (zero, false, err).
func (s Store) HubInboxDelivery(dir, delivery string) (HubInboxDelivery, bool, error) {
	if delivery == "" {
		return HubInboxDelivery{}, false, nil
	}
	path := s.hubInboxDeliveryPath(dir, delivery)
	var d HubInboxDelivery
	ok, err := readJSON(path, &d)
	if err != nil || !ok {
		return HubInboxDelivery{}, false, err
	}
	d, err = normalizeHubInboxDelivery(d)
	if err != nil {
		return HubInboxDelivery{}, false, fmt.Errorf("invalid delivery record %s: %w", path, err)
	}
	return d, true, nil
}

// PutHubInboxDelivery records delivery state d for the entry of the Hub
// directory dir named delivery: DeliveryAttempted (with AttemptedTo),
// DeliveryDelivered (with MsgID), or DeliveryHubOnly (with empty MsgID).
// It takes no lock: each delivery is its own file, replaced atomically.
func (s Store) PutHubInboxDelivery(dir, delivery string, d HubInboxDelivery) error {
	if delivery == "" {
		return errors.New("a Hub inbox delivery needs its entry")
	}
	switch d.State {
	case DeliveryDelivered:
		if d.MsgID == "" {
			return errors.New("a delivered Hub inbox record needs its amq message id")
		}
	case DeliveryHubOnly:
		if d.MsgID != "" {
			return errors.New("a Hub-only inbox record cannot carry an amq message id")
		}
	case DeliveryAttempted:
		if d.MsgID != "" || len(d.AttemptedTo) == 0 {
			return errors.New("an attempted Hub inbox record needs attempted recipients and no message id")
		}
	default:
		return fmt.Errorf("a Hub inbox delivery record needs attempted, delivered, or hub_only state, not %q", d.State)
	}
	path := s.hubInboxDeliveryPath(dir, delivery)
	return writeJSON(path, d)
}

// ClearHubInboxAttempt removes an unresolved DeliveryAttempted sidecar once
// the AMQ child process has exited and mailbox reconciliation confirmed no
// delivery occurred, returning the entry to DeliveryPending. A settled record
// (DeliveryDelivered or DeliveryHubOnly) is never removed.
func (s Store) ClearHubInboxAttempt(dir, delivery string) error {
	if delivery == "" {
		return nil
	}
	d, ok, err := s.HubInboxDelivery(dir, delivery)
	if err != nil || !ok || d.State != DeliveryAttempted {
		return err
	}
	err = os.Remove(s.hubInboxDeliveryPath(dir, delivery))
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	return err
}

// parseHubInbox parses whole lines of an inbox.
func parseHubInbox(b []byte) ([]HubInboxEntry, error) {
	var out []HubInboxEntry
	err := scanHubInboxLines(b, 0, func(x HubInboxEntry, _ int64, _ int) error {
		out = append(out, x)
		return nil
	})
	return out, err
}
