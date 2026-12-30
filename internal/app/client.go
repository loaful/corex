package app

import (
	"context"
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/loaful/corex/internal/amq"
	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/fault"
	"github.com/loaful/corex/internal/store"
)

// A client program drives an Epic for its user (`corex acp`): it opens the
// Epic (EpicRequest.OpenedBy), takes the user's messages to the lead
// (SendToLeadFor), and shows them what the lead said (ClientEpic).

// ClientOperator is the Operator that started a client program whose
// environment getenv reads: the caller the ordinary gate admits
// (ResolveOperator), else its guard_denied refusal. With skipPermissions
// whoever started it counts as the user, with ME_LANE set too; an Epic's
// agent, a consult's process, and a nested agent are refused just the same.
// It needs no Rex or amq binary, as OperatorGate needs none.
func ClientOperator(getenv func(string) string, skipPermissions bool) (Operator, error) {
	e, err := guardEnv()
	if err != nil {
		return Operator{}, err
	}
	return e.clientOperator(getenv, skipPermissions)
}

func (e Env) clientOperator(getenv func(string) string, skipPermissions bool) (Operator, error) {
	if !skipPermissions {
		return e.ResolveOperator(getenv)
	}
	op, err := e.ResolveOperator(func(name string) string {
		if name == LaneEnv {
			return ""
		}
		return getenv(name)
	})
	if err != nil {
		return Operator{}, err
	}
	return Operator{Loc: op.Loc}, nil
}

// OpenClientEpic is OpenEpicFor for a client program: an Epic with no Hub to
// keep what its lead says gets the client programs' own.
func (e Env) OpenClientEpic(ctx context.Context, op Operator, r EpicRequest) (EpicResult, error) {
	dir, err := e.openHubDir(op, "")
	if err != nil {
		return EpicResult{}, err
	}
	if dir == "" {
		if op.Personal() {
			return EpicResult{}, refusal(fault.FailedPrecondition, "no_hub", "%s works for no Hub, so nothing would keep what the Epic's lead says", op.Agent.Handle)
		}
		r.Hub = e.Paths.ACPHub()
		if err := os.MkdirAll(r.Hub, 0o700); err != nil {
			return EpicResult{}, err
		}
	}
	return e.OpenEpicFor(ctx, op, r)
}

// ClientEpic is an Epic a client program opened, as that program follows it.
type ClientEpic struct {
	Session string
	Server  string
	Hub     string
	Closed  bool // a close of it began, or finished
}

func (c ClientEpic) key() core.SessionKey {
	return core.SessionKey{Server: c.Server, SessionID: c.Session}
}

// ClientEpic reads the Epic session, which openedBy must have opened: a
// client program acts on no other.
func (e Env) ClientEpic(session, openedBy string) (ClientEpic, error) {
	c := ClientEpic{Session: session}
	origin, ok, err := e.Store.EpicOrigin(session)
	if err != nil {
		return c, err
	}
	if !ok || origin.OpenedBy != openedBy {
		return c, fault.New(fault.PermissionDenied, "%s did not open the Epic %s", openedBy, session).With("reason", "not_opened_by_client")
	}
	lc, _, err := e.Store.EpicLifecycle(session)
	if err != nil {
		return c, err
	}
	_, closing, err := e.Store.ClosingOf(session)
	c.Server, c.Hub, c.Closed = lc.Server, lc.Hub.Dir(), closing || lc.State == store.EpicClosed
	return c, err
}

// ClientRows are what was kept of c in its Hub's inbox after entry since.
func (e Env) ClientRows(c ClientEpic, since int64) ([]store.HubInboxEntry, error) {
	rows, _, err := e.Store.QueryHubInbox(c.Hub, store.HubInboxQuery{Epic: c.Session, Since: since})
	return rows, err
}

// ClientLeadLive fails (no_live_lead) when no lead can take a message to c.
func (e Env) ClientLeadLive(c ClientEpic) error {
	_, err := e.liveLead(c.key())
	return err
}

// UnreadAt reports whether the Operator's message kept as inbox entry seq of
// c had not been read by its lead at the time at: a hand-back of that time
// does not answer it.
func (e Env) UnreadAt(c ClientEpic, seq int64, at time.Time) (bool, error) {
	x, ok, err := e.Store.HubInboxBySeq(c.Hub, seq)
	if err != nil || !ok {
		return false, err
	}
	if x.DeliveryState != store.DeliveryDelivered || x.MsgID == "" {
		// Its delivery is recorded after the mail is there to be read.
		lead, err := e.liveLead(c.key())
		if err != nil {
			return true, nil
		}
		holder, id, _, found, _ := e.relayedAlready(context.Background(), uniqueHandles([]core.Handle{x.DeliveryRoutedTo}, []core.Handle{lead.Handle}), c.Hub, seq, x.Delivery)
		if !found {
			return true, nil
		}
		x.MsgID, x.DeliveryRoutedTo = id, holder
	}
	root, box := e.Paths.Root(), string(x.DeliveryRoutedTo)
	unread, err := amq.IDs(root, box, amq.BoxUnread)
	if err != nil || slices.Contains(unread, x.MsgID) {
		return err == nil, err
	}
	names, err := amq.Receipts(root, box)
	if err != nil {
		return false, err
	}
	for _, name := range names {
		if !strings.HasPrefix(name, x.MsgID+"__") {
			continue
		}
		r, err := amq.ReadReceipt(root, box, name)
		if err != nil {
			return false, err
		}
		if r.Stage == "drained" {
			return r.EmittedAt.After(at), nil
		}
	}
	return false, nil // read, and its receipt gone since
}

// AwaitFirstTurn waits, a bounded time, for the lead of c to start the turn
// its opening prompt asks for: a stop finds nothing to interrupt before it.
func (e Env) AwaitFirstTurn(ctx context.Context, c ClientEpic) error {
	for deadline := time.Now().Add(interruptTries * e.interruptWindow()); time.Now().Before(deadline); {
		lead, err := e.liveLead(c.key())
		if err != nil {
			return err
		}
		if _, ok, err := e.Store.Turn(lead.Handle); err != nil || ok {
			return err
		}
		if !sleep(ctx, e.pollInterval()) {
			return context.Cause(ctx)
		}
	}
	return nil
}

// Says is what an inbox entry tells the user of a client program.
type Says int

const (
	SaysNothing  Says = iota
	SaysQuestion      // the lead asks (Choices are its answers)
	SaysHandBack      // the lead handed back
	SaysOperator      // a message to the lead
	SaysStopped       // the work was stopped
	SaysTrouble       // the lead's turn ended with no hand-back
	SaysNews          // something the user should know while the work goes on
)

// SaysOf is what x tells a client program's user.
func SaysOf(x store.HubInboxEntry) Says {
	switch x.Kind {
	case store.InboxHandBack:
		return SaysHandBack
	case store.InboxOperator:
		return SaysOperator
	case store.InboxAmendment:
		return SaysNews
	case store.InboxAttention:
		switch x.Subject {
		case attentionQuestion:
			return SaysQuestion
		case attentionStopped:
			return SaysStopped
		case attentionLeadLeft, attentionLeadError, attentionLeadLimit:
			return SaysTrouble
		case attentionGuardDenied, attentionStopThrash, attentionWatcherStopped:
			return SaysNothing
		}
		return SaysNews
	}
	return SaysNothing
}

// SentAs reports whether x is the Operator's message sent under opID.
func SentAs(x store.HubInboxEntry, opID string) bool {
	return x.Kind == store.InboxOperator && x.DedupeKey == "operator:"+opID
}

// QuestionAlone is what the question x asks, without its choices.
func QuestionAlone(x store.HubInboxEntry) string {
	return strings.TrimSuffix(x.Body, choiceList(x.Choices))
}

// QuestionText is the question x as its reader sees it, with how to answer.
func QuestionText(x store.HubInboxEntry) string {
	if len(x.Choices) == 0 {
		return x.Body
	}
	return fmt.Sprintf("%s\n\nAnswer with a number from 1 to %s, or in your own words.", x.Body, strconv.Itoa(len(x.Choices)))
}
