package app

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"slices"
	"strings"

	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/fault"
	"github.com/loaful/corex/internal/store"
)

// attentionAnswer is an answer of the Epic's lead to a message from the Hub
// (`corex mail reply` to an `operator hub:<seq>`), InReplyTo that message.
const attentionAnswer = "lead_answer"

// isAnswer reports whether x is such an answer. It tells its reader something
// and waits for nobody.
func isAnswer(x store.HubInboxEntry) bool {
	return x.Kind == store.InboxAttention && x.Subject == attentionAnswer
}

// leadWord is what an Epic's lead writes to whoever owns the Epic: a question,
// or an answer to the Hub's inbox entry it names.
type leadWord struct {
	subject string
	text    string
	choices []string
	answers relayContext
}

// keptWord is a leadWord as kept: its row, nil for a dry run of a new one, and
// whether this call added it.
type keptWord struct {
	lead  agent
	hub   core.HubKey
	row   *store.HubInboxEntry
	added bool
}

// keepLeadWord keeps w of the lead caller in its Epic's Hub inbox, under
// leadRow's locks. The same words again are the row they were: a question
// until something is said to the Epic, an answer to one message for good. An
// Epic may keep QuestionCap of each with nothing said to it in between.
func (e Env) keepLeadWord(ctx context.Context, caller verifiedRunner, cmd leadCommand, w leadWord, dryRun bool) (keptWord, error) {
	unlockEpic, err := e.Store.LockEpicLifecycle(ctx)
	if err != nil {
		return keptWord{}, err
	}
	defer unlockEpic()
	unlock, err := e.Store.LockLifecycle(ctx)
	if err != nil {
		return keptWord{}, err
	}
	defer unlock()
	lead, hub, err := e.leadRow(caller, cmd)
	if err != nil {
		return keptWord{}, err
	}
	k := keptWord{lead: lead, hub: hub}
	entries, _, err := e.Store.QueryHubInbox(hub.Dir(), store.HubInboxQuery{Epic: lead.SessionID})
	if err != nil {
		return keptWord{}, err
	}
	since := latestExternalInputSeq(entries, lead.SessionID)
	occasion := fmt.Sprintf("ext%d", since)
	if w.answers.Seq != 0 {
		// The notice of an approved amendment names an entry too, and asks
		// nothing; a Hub the Epic left keeps its entries to itself.
		if w.answers.Hub != hub.Dir() || !slices.ContainsFunc(entries, func(x store.HubInboxEntry) bool {
			return x.Seq == w.answers.Seq && x.Kind == store.InboxOperator
		}) {
			return keptWord{}, refusal(fault.PermissionDenied, reasonMailFromCorex, "corex delivered hub:%d in your own name, and it is no message of the Operator to Epic %s in the inbox of %s, so nobody waits for a reply: "+
				"ask the user with `corex epic ask`, flag trouble with `corex epic attention`, or end the run with `corex epic handback`", w.answers.Seq, lead.SessionID, hub.Dir()).
				WithNext(`corex epic ask "<what the user should answer or know>"`)
		}
		occasion = fmt.Sprintf("re%d", w.answers.Seq)
	}
	sum := sha256.Sum256([]byte(w.text))
	key := attentionDedupeKey(lead.SessionID, lead.Handle, w.subject, occasion+":"+hex.EncodeToString(sum[:]))
	kept := 0
	for _, x := range entries {
		if x.DedupeKey == key {
			// The row is this word's, already kept: the word is recorded
			// again — an occurrence recorded once opens nothing new, and
			// what an earlier attempt committed and could not publish goes
			// out here. A dry run writes nothing.
			if !dryRun && w.subject == attentionQuestion {
				// The row with the store that numbered it, as the note of its
				// occurrence needs; a read for a dry run leaves the store be.
				if row, _, rerr := e.Store.HubInboxAt(ctx, hub.Dir(), x.Seq); rerr == nil && row.Seq == x.Seq {
					x = row
				}
				if err := e.noteInterventionOfAttention(ctx, lead.SessionID, x); err != nil {
					return keptWord{}, err
				}
			}
			k.row = &x
			return k, nil
		}
		if x.Seq > since && x.Kind == store.InboxAttention && x.Subject == w.subject {
			kept++
		}
	}
	if kept >= QuestionCap {
		did, reason := "asked %d questions", "question_cap_reached"
		if w.answers.Seq != 0 {
			did, reason = "gave %d answers", "answer_cap_reached"
		}
		return keptWord{}, fault.New(fault.CapReached, "Epic %s already "+did+" with nothing said to it since (cap %d); end your turn and wait for an answer", lead.SessionID, kept, QuestionCap).
			With("reason", reason).With("cap", QuestionCap).With("used", kept)
	}
	if dryRun {
		return k, nil
	}
	hbSeq, err := e.latestHandBackSeq(lead.SessionID)
	if err != nil {
		return keptWord{}, err
	}
	x, added, err := e.Store.AppendHubInbox(ctx, hub.Dir(), store.HubInboxEntry{
		Epic: lead.SessionID, HubKey: hub, Kind: store.InboxAttention, Subject: w.subject, Body: w.text, Choices: w.choices,
		InReplyTo: w.answers.Seq, By: lead.Handle, HandBackSeq: hbSeq, DedupeKey: key,
	}, e.Now())
	if err != nil {
		return keptWord{}, fmt.Errorf("keep the %s of %s in the Hub's inbox: %w", strings.TrimPrefix(w.subject, "lead_"), lead.Handle, err)
	}
	k.row, k.added = &x, added
	if w.subject == attentionQuestion {
		if err := e.noteInterventionOfAttention(ctx, lead.SessionID, x); err != nil {
			return keptWord{}, err
		}
	}
	return k, nil
}

// HubAnswer is a lead's answer to a message from the Hub, as kept in the Hub's
// inbox: InboxSeq is its entry, 0 for a dry run of a new one, and InReplyTo the
// one it answers.
type HubAnswer struct {
	SessionID string `json:"session_id"`
	Hub       string `json:"hub"`
	InboxSeq  int64  `json:"inbox_seq,omitempty"`
	InReplyTo int64  `json:"in_reply_to"`
	Added     bool   `json:"added"`
	Replayed  bool   `json:"replayed"`
}

// answerHub keeps body, rec's reply to the message m from the Hub, and rings
// the Hub's personal agent. rec is the agent the reply is run as, as for a
// hand-back; only the Epic's live lead may.
func (e Env) answerHub(ctx context.Context, rec agent, m relayContext, body string, dryRun bool) (HubAnswer, error) {
	if strings.TrimSpace(body) == "" {
		return HubAnswer{}, fmt.Errorf("%w: an answer needs its text", ErrUsage)
	}
	if err := core.BodyClean(body); err != nil {
		return HubAnswer{}, fault.New(fault.InvalidInput, "--body %v", err).With("field", "--body")
	}
	k, err := e.keepLeadWord(ctx, verifiedRunner{agent: rec}, answerCommand, leadWord{subject: attentionAnswer, text: body, answers: m}, dryRun)
	if err != nil {
		return HubAnswer{}, err
	}
	a := HubAnswer{SessionID: k.lead.SessionID, Hub: k.hub.Dir(), InReplyTo: m.Seq}
	if k.row != nil {
		a.InboxSeq, a.Added, a.Replayed = k.row.Seq, k.added, !k.added
		if !dryRun {
			e.ringHub(ctx, *k.row)
		}
	}
	return a, nil
}

// refuseHubReminder refuses a reminder on an answer to the Hub: amq times the
// reply of a mailbox, and the Hub's inbox is none.
func refuseHubReminder(hasReminder bool) error {
	if !hasReminder {
		return nil
	}
	return fmt.Errorf("%w: --follow-up and --news-within time the reply of another agent, and the Hub's inbox keeps this answer: end your turn, and what the Hub says next arrives as mail", ErrUsage)
}
