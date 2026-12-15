package app

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"

	"github.com/loaful/corex/internal/fault"

	"github.com/loaful/corex/internal/amq"
	"github.com/loaful/corex/internal/core"
)

// ManagedVerbs are the amq commands the adapter runs for an agent, gateway
// first. Their flags are amq's, without the ones that name an identity or a
// root: the adapter supplies those from the caller's record.
var ManagedVerbs = []string{"send", "reply", "read", "drain", "thread", "trace", "dlq", "list"}

// ErrUsage is a managed command given flags it does not take.
var ErrUsage = errors.New("usage")

// ManagedMail runs amq verb with args as the agent in loc, on the adapter's
// root, after the gateway allowed it. The exit status is amq's.
func (e Env) ManagedMail(ctx context.Context, loc Location, verb string, args []string, stdin io.Reader, stdout, stderr io.Writer) (int, error) {
	rec, ok, err := e.agentIn(loc)
	if err != nil {
		return 1, err
	}
	if !ok || !rec.Live() {
		return 1, fault.New(fault.NoIdentity, "no AMQ identity for this pane")
	}
	m := managed{e: e, rec: rec, root: e.Paths.Root(), stdin: stdin, stdout: stdout, stderr: stderr}
	switch verb {
	case "send", "reply":
		return m.post(ctx, verb, args)
	case "read":
		return m.read(ctx, args)
	case "drain":
		return m.drain(ctx, args)
	case "thread":
		return m.thread(ctx, args)
	case "trace":
		return m.trace(ctx, args)
	case "dlq":
		return m.dlq(ctx, args)
	case "list":
		return m.list(ctx, args)
	}
	return 2, fmt.Errorf("%w: %q is not a managed mail command", ErrUsage, verb)
}

type managed struct {
	e              Env
	rec            agent
	root           string
	stdin          io.Reader
	stdout, stderr io.Writer
}

func (m managed) me() string { return string(m.rec.Handle) }

// run runs amq verb on the adapter's root with args.
func (m managed) run(ctx context.Context, verb string, args ...any) (int, error) {
	argv := []string{verb, "--root", m.root}
	for _, a := range args {
		switch a := a.(type) {
		case string:
			argv = append(argv, a)
		case []string:
			argv = append(argv, a...)
		}
	}
	return m.e.AMQ.Run(ctx, m.stdin, m.stdout, m.stderr, argv...)
}

func (m managed) post(ctx context.Context, verb string, args []string) (int, error) {
	fs := newMailFlags(verb, m.stdout)
	var to, replyTo string
	if verb == "send" {
		fs.StringVar(&to, "to", "", "Receiver handles, comma-separated")
		fs.Bool("allow-self", false, "Allow an intentional send to yourself")
		fs.String("thread", "", "Thread ID")
		fs.String("refs", "", "Related message IDs, comma-separated")
	} else {
		fs.StringVar(&replyTo, "id", "", "Message ID to reply to")
	}
	body := fs.String("body", "", "Body string, @file, or - to read stdin")
	ctxObj := fs.String("context", "", "User JSON context object or @file")
	asJSON := fs.Bool("json", false, "Emit JSON output")
	fs.String("subject", "", "Message subject")
	fs.String("kind", "", "Message kind")
	fs.String("priority", "", "Message priority")
	notify := fs.String("notify", "", "Notification intent: wake or passive")
	followUp := fs.Duration("follow-up", 0, "Notify me if unanswered after this duration")
	newsWithin := fs.Duration("news-within", 0, "Notify me if no news within this duration")
	reminderNotify := fs.String("reminder-notify", "", "Notification intent for follow-up/news-within notices: wake or passive")
	fs.String("labels", "", "Labels, comma-separated")
	fs.Bool("allow-empty", false, "Allow a blank body")
	fs.Bool("strict", false, "Error on unknown handles")
	fs.String("wait-for", "", "Wait for a receipt stage")
	fs.Duration("wait-timeout", 2*time.Minute, "Receipt wait timeout")
	if help, err := parseMailFlags(fs, args); help || err != nil {
		if help {
			return 0, nil
		}
		return 2, err
	}
	if err := validatePostNotifyFlags(fs, *notify, *followUp, *newsWithin, *reminderNotify); err != nil {
		return 2, err
	}
	o := Outgoing{
		From:          m.rec.Handle,
		Check:         true,
		Op:            core.Operation{Kind: core.OpSend},
		HasFollowUp:   *followUp > 0,
		HasNewsWithin: *newsWithin > 0,
	}
	hasReminder := o.HasFollowUp || o.HasNewsWithin
	if verb == "reply" {
		o.Op.Kind = core.OpReply
		if replyTo == "" {
			return 2, fmt.Errorf("%w: reply needs --id", ErrUsage)
		}
		o.ReplyTo = replyTo
		if hasReminder {
			orig, ok, err := m.e.findMessage(m.rec.Handle, replyTo)
			if err != nil {
				return 1, err
			}
			if !ok {
				return 1, fault.New(fault.NotFound, "no message %s in the mailbox of %s", replyTo, m.rec.Handle).With("kind", "message")
			}
			if err := m.e.exposed(m.rec.Handle, orig); err != nil {
				return 1, err
			}
			replyTargets := []core.Handle{core.Handle(orig.header.From)}
			if orig.box == amq.BoxSent {
				replyTargets = handles(orig.header.To)
			}
			if code, err := validateReminderSend(m.rec, replyTargets, true); err != nil {
				return code, err
			}
		}
	} else {
		if to == "" {
			return 2, fmt.Errorf("%w: send needs --to", ErrUsage)
		}
		for _, h := range strings.Split(to, ",") {
			if h = strings.TrimSpace(h); h != "" && !slices.Contains(o.To, core.Handle(h)) {
				o.To = append(o.To, core.Handle(h))
			}
		}
		if len(o.To) == 0 {
			return 2, fmt.Errorf("%w: send needs at least one recipient in --to", ErrUsage)
		}
		if code, err := validateReminderSend(m.rec, o.To, hasReminder); err != nil {
			return code, err
		}
	}
	if mailFlagPresent(fs, "context") {
		if path, ok := strings.CutPrefix(*ctxObj, "@"); ok {
			b, err := os.ReadFile(path)
			if err != nil {
				return 1, err
			}
			*ctxObj = string(b)
		}
		o.Context = json.RawMessage(*ctxObj)
	}
	bodySet := mailFlagPresent(fs, "body")
	if !bodySet && terminalInput(m.stdin) {
		return 2, fmt.Errorf("%w: %s needs --body on a terminal; use --body - to read stdin explicitly", ErrUsage, verb)
	}
	// Only the flag names a file (@PATH), never text read from stdin.
	if !bodySet || *body == "-" || *body == "" {
		var b []byte
		if m.stdin != nil {
			var err error
			if b, err = io.ReadAll(m.stdin); err != nil {
				return 1, err
			}
		}
		*body = string(b)
	}
	o.Args = append(mailFlagArgs(fs, "subject", "kind", "priority", "notify", "follow-up", "news-within", "reminder-notify", "labels", "allow-empty", "allow-self", "strict", "thread", "refs", "wait-for", "wait-timeout"), "--body="+*body)
	sent, out, err := m.e.post(ctx, o)
	if err != nil {
		if len(out) > 0 {
			_, _ = m.stdout.Write(out)
		}
		return 1, err
	}
	if sent.ID != "" {
		m.e.repairWakers(ctx, sent.To)
	}
	if *asJSON {
		_, err := m.stdout.Write(out)
		return 0, err
	}
	past := map[string]string{"send": "Sent", "reply": "Replied"}[verb]
	if o.ReplyTo == "" && verb == "reply" {
		past = "Sent"
	}
	_, err = fmt.Fprintf(m.stdout, "%s %s to %s\n", past, sent.ID, strings.Join(sent.To, ","))
	return 0, err
}

func validatePostNotifyFlags(fs *flag.FlagSet, notify string, followUp, newsWithin time.Duration, reminderNotify string) error {
	if notify != "" && notify != "wake" && notify != "passive" {
		return fmt.Errorf("%w: --notify must be one of: wake, passive", ErrUsage)
	}
	if reminderNotify != "" && reminderNotify != "wake" && reminderNotify != "passive" {
		return fmt.Errorf("%w: --reminder-notify must be one of: wake, passive", ErrUsage)
	}
	if prio, _ := flagValue(fs, "priority"); prio == "urgent" && notify == "passive" {
		return fmt.Errorf("%w: --priority urgent cannot be combined with --notify passive", ErrUsage)
	}
	if followUp < 0 {
		return fmt.Errorf("%w: --follow-up must be >= 0", ErrUsage)
	}
	if newsWithin < 0 {
		return fmt.Errorf("%w: --news-within must be >= 0", ErrUsage)
	}
	if reminderNotify != "" && followUp <= 0 && newsWithin <= 0 {
		return fmt.Errorf("%w: --reminder-notify needs --follow-up or --news-within", ErrUsage)
	}
	return nil
}

// validateReminderSend enforces AMQ's single-recipient constraint, gateway
// eligibility (consultants cannot receive self-mail), and waker availability
// (in-process harnesses like Pi run without an amq wake daemon to promote
// due timers) before any Hub inbox append or AMQ send (shared with
// PreviewPostWithOptions).
func validateReminderSend(rec agent, to []core.Handle, hasReminder bool) (int, error) {
	if !hasReminder {
		return 0, nil
	}
	if len(to) != 1 {
		return 2, fmt.Errorf("%w: --follow-up and --news-within require exactly one recipient (got %d)", ErrUsage, len(to))
	}
	if rec.Role == core.ConsultantRole {
		return 1, refusal(fault.PermissionDenied, core.ReasonConsultIsolated, "consultant %s cannot arm --follow-up or --news-within (%s)", rec.Handle, core.ReasonConsultIsolated)
	}
	if rec.Kind.InProcess() {
		return 1, fault.New(fault.FailedPrecondition, "in-process harness %s (%s) runs without an amq wake daemon, so --follow-up and --news-within reminders cannot be promoted", rec.Handle, rec.Kind).With("reason", "wakerless_harness")
	}
	return 0, nil
}

// repairWakers brings back the dead wakers of the live recipients of a
// delivered message. An idle agent runs no hooks, so a waker that died
// would leave this mail unseen until its next turn; listing agents no
// longer repairs it (it only reads), so the send that needs the doorbell
// does. A waker that will not come up is reported, never a failed send:
// the mail is in the inbox and the agent's next hook or collection tells it.
func (e Env) repairWakers(ctx context.Context, to []string) {
	ctx, cancel := context.WithTimeout(ctx, superviseFor)
	defer cancel()
	for _, h := range to {
		rec, ok, err := e.agentOf(core.Handle(h))
		if err != nil {
			fmt.Fprintf(Diagnostics, "the waker of %s: %v\n", h, err)
			continue
		}
		if !ok || !rec.Live() {
			continue
		}
		if err := e.ensureWaker(ctx, rec); err != nil {
			fmt.Fprintf(Diagnostics, "the waker of %s: %v\n", h, err)
		}
	}
}

// readable finds message id in the caller's mailbox and lets the gateway
// decide on it. Mail still unread meets the arrival gate first.
func (m managed) readable(ctx context.Context, id string) (located, error) {
	if _, err := m.e.admit(ctx, m.rec); err != nil {
		return located{}, err
	}
	msg, ok, err := m.e.findMessage(m.rec.Handle, id)
	if err != nil {
		return located{}, err
	}
	if !ok {
		return located{}, fault.New(fault.NotFound, "no message %s in the mailbox of %s (quarantined mail is not readable)", id, m.me()).With("kind", "message")
	}
	return msg, m.e.exposed(m.rec.Handle, msg)
}

func (m managed) read(ctx context.Context, args []string) (int, error) {
	fs := newMailFlags("read", m.stdout)
	id := fs.String("id", "", "Message ID")
	fs.Bool("json", false, "Emit JSON output")
	fs.Bool("strict", false, "Error on unknown handles")
	if help, err := parseMailFlags(fs, args); help || err != nil {
		if help {
			return 0, nil
		}
		return 2, err
	}
	if *id == "" {
		return 2, fmt.Errorf("%w: read needs --id", ErrUsage)
	}
	if _, err := m.readable(ctx, *id); err != nil {
		return 1, err
	}
	return m.run(ctx, "read", "--me", m.me(), "--id", *id, mailFlagArgs(fs, "json", "strict"))
}

// drain takes the caller's unread mail the arrival gate admitted, and only
// that: each kept message is read by its exact id (amq read moves it to
// inbox/cur and writes its drained receipt), so mail that arrives after the
// gate waits for the next check instead of being drained unjudged. Managed
// drains of one agent take turns (LockConsume). The output is amq drain's.
func (m managed) drain(ctx context.Context, args []string) (int, error) {
	fs := newMailFlags("drain", m.stdout)
	limit := fs.Int("limit", 20, "Max messages; 0 means no limit")
	withBody := fs.Bool("include-body", false, "Include message bodies")
	forTurn := fs.Bool("for-turn", false, "Receive for an agent turn: urgent, then other wake-eligible (full body), then passive digest, plus remaining counts")
	asJSON := fs.Bool("json", false, "Emit JSON output")
	if help, err := parseMailFlags(fs, args); help || err != nil {
		if help {
			return 0, nil
		}
		return 2, err
	}
	if *limit < 0 {
		return 2, fmt.Errorf("%w: --limit must not be negative", ErrUsage)
	}
	unlock, err := m.e.Store.LockConsume(ctx, m.rec.Handle)
	if err != nil {
		return 1, err
	}
	defer unlock()
	kept, err := m.e.admit(ctx, m.rec)
	if err != nil {
		return 1, err
	}
	afterAdmit()
	if *forTurn {
		ordered := m.orderForTurn(kept)
		drained, passive, rem, code, err := m.consumeForTurn(ctx, ordered, *limit)
		if perr := m.printDrainedForTurn(drained, passive, rem, *asJSON); err == nil {
			err = perr
		}
		return code, err
	}
	// A read that fails part way leaves the messages before it drained
	// (moved to inbox/cur, receipted): they are reported before the error,
	// as amq drain reports a batch it committed.
	drained, code, err := m.consume(ctx, kept, *limit, *withBody)
	if perr := m.printDrained(drained, *withBody, *asJSON); err == nil {
		err = perr
	}
	return code, err
}

// DrainRemaining counts admitted messages still unread after a --for-turn drain.
type DrainRemaining struct {
	Urgent   int `json:"urgent"`
	Eligible int `json:"eligible"`
	Passive  int `json:"passive"`
}

type turnTier int

const (
	tierUrgent turnTier = iota
	tierWake
	tierPassive
)

type queuedMail struct {
	id   string
	tier turnTier
}

const passivePreviewMaxRunes = 160

// orderForTurn classifies the admitted ids into urgent -> other wake-eligible
// -> passive, preserving chronological (message-id) order within each tier.
func (m managed) orderForTurn(kept []string) []queuedMail {
	ordered := make([]queuedMail, 0, len(kept))
	for _, id := range kept {
		h, err := amq.ReadHeader(m.root, m.me(), amq.BoxUnread, id)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		tier := tierWake
		if err == nil {
			switch {
			case h.Priority == "urgent":
				tier = tierUrgent
			case h.Passive():
				tier = tierPassive
			}
		}
		ordered = append(ordered, queuedMail{id: id, tier: tier})
	}
	slices.SortStableFunc(ordered, func(a, b queuedMail) int {
		return cmp.Compare(a.tier, b.tier)
	})
	return ordered
}

// drainReadConcurrency caps concurrent `amq read` subprocesses per drain wave.
const drainReadConcurrency = 8

type drainReadResult struct {
	attempted bool
	header    map[string]any
	body      string
	stderr    []byte
	code      int
	err       error
	gone      bool
}

func (m managed) readOne(ctx context.Context, id string) drainReadResult {
	var out, errb bytes.Buffer
	c, runErr := m.e.AMQ.Run(ctx, nil, &out, &errb, "read", "--root", m.root, "--me", m.me(), "--id", id, "--json")
	if runErr != nil {
		return drainReadResult{attempted: true, code: 1, err: runErr}
	}
	if c == 3 {
		return drainReadResult{attempted: true, code: 3, gone: true}
	}
	if c != 0 {
		return drainReadResult{attempted: true, code: c, err: fmt.Errorf("read %s", id), stderr: errb.Bytes()}
	}
	var msg struct {
		Body   string         `json:"body"`
		Header map[string]any `json:"header"`
	}
	if err := json.Unmarshal(out.Bytes(), &msg); err != nil || msg.Header == nil {
		return drainReadResult{
			attempted: true,
			code:      1,
			err:       fmt.Errorf("decode amq read of %s: %q", id, out.Bytes()),
		}
	}
	return drainReadResult{
		attempted: true,
		header:    msg.Header,
		body:      msg.Body,
	}
}

// readWave reads ids with bounded concurrency, storing each outcome at its
// original index. Waves of 0 or 1 messages run inline with no goroutines. On
// the first error, workers stop starting new reads while in-flight reads
// finish cleanly so no message already moved to inbox/cur is lost.
func (m managed) readWave(ctx context.Context, ids []string) []drainReadResult {
	results := make([]drainReadResult, len(ids))
	if len(ids) == 0 {
		return results
	}
	if len(ids) == 1 {
		results[0] = m.readOne(ctx, ids[0])
		return results
	}
	workers := min(drainReadConcurrency, len(ids))
	var (
		next atomic.Int64
		stop atomic.Bool
		wg   sync.WaitGroup
	)
	wg.Add(workers)
	for range workers {
		go func() {
			defer wg.Done()
			for {
				if stop.Load() {
					return
				}
				idx := int(next.Add(1) - 1)
				if idx >= len(ids) {
					return
				}
				res := m.readOne(ctx, ids[idx])
				results[idx] = res
				if res.err != nil {
					stop.Store(true)
					return
				}
			}
		}()
	}
	wg.Wait()
	return results
}

// consumeForTurn reads up to limit messages (0 = no limit) from ordered in
// tier order via amq read (moving each to inbox/cur and emitting its drained
// receipt), splitting wake-eligible full bodies from compact <=160-char
// passive digests and counting admitted messages left unread.
func (m managed) consumeForTurn(ctx context.Context, ordered []queuedMail, limit int) (drained, passive []map[string]any, rem DrainRemaining, code int, err error) {
	drained = []map[string]any{}
	passive = []map[string]any{}
	inbox := amq.Inbox(m.root, m.me())
	claimed := 0
	nextIdx := 0
	for nextIdx < len(ordered) {
		if limit > 0 && claimed >= limit {
			break
		}
		capWave := len(ordered) - nextIdx
		if limit > 0 {
			capWave = min(capWave, limit-claimed)
		}
		waveIDs := make([]string, 0, capWave)
		waveOrigIdx := make([]int, 0, capWave)
		for nextIdx < len(ordered) && (limit == 0 || len(waveIDs) < limit-claimed) {
			i := nextIdx
			nextIdx++
			q := ordered[i]
			if _, statErr := os.Stat(filepath.Join(inbox, q.id+".md")); statErr != nil {
				continue
			}
			waveIDs = append(waveIDs, q.id)
			waveOrigIdx = append(waveOrigIdx, i)
		}
		if len(waveIDs) == 0 {
			break
		}
		results := m.readWave(ctx, waveIDs)
		var firstFail *drainReadResult
		firstFailOrigIdx := -1
		for k := range results {
			res := &results[k]
			if res.err != nil && firstFail == nil {
				firstFail = res
				firstFailOrigIdx = waveOrigIdx[k]
			}
			if !res.attempted || res.gone || res.err != nil {
				continue
			}
			claimed++
			notify, _ := res.header["notify"].(string)
			prio, _ := res.header["priority"].(string)
			if notify == "passive" && prio != "urgent" {
				passive = append(passive, passiveDigest(res.header, res.body))
				continue
			}
			item := res.header
			delete(item, "schema")
			item["body"] = res.body
			item["moved_to_cur"] = true
			drained = append(drained, item)
		}
		if firstFail != nil {
			if len(firstFail.stderr) > 0 {
				_, _ = m.stderr.Write(firstFail.stderr)
			}
			return drained, passive, m.countRemaining(ordered[firstFailOrigIdx:]), firstFail.code, firstFail.err
		}
	}
	return drained, passive, m.countRemaining(ordered[nextIdx:]), 0, nil
}

func (m managed) countRemaining(rest []queuedMail) DrainRemaining {
	var rem DrainRemaining
	inbox := amq.Inbox(m.root, m.me())
	for _, q := range rest {
		if _, err := os.Stat(filepath.Join(inbox, q.id+".md")); err != nil {
			continue
		}
		switch q.tier {
		case tierUrgent:
			rem.Urgent++
		case tierPassive:
			rem.Passive++
		default:
			rem.Eligible++
		}
	}
	return rem
}

func passiveDigest(header map[string]any, body string) map[string]any {
	str := func(k string) string {
		s, _ := header[k].(string)
		return s
	}
	id := str("id")
	preview, truncated := passivePreview(body, passivePreviewMaxRunes)
	digest := map[string]any{
		"id":        id,
		"from":      str("from"),
		"thread":    str("thread"),
		"subject":   str("subject"),
		"preview":   preview,
		"truncated": truncated,
		"read":      "corex mail read --id " + id,
	}
	if k := str("kind"); k != "" {
		digest["kind"] = k
	}
	if p := str("priority"); p != "" {
		digest["priority"] = p
	}
	return digest
}

var passiveAnsiRe = regexp.MustCompile(`\x1b(\[[0-9;?]*[ -/]*[@-~]|\][^\x07\x1b]*(\x07|\x1b\\)|[@-Z\\-_])`)

// passivePreview collapses body to a single clean line of at most maxRunes
// runes (including a trailing ellipsis when truncated), stripping ANSI escapes,
// control characters, bidi overrides, and zero-width characters.
func passivePreview(s string, maxRunes int) (string, bool) {
	if maxRunes <= 0 {
		return "", false
	}
	s = strings.ToValidUTF8(s, "")
	s = passiveAnsiRe.ReplaceAllString(s, "")
	clean := make([]rune, 0, min(len(s), maxRunes+1))
	space := false
	for _, r := range s {
		if isStripRune(r) || unicode.IsSpace(r) {
			if unicode.IsSpace(r) && len(clean) > 0 {
				space = true
			}
			continue
		}
		if space {
			clean = append(clean, ' ')
			space = false
			if len(clean) > maxRunes {
				break
			}
		}
		clean = append(clean, r)
		if len(clean) > maxRunes {
			break
		}
	}
	if len(clean) <= maxRunes {
		return string(clean), false
	}
	if maxRunes == 1 {
		return "…", true
	}
	return string(clean[:maxRunes-1]) + "…", true
}

func isStripRune(r rune) bool {
	if r < 0x20 || r == 0x7f || (r >= 0x80 && r < 0xa0) {
		return true
	}
	if (r >= 0x202a && r <= 0x202e) || (r >= 0x2066 && r <= 0x2069) || r == 0x200e || r == 0x200f || r == 0x061c {
		return true
	}
	return r == 0x200b || r == 0x200c || r == 0x200d || r == 0x2060 || r == 0xfeff
}

func (m managed) printDrainedForTurn(drained, passive []map[string]any, rem DrainRemaining, asJSON bool) error {
	total := len(drained) + len(passive)
	if asJSON {
		b, err := json.MarshalIndent(map[string]any{
			"drained":   drained,
			"passive":   passive,
			"count":     total,
			"remaining": rem,
		}, "", "  ")
		if err != nil {
			return err
		}
		_, err = fmt.Fprintf(m.stdout, "%s\n", b)
		return err
	}
	remTotal := rem.Urgent + rem.Eligible + rem.Passive
	if total == 0 && remTotal == 0 {
		return nil
	}
	field := func(item map[string]any, k string) string {
		if v, ok := item[k].(string); ok && v != "" {
			return v
		}
		return "-"
	}
	if total > 0 {
		fmt.Fprintf(m.stdout, "[AMQ] %d new message(s) for %s:\n\n", total, m.me())
	}
	for _, it := range drained {
		fmt.Fprintf(m.stdout, "- From: %s\n  Thread: %s\n  ID: %s\n  Subject: %s\n  Priority: %s\n  Kind: %s\n  Created: %s\n  Body:\n%s\n\n---\n",
			field(it, "from"), field(it, "thread"), field(it, "id"), field(it, "subject"), field(it, "priority"), field(it, "kind"), field(it, "created"),
			strings.TrimRight(field(it, "body"), "\n"))
	}
	if len(passive) > 0 {
		fmt.Fprintf(m.stdout, "[AMQ] %d passive message(s), as a digest:\n\n", len(passive))
		for _, it := range passive {
			fmt.Fprintf(m.stdout, "- From: %s\n  Thread: %s\n  ID: %s\n  Subject: %s\n  Priority: %s\n  Kind: %s\n  Preview: %s\n  Read: %s\n---\n",
				field(it, "from"), field(it, "thread"), field(it, "id"), field(it, "subject"), field(it, "priority"), field(it, "kind"),
				field(it, "preview"), field(it, "read"))
		}
	}
	fmt.Fprintf(m.stdout, "[AMQ] Unread: %d urgent, %d other wake-eligible, %d passive.\n", rem.Urgent, rem.Eligible, rem.Passive)
	return nil
}

// afterAdmit runs between a managed drain's gate and its consumption; tests
// deliver mail there.
var afterAdmit = func() {}

// consume reads the messages ids (up to limit; 0 is no limit) still in the
// caller's inbox/new, and no other. On a failure it returns what it drained
// before it.
func (m managed) consume(ctx context.Context, ids []string, limit int, withBody bool) ([]map[string]any, int, error) {
	drained := []map[string]any{}
	inbox := amq.Inbox(m.root, m.me())
	nextIdx := 0
	for nextIdx < len(ids) {
		if limit > 0 && len(drained) >= limit {
			break
		}
		capWave := len(ids) - nextIdx
		if limit > 0 {
			capWave = min(capWave, limit-len(drained))
		}
		wave := make([]string, 0, capWave)
		for nextIdx < len(ids) && (limit == 0 || len(wave) < limit-len(drained)) {
			id := ids[nextIdx]
			nextIdx++
			// Still unread: amq read also finds a copy a raw drain moved to
			// inbox/cur, which is not this drain's to report.
			if _, err := os.Stat(filepath.Join(inbox, id+".md")); err != nil {
				continue
			}
			wave = append(wave, id)
		}
		if len(wave) == 0 {
			break
		}
		results := m.readWave(ctx, wave)
		var firstFail *drainReadResult
		for k := range results {
			res := &results[k]
			if res.err != nil && firstFail == nil {
				firstFail = res
			}
			if !res.attempted || res.gone || res.err != nil {
				continue
			}
			item := res.header
			delete(item, "schema")
			if withBody {
				item["body"] = res.body
			}
			item["moved_to_cur"] = true
			drained = append(drained, item)
		}
		if firstFail != nil {
			if len(firstFail.stderr) > 0 {
				_, _ = m.stderr.Write(firstFail.stderr)
			}
			return drained, firstFail.code, firstFail.err
		}
	}
	return drained, 0, nil
}

// printDrained writes drained as amq drain does: JSON {drained, count}, or
// one block per message, and nothing when there is none.
func (m managed) printDrained(drained []map[string]any, withBody, asJSON bool) error {
	if asJSON {
		b, err := json.MarshalIndent(map[string]any{"drained": drained, "count": len(drained)}, "", "  ")
		if err != nil {
			return err
		}
		_, err = fmt.Fprintf(m.stdout, "%s\n", b)
		return err
	}
	if len(drained) == 0 {
		return nil
	}
	field := func(item map[string]any, k string) string {
		if v, ok := item[k].(string); ok && v != "" {
			return v
		}
		return "-"
	}
	fmt.Fprintf(m.stdout, "[AMQ] %d new message(s) for %s:\n\n", len(drained), m.me())
	for _, it := range drained {
		fmt.Fprintf(m.stdout, "- From: %s\n  Thread: %s\n  ID: %s\n  Subject: %s\n  Priority: %s\n  Kind: %s\n  Created: %s\n",
			field(it, "from"), field(it, "thread"), field(it, "id"), field(it, "subject"), field(it, "priority"), field(it, "kind"), field(it, "created"))
		if withBody {
			fmt.Fprintf(m.stdout, "  Body:\n%s\n\n---\n", strings.TrimRight(field(it, "body"), "\n"))
		}
	}
	return nil
}

// trace joins amq's evidence for a message the caller may read, and shows
// only the evidence the gateway scopes to it (traceScope). amq trace takes
// the id before its flags.
func (m managed) trace(ctx context.Context, args []string) (int, error) {
	fs := newMailFlags("trace <message-id>", m.stdout)
	var id string
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		id, args = args[0], args[1:]
	}
	asJSON := fs.Bool("json", false, "Emit JSON output")
	fs.Bool("follow", false, "Follow recipient delivery evidence")
	from := fs.String("from", "", "Sender whose outbox to inspect with --follow")
	if help, err := parseMailFlags(fs, args); help || err != nil {
		if help {
			return 0, nil
		}
		return 2, err
	}
	if id == "" {
		return 2, fmt.Errorf("%w: trace needs a message id first", ErrUsage)
	}
	msg, err := m.readable(ctx, id)
	if err != nil {
		return 1, err
	}
	if *from != "" && *from != m.me() && *from != msg.header.From {
		return 1, fmt.Errorf("%w: --from %s is not the traced message's sender", ErrRefused, *from)
	}
	var out, errb bytes.Buffer
	code, err := m.e.AMQ.Run(ctx, nil, &out, &errb, append([]string{"trace", id, "--root", m.root, "--json"}, mailFlagArgs(fs, "follow", "from")...)...)
	if err != nil || code != 0 {
		_, _ = m.stderr.Write(errb.Bytes())
		return code, err
	}
	var doc any
	if err := json.Unmarshal(out.Bytes(), &doc); err != nil {
		return 1, fmt.Errorf("decode amq trace: %w", err)
	}
	doc = traceScope{m: m, traced: msg}.filter(doc)
	if *asJSON {
		b, err := json.MarshalIndent(doc, "", "  ")
		if err != nil {
			return 1, err
		}
		_, err = fmt.Fprintf(m.stdout, "%s\n", b)
		return 0, err
	}
	return 0, renderTrace(m.stdout, doc)
}

// thread shows the messages of a thread in the caller's own mailbox that
// the gateway lets it see, read by exact id.
func (m managed) thread(ctx context.Context, args []string) (int, error) {
	fs := newMailFlags("thread", m.stdout)
	thread := fs.String("id", "", "Thread ID")
	only := fs.String("message-ids", "", "Exact message IDs, comma-separated")
	limit := fs.Int("limit", 0, "Max messages; 0 means no limit")
	fs.Bool("include-body", false, "Include message bodies")
	fs.Bool("json", false, "Emit JSON output")
	fs.Bool("strict", false, "Error on unknown handles")
	if help, err := parseMailFlags(fs, args); help || err != nil {
		if help {
			return 0, nil
		}
		return 2, err
	}
	if *thread == "" {
		return 2, fmt.Errorf("%w: thread needs --id", ErrUsage)
	}
	if *limit < 0 {
		return 2, fmt.Errorf("%w: --limit must not be negative", ErrUsage)
	}
	restricted := mailFlagPresent(fs, "message-ids")
	want := map[string]bool{}
	for _, id := range strings.Split(*only, ",") {
		want[strings.TrimSpace(id)] = true
	}
	if _, err := m.e.admit(ctx, m.rec); err != nil {
		return 1, err
	}
	var ids []string
	for _, box := range []amq.Box{amq.BoxUnread, amq.BoxDrained, amq.BoxSent} {
		boxIDs, err := amq.IDs(m.root, m.me(), box)
		if err != nil {
			return 1, err
		}
		for _, id := range boxIDs {
			if restricted && !want[id] {
				continue
			}
			h, err := amq.ReadHeader(m.root, m.me(), box, id)
			if err != nil || h.Thread != *thread {
				continue
			}
			if m.e.exposed(m.rec.Handle, located{id: id, box: box, header: h}) == nil && !slices.Contains(ids, id) {
				ids = append(ids, id)
			}
		}
	}
	if len(ids) == 0 {
		return 3, fault.New(fault.NotFound, "no message of thread %s that %s may read", *thread, m.me()).With("kind", "thread")
	}
	return m.run(ctx, "thread", "--me", m.me(), "--id", *thread, "--agents", m.me(), "--message-ids", strings.Join(ids, ","), mailFlagArgs(fs, "limit", "include-body", "json", "strict"))
}

// dlq lets list, retry, and purge through: the list holds no sender or
// subject, and a retried message meets the arrival gate again. read shows a
// dead letter's body, so the gateway judges its original header; one whose
// header cannot be read names no sender and is refused.
func (m managed) dlq(ctx context.Context, args []string) (int, error) {
	if len(args) == 0 {
		return 2, fmt.Errorf("%w: dlq needs a subcommand (list, read, retry, purge)", ErrUsage)
	}
	if args[0] == "-h" || args[0] == "--help" {
		_, err := parseMailFlags(newMailFlags("dlq <list|read|retry|purge>", m.stdout), args)
		if err != nil {
			return 2, err
		}
		return 0, nil
	}
	sub, args := args[0], args[1:]
	fs := newMailFlags("dlq "+sub, m.stdout)
	var id string
	switch sub {
	case "list":
		fs.Bool("new", false, "List unread dead letters")
		fs.Bool("cur", false, "List inspected dead letters")
	case "read", "retry":
		fs.StringVar(&id, "id", "", "Dead letter ID")
		if sub == "retry" {
			fs.Bool("all", false, "Retry all dead letters")
			fs.Bool("force", false, "Retry beyond max retries")
		}
	case "purge":
		fs.String("older-than", "", "Only purge dead letters older than this duration")
		fs.Bool("dry-run", false, "Show what would be removed")
		fs.Bool("yes", false, "Skip confirmation")
	default:
		return 2, fmt.Errorf("%w: unknown dlq subcommand %q", ErrUsage, sub)
	}
	fs.Bool("json", false, "Emit JSON output")
	fs.Bool("strict", false, "Error on unknown handles")
	if help, err := parseMailFlags(fs, args); help || err != nil {
		if help {
			return 0, nil
		}
		return 2, err
	}
	if sub == "read" {
		if id == "" {
			return 2, fmt.Errorf("%w: dlq read needs --id", ErrUsage)
		}
		var hdr amq.Header
		var err error
		for _, box := range []amq.Box{amq.BoxDLQNew, amq.BoxDLQCur} {
			if hdr, err = amq.ReadDLQHeader(m.root, m.me(), box, id); err == nil {
				break
			}
		}
		if err != nil {
			return 1, fmt.Errorf("%w: dead letter %s names no sender the gateway can judge: %v", ErrRefused, id, err)
		}
		if err := m.e.exposed(m.rec.Handle, located{id: id, box: amq.BoxDLQNew, header: hdr}); err != nil {
			return 1, err
		}
	}
	child := append([]string{"dlq", sub, "--root", m.root, "--me", m.me()}, mailFlagArgs(fs, "id", "new", "cur", "all", "force", "older-than", "dry-run", "yes", "json", "strict")...)
	return m.e.AMQ.Run(ctx, m.stdin, m.stdout, m.stderr, child...)
}

// list lists the caller's inbox as JSON, without the messages the gateway
// would not let it read.
func (m managed) list(ctx context.Context, args []string) (int, error) {
	fs := newMailFlags("list", m.stdout)
	fs.Bool("json", false, "Emit JSON output")
	fs.Bool("new", false, "List unread messages")
	fs.Bool("cur", false, "List drained messages")
	fs.Bool("strict", false, "Error on unknown handles")
	fs.String("from", "", "Filter by sender")
	fs.String("kind", "", "Filter by kind")
	fs.String("priority", "", "Filter by priority")
	fs.Int("limit", 0, "Max messages; 0 means no limit")
	fs.Int("offset", 0, "Offset into sorted results")
	var labels []string
	fs.Func("label", "Filter by label; repeatable", func(label string) error { labels = append(labels, label); return nil })
	if help, err := parseMailFlags(fs, args); help || err != nil {
		if help {
			return 0, nil
		}
		return 2, err
	}
	forwarded := mailFlagArgs(fs, "new", "cur", "strict", "from", "kind", "priority", "limit", "offset")
	for _, label := range labels {
		forwarded = append(forwarded, "--label="+label)
	}
	if _, err := m.e.admit(ctx, m.rec); err != nil {
		return 1, err
	}
	var out, errb bytes.Buffer
	code, err := m.e.AMQ.Run(ctx, nil, &out, &errb, append([]string{"list", "--root", m.root, "--me", m.me(), "--json"}, forwarded...)...)
	if err != nil || code != 0 {
		_, _ = m.stderr.Write(errb.Bytes())
		return code, err
	}
	var entries []map[string]any
	if err := json.Unmarshal(out.Bytes(), &entries); err != nil {
		return 1, fmt.Errorf("decode amq list: %w", err)
	}
	shown := []map[string]any{}
	for _, en := range entries {
		id, _ := en["id"].(string)
		box := amq.BoxDrained
		if en["box"] == "new" {
			box = amq.BoxUnread
		}
		h, err := amq.ReadHeader(m.root, m.me(), box, id)
		if err != nil || m.e.exposed(m.rec.Handle, located{id: id, box: box, header: h}) != nil {
			continue
		}
		shown = append(shown, en)
	}
	b, err := json.MarshalIndent(shown, "", "  ")
	if err != nil {
		return 1, err
	}
	_, err = fmt.Fprintf(m.stdout, "%s\n", b)
	return 0, err
}

// PostPreview is what a send or reply would do: from whom, to whom, and the
// gateway's decision on each recipient. Nothing is sent or recorded.
type PostPreview struct {
	Verb       string              `json:"verb"`
	From       core.Handle         `json:"from"`
	ReplyTo    string              `json:"reply_to,omitempty"`
	Recipients []RecipientDecision `json:"recipients"`
}

// RecipientDecision is the gateway's decision on one recipient.
type RecipientDecision struct {
	Handle core.Handle `json:"handle"`
	Allow  bool        `json:"allow"`
	Reason string      `json:"reason"`
}

// PostPreviewOptions configures PreviewPostWithOptions.
type PostPreviewOptions struct {
	To          []core.Handle
	ReplyTo     string
	HasReminder bool
}

// PreviewPost judges, as a send (to) or a reply (replyTo) by the agent in
// loc would be judged, every recipient, and sends nothing: `mail send
// --dry-run` and `mail reply --dry-run`. A refusal is the error the send
// would return, with the preview.
func (e Env) PreviewPost(loc Location, to []core.Handle, replyTo string) (PostPreview, error) {
	return e.PreviewPostWithOptions(loc, PostPreviewOptions{To: to, ReplyTo: replyTo})
}

// PreviewPostWithOptions is PreviewPost with additional send options such as
// whether --follow-up or --news-within reminders are requested.
func (e Env) PreviewPostWithOptions(loc Location, opt PostPreviewOptions) (PostPreview, error) {
	rec, ok, err := e.agentIn(loc)
	if err != nil {
		return PostPreview{}, err
	}
	if !ok || !rec.Live() {
		return PostPreview{}, fault.New(fault.NoIdentity, "no AMQ identity for this pane")
	}
	to, replyTo := opt.To, opt.ReplyTo
	p := PostPreview{Verb: "send", From: rec.Handle, Recipients: []RecipientDecision{}}
	op := core.Operation{Kind: core.OpSend}
	from, err := e.endpointOf(rec.Handle)
	if err != nil {
		return p, err
	}
	if replyTo != "" {
		p.Verb, p.ReplyTo, op.Kind = "reply", replyTo, core.OpReply
		orig, ok, err := e.findMessage(rec.Handle, replyTo)
		if err != nil {
			return p, err
		}
		if !ok {
			return p, fault.New(fault.NotFound, "no message %s in the mailbox of %s", replyTo, rec.Handle).With("kind", "message")
		}
		if err := e.exposed(rec.Handle, orig); err != nil {
			return p, err
		}
		to = []core.Handle{core.Handle(orig.header.From)}
		if orig.box == amq.BoxSent {
			to = handles(orig.header.To)
		}
	}
	if _, err := validateReminderSend(rec, to, opt.HasReminder); err != nil {
		return p, err
	}
	links, err := e.Store.Links()
	if err != nil {
		return p, err
	}
	var refusal error
	for _, h := range to {
		ep, err := e.endpointOf(h)
		if err != nil {
			return p, err
		}
		d := core.CanExchange(from, ep, op, links)
		p.Recipients = append(p.Recipients, RecipientDecision{Handle: h, Allow: d.Allow, Reason: d.Reason})
		if !d.Allow && refusal == nil {
			refusal = refusedSend(from, ep, d)
		}
	}
	return p, refusal
}
