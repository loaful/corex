package app

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/fault"
	"github.com/loaful/corex/internal/store"
)

const (
	// attentionQuestion is a question the Epic's lead asks the user (`corex
	// epic ask`), answered with `hub reply` or by the client that opened the
	// Epic.
	attentionQuestion = "lead_question"

	// QuestionMax bounds a question in bytes, QuestionChoicesMax its
	// choices, and QuestionChoiceMax one choice in characters.
	QuestionMax        = 8 << 10
	QuestionChoicesMax = 20
	QuestionChoiceMax  = 300
	// QuestionCap is how many questions an Epic may ask with nothing said to
	// it in between.
	QuestionCap = 8
)

// AskRequest is what `corex epic ask` asks: a question, and the choices the
// user may pick from by number. An answer in other words is an answer too.
type AskRequest struct {
	Question string
	Choices  []string
	DryRun   bool
}

// AskResult is the question as kept.
type AskResult struct {
	SessionID string      `json:"session_id"`
	Hub       string      `json:"hub"`
	By        core.Handle `json:"by"`
	Seq       int64       `json:"seq,omitempty"`
	Question  string      `json:"question"`
	Choices   []string    `json:"choices"`
	Added     bool        `json:"added"`
	Replayed  bool        `json:"replayed"`
	DryRun    bool        `json:"dry_run,omitempty"`
}

// ParseAsk validates a question before any state I/O.
func ParseAsk(r AskRequest) (AskRequest, error) {
	invalid := func(field, format string, a ...any) error {
		return fault.New(fault.InvalidInput, field+" "+format, a...).With("field", field)
	}
	r.Question = strings.TrimSpace(r.Question)
	switch {
	case r.Question == "":
		return r, fmt.Errorf("%w: a question needs its text", ErrUsage)
	case len(r.Question) > QuestionMax:
		return r, invalid("question", "is %d bytes, at most %d", len(r.Question), QuestionMax)
	}
	if err := core.BodyClean(r.Question); err != nil {
		return r, invalid("question", "%v", err)
	}
	if len(r.Choices) > QuestionChoicesMax {
		return r, invalid("--choice", "is given %d times, at most %d", len(r.Choices), QuestionChoicesMax)
	}
	choices := make([]string, 0, len(r.Choices))
	for _, c := range r.Choices {
		if err := core.LineClean(c); err != nil {
			return r, invalid("--choice", "%v", err)
		}
		c = strings.TrimSpace(c)
		switch n := utf8.RuneCountInString(c); {
		case n == 0:
			return r, invalid("--choice", "is blank")
		case n > QuestionChoiceMax:
			return r, invalid("--choice", "is %d characters, at most %d", n, QuestionChoiceMax)
		case slices.Contains(choices, c):
			return r, invalid("--choice", "repeats %q", c)
		}
		choices = append(choices, c)
	}
	r.Choices = choices
	return r, nil
}

// text is the question as a reader sees it: its words, then the choices,
// numbered from 1.
func (r AskRequest) text() string {
	return r.Question + choiceList(r.Choices)
}

// choiceList is choices as they end the text of a question, "" for none.
func choiceList(choices []string) string {
	if len(choices) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("\n")
	for i, c := range choices {
		fmt.Fprintf(&b, "\n%d. %s", i+1, c)
	}
	return b.String()
}

// AskUser keeps a question of the Epic's verified live lead (as
// RecordAttention verifies it) in the Epic's Hub inbox and rings the Hub's
// personal agent. The answer reaches the lead as the Operator's message.
// Asking the same question again before anything is said to the Epic keeps
// nothing new.
func (e Env) AskUser(ctx context.Context, getenv func(string) string, req AskRequest) (AskResult, error) {
	req, err := ParseAsk(req)
	if err != nil {
		return AskResult{}, err
	}
	caller, err := e.resolveVerifiedLead(ctx, getenv, askCommand)
	if err != nil {
		return AskResult{}, err
	}
	kept, res, err := e.askLocked(ctx, caller, req)
	if err != nil || kept == nil {
		return res, err
	}
	e.ringHub(ctx, *kept)
	return res, nil
}

func (e Env) askLocked(ctx context.Context, caller verifiedRunner, req AskRequest) (*store.HubInboxEntry, AskResult, error) {
	unlockEpic, err := e.Store.LockEpicLifecycle(ctx)
	if err != nil {
		return nil, AskResult{}, err
	}
	defer unlockEpic()
	unlock, err := e.Store.LockLifecycle(ctx)
	if err != nil {
		return nil, AskResult{}, err
	}
	defer unlock()
	lead, hub, err := e.leadRow(caller, askCommand)
	if err != nil {
		return nil, AskResult{}, err
	}
	entries, _, err := e.Store.QueryHubInbox(hub.Dir(), store.HubInboxQuery{Epic: lead.SessionID})
	if err != nil {
		return nil, AskResult{}, err
	}
	since := latestExternalInputSeq(entries, lead.SessionID)
	sum := sha256.Sum256([]byte(req.text()))
	key := attentionDedupeKey(lead.SessionID, lead.Handle, attentionQuestion, fmt.Sprintf("ext%d:%s", since, hex.EncodeToString(sum[:])))
	res := AskResult{SessionID: lead.SessionID, Hub: hub.Dir(), By: lead.Handle, Question: req.Question, Choices: req.Choices, DryRun: req.DryRun}
	asked := 0
	for _, x := range entries {
		if x.DedupeKey == key {
			res.Seq, res.Replayed = x.Seq, true
			return &x, res, nil
		}
		if x.Seq > since && isQuestion(x) {
			asked++
		}
	}
	if asked >= QuestionCap {
		return nil, AskResult{}, fault.New(fault.CapReached, "Epic %s already asked %d questions with nothing said to it since (cap %d); end your turn and wait for an answer", lead.SessionID, asked, QuestionCap).
			With("reason", "question_cap_reached").With("cap", QuestionCap).With("used", asked)
	}
	if req.DryRun {
		return nil, res, nil
	}
	hbSeq, err := e.latestHandBackSeq(lead.SessionID)
	if err != nil {
		return nil, AskResult{}, err
	}
	x, added, err := e.Store.AppendHubInbox(ctx, hub.Dir(), store.HubInboxEntry{
		Epic: lead.SessionID, HubKey: hub, Kind: store.InboxAttention, Subject: attentionQuestion, Body: req.text(), Choices: req.Choices,
		By: lead.Handle, HandBackSeq: hbSeq, DedupeKey: key,
	}, e.Now())
	if err != nil {
		return nil, AskResult{}, fmt.Errorf("keep the question of %s in the Hub's inbox: %w", lead.Handle, err)
	}
	res.Seq, res.Added, res.Replayed = x.Seq, added, !added
	return &x, res, nil
}

func isQuestion(x store.HubInboxEntry) bool {
	return x.Kind == store.InboxAttention && x.Subject == attentionQuestion
}

// PickedChoice is answer with the choice it picks spelled out: a number of
// one of choices becomes "<number>. <choice>"; any other words stay as they
// are.
func PickedChoice(choices []string, answer string) string {
	n, err := strconv.Atoi(strings.TrimSpace(answer))
	if err != nil || n < 1 || n > len(choices) {
		return answer
	}
	return fmt.Sprintf("%d. %s", n, choices[n-1])
}
