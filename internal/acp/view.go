package acp

import (
	"cmp"
	"encoding/json"
	"slices"
	"strconv"

	v2 "github.com/caelis-labs/acp-go-sdk/experimental/v2"

	"github.com/loaful/corex/internal/app"
	"github.com/loaful/corex/internal/store"
)

// A client is shown one conversation, made of two records: the messages it
// sent (store.ACPSession) and what the Epic's Hub inbox kept since. Live
// updates and a replay both come from timeline and settle, so a client that
// resumes sees what one that stayed saw, under the same message ids.

// item is one entry of a conversation: a message of the client, that
// message's failure, or an inbox entry.
type item struct {
	id     string
	prompt *store.ACPPrompt
	failed bool // the failure of prompt, not prompt itself
	row    *store.HubInboxEntry
	says   app.Says
	// relay is the inbox entry prompt was sent as, 0 while there is none.
	relay int64
}

// timeline is the conversation of rec, whose Epic's inbox entries are rows.
// A message stands after the entries its sender had been shown.
func timeline(rec *store.ACPSession, rows []store.HubInboxEntry) []item {
	type placed struct {
		item
		after int64
		kind  int
	}
	var all []placed
	sentAs := make(map[int64]bool)
	for i := range rec.Prompts {
		p := &rec.Prompts[i]
		it := item{id: p.ID, prompt: p}
		for _, x := range rows {
			if app.SentAs(x, messageOp(rec.ID, p.ID)) {
				it.relay, sentAs[x.Seq] = x.Seq, true
			}
		}
		all = append(all, placed{it, p.After, 1})
		if p.State == store.ACPPromptFailed {
			all = append(all, placed{item{id: "failed-" + p.ID, prompt: p, failed: true}, p.After, 1})
		}
	}
	for i := range rows {
		x := &rows[i]
		if says := app.SaysOf(*x); says != app.SaysNothing && !sentAs[x.Seq] {
			all = append(all, placed{item{id: "row-" + strconv.FormatInt(x.Seq, 10), row: x, says: says}, x.Seq, 0})
		}
	}
	slices.SortStableFunc(all, func(a, b placed) int { return cmp.Or(cmp.Compare(a.after, b.after), a.kind-b.kind) })
	out := make([]item, len(all))
	for i, p := range all {
		out[i] = p.item
	}
	return out
}

// message is what a client is shown of it: a user message, an agent message,
// or neither (a stop, which is a state alone).
func (it item) message() (user, agent []v2.ContentBlock) {
	switch {
	case it.failed:
		return nil, textBlocks("corex could not deliver this message: " + it.prompt.Error)
	case it.prompt != nil:
		var content []v2.ContentBlock
		if json.Unmarshal(it.prompt.Content, &content) != nil || len(content) == 0 {
			content = textBlocks(it.prompt.Text)
		}
		return content, nil
	case it.says == app.SaysOperator:
		return textBlocks(it.row.Body), nil
	case it.says == app.SaysQuestion:
		return nil, textBlocks(app.QuestionText(*it.row))
	case it.says == app.SaysStopped, it.says == app.SaysTrouble:
		return nil, nil
	}
	return nil, textBlocks(cmp.Or(it.row.Body, it.row.Subject))
}

// cause is why it failed, for a program: a message by corex's code and reason,
// a lead's turn by what is said of it; the zero cause for any other item.
func (it item) cause() cause {
	switch {
	case it.prompt != nil:
		return cause{Code: it.prompt.ErrorCode, Reason: it.prompt.ErrorReason}
	case it.says == app.SaysTrouble:
		return cause{Reason: it.row.Subject}
	}
	return cause{}
}

func textBlocks(text string) []v2.ContentBlock { return []v2.ContentBlock{v2.TextBlock(text)} }

// phase is what a session is doing.
type phase int

const (
	idle phase = iota
	running
	asking // waits for the client's answer to a question
)

// state is a session's foreground activity.
type state struct {
	phase phase
	// reason is why an idle session's last work ended, "" before any; trouble
	// is what went wrong when it is "error", and cause the same for a program.
	reason, trouble string
	cause           cause
	// question is the one to answer next, asked or already declined; nil for
	// none open.
	question *store.HubInboxEntry
}

// judge is what settle cannot tell from the items alone.
type judge struct {
	// forms says the client can be asked.
	forms bool
	// passed are the questions the client declined or could not be asked.
	passed func(seq int64) bool
	// unread says the message kept as entry seq had not been read by the lead
	// when it handed back in entry by.
	unread func(seq int64, by *store.HubInboxEntry) bool
	// closed says the Epic is.
	closed bool
}

// settle is the state the conversation items leave a session in.
func settle(items []item, j judge) state {
	st := state{}
	var open []*store.HubInboxEntry
	var sent []item // what was said to the lead and no hand-back answered yet
	said := func(it item, replyTo int64) {
		open = slices.DeleteFunc(open, func(q *store.HubInboxEntry) bool { return q.Seq == replyTo })
		sent = append(sent, it)
		st.phase, st.reason, st.trouble, st.cause = running, "", "", cause{}
	}
	end := func(reason string) {
		open = nil
		st.phase, st.reason, st.trouble, st.cause = idle, reason, "", cause{}
	}
	fail := func(trouble string, why cause) {
		end("error")
		st.trouble, st.cause = trouble, why
	}
	for _, it := range items {
		switch {
		case it.failed:
		case it.prompt != nil && it.prompt.State == store.ACPPromptDropped:
			end("cancelled")
		case it.prompt != nil && it.prompt.State == store.ACPPromptFailed:
			// The work it was added to goes on.
			if st.phase == idle {
				fail(it.prompt.Error, it.cause())
			}
		case it.prompt != nil:
			said(it, it.prompt.ReplyTo)
		case it.says == app.SaysOperator:
			said(it, it.row.InReplyTo)
		case it.says == app.SaysQuestion:
			open = append(open, it.row)
			st.phase, st.reason, st.trouble, st.cause = running, "", "", cause{}
		case it.says == app.SaysHandBack:
			end("end_turn")
			if sent = slices.DeleteFunc(sent, func(s item) bool { return !s.missedBy(it.row, j) }); len(sent) > 0 {
				st.phase, st.reason = running, ""
			}
		case it.says == app.SaysStopped:
			end("cancelled")
			sent = nil
		case it.says == app.SaysTrouble && st.phase != idle:
			fail(it.row.Body, it.cause())
		}
	}
	if j.closed {
		if st.phase != idle {
			end("cancelled")
		}
		st.question = nil
		return st
	}
	if len(open) == 0 {
		return st
	}
	st.question = open[0]
	st.phase, st.reason = idle, "end_turn"
	if j.forms {
		if i := slices.IndexFunc(open, func(q *store.HubInboxEntry) bool { return !j.passed(q.Seq) }); i >= 0 {
			st.phase, st.reason, st.question = asking, "", open[i]
		}
	}
	return st
}

// missedBy reports whether the hand-back by does not answer s, a message to
// the lead: it was not there yet, or lay unread.
func (s item) missedBy(by *store.HubInboxEntry, j judge) bool {
	seq := s.relay
	if s.row != nil {
		seq = s.row.Seq
	}
	if seq == 0 {
		// The message that opened the Epic is its lead's brief.
		return s.prompt.State == store.ACPPromptWaiting
	}
	return seq > by.Seq || j.unread(seq, by)
}

// messageOp and answerOp name the requests a session makes of its Epic, so a
// retry after a lost answer finds what the first one did.
func messageOp(session, message string) string { return "acp:" + session + ":" + message }

func answerOp(session string, question int64) string {
	return "acp:" + session + ":answer:" + strconv.FormatInt(question, 10)
}

func closeOp(session string) string { return "acp:" + session + ":close" }
