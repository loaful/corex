package amq

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
)

// Fake is a test double for the adapter's Queue. It writes the mailbox files
// amq writes (meta/config.json, agents/<h>/{inbox,outbox,dlq,receipts},
// .wake.settings), so the package's readers see what amq would leave, and it
// keeps wakers in memory.
//
// It does not do what only amq can: it starts no waker process, so no
// doorbell is injected; it computes no open obligations (ThreadOpen fails with
// ErrNotEmulated unless a test sets OpenObligations); it derives no priority
// defaults from a kind (though replies persist their effective kind and enforce
// amq 0.280.0's status --notify and non-urgent done-passive rules); and it runs
// none of amq's own verbs (Run fails with exit status 2).
// A test that needs those runs against amq itself (CLI). The contract tests
// in this package run the same scenarios against both, so the two cannot
// drift apart unnoticed.
type Fake struct {
	// Fail, when set, is asked at each step amq would run, named after amq's
	// command ("init", "send", "reply", "wake check", "wake start",
	// "wake repair", "wake retire", "wake config", "thread open", "thread",
	// "cleanup", "cleanup history");
	// a non-nil error fails that step, as a failing amq command would.
	Fail func(op string, args []string) error
	// OpenObligations, when set, is what ThreadOpen reports: a test states
	// the obligations of its world, because the fake cannot compute them.
	OpenObligations *OpenObligations

	st *fakeState
}

// fakeState is what a Fake and the copies WithFail makes share: one mailbox
// root's wakers, as one amq install has.
type fakeState struct {
	mu     sync.Mutex
	wakers map[string]*WakeState
	seq    int
}

var fakeInit sync.Mutex

func (f *Fake) state() *fakeState {
	fakeInit.Lock()
	defer fakeInit.Unlock()
	if f.st == nil {
		f.st = &fakeState{wakers: map[string]*WakeState{}}
	}
	return f.st
}

// WithFail is a Fake sharing f's wakers whose steps fail as fail says, the
// way a wrapper script around one amq install fails some of its commands.
func (f *Fake) WithFail(fail func(op string, args []string) error) *Fake {
	return &Fake{Fail: fail, OpenObligations: f.OpenObligations, st: f.state()}
}

// ErrNotEmulated is what Fake returns for an operation only amq performs.
var ErrNotEmulated = errors.New("amq.Fake does not emulate this; the test needs real amq")

func (f *Fake) fail(op string, args ...string) error {
	if f.Fail == nil {
		return nil
	}
	return f.Fail(op, args)
}

// EnsureMailbox registers handle in root's meta/config.json and makes its
// mailbox, as `amq init --add` does (a plain `amq init` for a root with no
// queue yet): the roster keeps its order and every key it has, a new handle
// goes at its end, and only handle's mailbox (and the reserved user's) is
// made, never another removed one. Like the CLI's, it runs that "init" step
// only when the handle is unlisted or its mailbox is missing.
func (f *Fake) EnsureMailbox(ctx context.Context, root, handle string) error {
	fs := f.state()
	fs.mu.Lock()
	defer fs.mu.Unlock()
	path := configPath(root)
	b, err := os.ReadFile(path)
	if err == nil && listed(b, handle) && mailboxPresent(root, handle) {
		return nil
	}
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := f.fail("init", root, handle); err != nil {
		return err
	}
	cfg := map[string]any{"version": 1, "created_utc": time.Now().UTC().Format(time.RFC3339), "agents": []any{}}
	if b != nil {
		// Numbers stay as amq wrote them, however large.
		d := json.NewDecoder(bytes.NewReader(b))
		d.UseNumber()
		if err := d.Decode(&cfg); err != nil {
			return fmt.Errorf("decode %s: %w", path, err)
		}
	}
	agents, _ := cfg["agents"].([]any)
	known := b != nil && slices.Contains(agents, any(handle))
	for _, h := range []string{handle, "user"} {
		for _, d := range []string{"inbox/new", "inbox/cur", "inbox/tmp", "outbox/sent", "dlq/new", "dlq/cur", "receipts"} {
			if err := os.MkdirAll(filepath.Join(root, "agents", h, d), 0o700); err != nil {
				return err
			}
		}
	}
	if known {
		return nil
	}
	cfg["agents"] = append(agents, handle)
	return writeJSON(path, cfg)
}

// Post sends or replies (verb) with amq's flags and returns what amq --json
// reports. An unknown flag is an error, so a caller using a flag the fake
// does not know fails loudly instead of being half-emulated.
func (f *Fake) Post(ctx context.Context, root, verb string, args ...string) (Sent, []byte, error) {
	if err := f.fail(verb, args...); err != nil {
		return Sent{}, nil, err
	}
	fl, err := postFlags(verb, args)
	if err != nil {
		return Sent{}, nil, err
	}
	fs := f.state()
	fs.mu.Lock()
	defer fs.mu.Unlock()
	h := Header{
		Schema:   MailboxSchema,
		From:     fl["me"],
		Subject:  strings.TrimSpace(fl["subject"]),
		Priority: strings.TrimSpace(fl["priority"]),
		Kind:     strings.TrimSpace(fl["kind"]),
		Notify:   fl["notify"],
		Labels:   ParseLabels(fl["labels"]),
	}
	if h.Notify != "" && h.Notify != "wake" && h.Notify != "passive" {
		return Sent{}, nil, fmt.Errorf("--notify must be one of: wake, passive")
	}
	if h.Priority == "urgent" && h.Notify == "passive" {
		return Sent{}, nil, errors.New("--priority urgent cannot be combined with --notify passive")
	}
	var followUp, newsWithin time.Duration
	if v := fl["follow-up"]; v != "" {
		d, err := time.ParseDuration(v)
		if err != nil || d < 0 {
			return Sent{}, nil, fmt.Errorf("--follow-up must be a non-negative duration: %q", v)
		}
		followUp = d
	}
	if v := fl["news-within"]; v != "" {
		d, err := time.ParseDuration(v)
		if err != nil || d < 0 {
			return Sent{}, nil, fmt.Errorf("--news-within must be a non-negative duration: %q", v)
		}
		newsWithin = d
	}
	remNotify := fl["reminder-notify"]
	if remNotify != "" {
		if remNotify != "wake" && remNotify != "passive" {
			return Sent{}, nil, fmt.Errorf("--reminder-notify must be one of: wake, passive")
		}
		if followUp <= 0 && newsWithin <= 0 {
			return Sent{}, nil, errors.New("--reminder-notify needs --follow-up or --news-within")
		}
	}
	var refs []string
	switch verb {
	case "send":
		if _, err := ResolveStatusNotify("send", h.Kind, "", h.Priority, h.Notify, h.Labels); err != nil {
			return Sent{}, nil, err
		}
		for _, to := range strings.Split(fl["to"], ",") {
			if to = strings.TrimSpace(to); to != "" && !slices.Contains(h.To, to) {
				if to == h.From && fl["allow-self"] != "true" {
					return Sent{}, nil, fmt.Errorf("refusing send: recipient %q matches the sender", to)
				}
				h.To = append(h.To, to)
			}
		}
		if len(h.To) == 0 {
			return Sent{}, nil, errors.New("send needs --to")
		}
		h.Thread = strings.TrimSpace(fl["thread"])
		if h.Thread == "" {
			if len(h.To) > 1 {
				return Sent{}, nil, errors.New("--thread is required when sending to multiple recipients")
			}
			h.Thread = P2PThread(h.From, h.To)
		}
	case "reply":
		orig, box, err := findMessage(root, h.From, fl["id"])
		if err != nil {
			return Sent{}, nil, err
		}
		h.Kind = EffectiveReplyKind(h.Kind, orig.Kind)
		resolvedNotify, err := ResolveStatusNotify("reply", h.Kind, orig.Kind, h.Priority, h.Notify, h.Labels)
		if err != nil {
			return Sent{}, nil, err
		}
		h.Notify = resolvedNotify
		if box == BoxSent && len(orig.To) > 0 {
			h.To = []string{orig.To[0]}
		} else {
			h.To = []string{orig.From}
		}
		h.Thread = orig.Thread
		if h.Subject == "" {
			h.Subject = ReplySubject(orig.Subject)
		}
		refs = []string{orig.ID}
	default:
		return Sent{}, nil, fmt.Errorf("amq.Fake.Post: unknown verb %q", verb)
	}
	if followUp > 0 && len(h.To) != 1 {
		return Sent{}, nil, fmt.Errorf("--follow-up requires exactly one recipient (got %d)", len(h.To))
	}
	if newsWithin > 0 && len(h.To) != 1 {
		return Sent{}, nil, fmt.Errorf("--news-within requires exactly one recipient (got %d)", len(h.To))
	}
	if r := fl["refs"]; r != "" {
		refs = append(refs, strings.Split(r, ",")...)
	}
	if c := fl["context"]; c != "" {
		if err := json.Unmarshal([]byte(c), &h.Context); err != nil {
			return Sent{}, nil, fmt.Errorf("--context must be a JSON object: %w", err)
		}
	}
	// A Poster's body is the text to send (CLI.Post passes it on stdin),
	// never amq's @FILE syntax.
	body := fl["body"]
	now := time.Now().UTC()
	fs.seq++
	h.ID = fmt.Sprintf("%s.%03dZ_pid%d_%08x", now.Format("2006-01-02T15-04-05"), now.Nanosecond()/1e6, os.Getpid(), fs.seq)
	h.Created = now
	if followUp > 0 {
		due := now.Add(followUp).Truncate(time.Second)
		h.ReplyBy = &due
	}
	if newsWithin > 0 {
		due := now.Add(newsWithin).Truncate(time.Second)
		h.NewsBy = &due
	}
	file := messageFile(h, refs, body)
	for _, to := range h.To {
		if err := writeFile(filepath.Join(root, "agents", to, "inbox", "new", h.ID+".md"), file); err != nil {
			return Sent{}, nil, err
		}
	}
	if err := writeFile(filepath.Join(root, "agents", h.From, "outbox", "sent", h.ID+".md"), file); err != nil {
		return Sent{}, nil, err
	}
	s := Sent{ID: h.ID, To: h.To, Thread: h.Thread}
	resp := map[string]any{"id": s.ID, "to": s.To, "thread": s.Thread, "subject": h.Subject, "root": root}
	if h.ReplyBy != nil {
		fs.seq++
		nid := fmt.Sprintf("%s.%03dZ_pid%d_%08x", now.Format("2006-01-02T15-04-05"), now.Nanosecond()/1e6, os.Getpid(), fs.seq)
		s.FollowUp = &SentReminder{Due: h.ReplyBy.Format(time.RFC3339), After: followUp.String(), NoticeID: nid, Notify: remNotify}
		fu := map[string]any{"due": s.FollowUp.Due, "after": s.FollowUp.After, "notice_id": nid}
		if remNotify != "" {
			fu["notify"] = remNotify
		}
		resp["follow_up"] = fu
	}
	if h.NewsBy != nil {
		fs.seq++
		nid := fmt.Sprintf("%s.%03dZ_pid%d_%08x", now.Format("2006-01-02T15-04-05"), now.Nanosecond()/1e6, os.Getpid(), fs.seq)
		s.News = &SentReminder{Due: h.NewsBy.Format(time.RFC3339), After: newsWithin.String(), NoticeID: nid, Notify: remNotify}
		nw := map[string]any{"due": s.News.Due, "after": s.News.After, "notice_id": nid}
		if remNotify != "" {
			nw["notify"] = remNotify
		}
		resp["news"] = nw
	}
	out, _ := json.Marshal(resp)
	if w := fl["wait-for"]; w != "" {
		// Nothing drains while the fake waits, so a wait always times out,
		// after delivering, as amq's does when no one drains in time.
		return s, out, fmt.Errorf("amq %s: delivered %s, but --wait-for %s timed out", verb, s.ID, w)
	}
	return s, out, nil
}

// postFlags parses the flags of amq send and reply that the adapter passes.
func postFlags(verb string, args []string) (map[string]string, error) {
	known := map[string]bool{
		"me": true, "subject": true, "body": true, "kind": true, "priority": true,
		"notify": true, "follow-up": true, "news-within": true, "reminder-notify": true,
		"labels": true, "context": true, "refs": true, "wait-for": true, "wait-timeout": true,
	}
	switch verb {
	case "send":
		known["to"], known["thread"], known["allow-self"] = true, true, true
	case "reply":
		known["id"] = true
	}
	boolean := map[string]bool{"allow-self": true}
	fl := map[string]string{}
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--json" {
			continue
		}
		name, value, inline := strings.Cut(strings.TrimLeft(a, "-"), "=")
		if !strings.HasPrefix(a, "-") || !known[name] {
			return nil, fmt.Errorf("amq.Fake %s: unknown argument %q", verb, a)
		}
		if boolean[name] {
			if !inline {
				value = "true"
			}
			fl[name] = value
			continue
		}
		if !inline {
			if i+1 >= len(args) {
				return nil, fmt.Errorf("amq.Fake %s: --%s needs a value", verb, name)
			}
			i++
			value = args[i]
		}
		fl[name] = value
	}
	if fl["me"] == "" {
		return nil, fmt.Errorf("amq.Fake %s: --me is required", verb)
	}
	return fl, nil
}

func messageFile(h Header, refs []string, body string) string {
	head := map[string]any{"schema": h.Schema, "id": h.ID, "from": h.From, "to": h.To, "thread": h.Thread, "subject": h.Subject, "created": h.Created}
	if h.Priority != "" {
		head["priority"] = h.Priority
	}
	if h.Kind != "" {
		head["kind"] = h.Kind
	}
	if h.Notify != "" {
		head["notify"] = h.Notify
	}
	if h.ReplyBy != nil {
		head["reply_by"] = h.ReplyBy.UTC().Format(time.RFC3339)
	}
	if h.NewsBy != nil {
		head["news_by"] = h.NewsBy.UTC().Format(time.RFC3339)
	}
	if len(h.Labels) > 0 {
		head["labels"] = h.Labels
	}
	if len(h.Context) > 0 {
		head["context"] = h.Context
	}
	if len(refs) > 0 {
		head["refs"] = refs
	}
	b, _ := json.MarshalIndent(head, "", "  ")
	if body != "" && !strings.HasSuffix(body, "\n") {
		body += "\n"
	}
	return "---json\n" + string(b) + "\n---\n" + body
}

// findMessage finds id in handle's received or sent mail.
func findMessage(root, handle, id string) (Header, Box, error) {
	for _, box := range []Box{BoxUnread, BoxDrained, BoxSent} {
		h, err := ReadHeader(root, handle, box, id)
		if err == nil {
			return h, box, nil
		}
	}
	return Header{}, "", fmt.Errorf("message %s not found for %s", id, handle)
}

// ConfigureHolds writes handle's .wake.settings as `amq wake config` does.
func (f *Fake) ConfigureHolds(ctx context.Context, root, handle string, normal, low time.Duration) error {
	if err := f.fail("wake config", root, handle); err != nil {
		return err
	}
	settings := map[string]string{}
	if normal > 0 || low > 0 {
		settings["hold_normal"], settings["hold_low"] = normal.String(), low.String()
	}
	return writeJSON(filepath.Join(root, "agents", handle, ".wake.settings"), map[string]any{"schema": 1, "settings": settings})
}

func wakerKey(root, handle string) string { return canonPath(root) + "\x00" + handle }

// Ensure leaves one live waker for w with w's target, deciding as Ensure does
// with amq: keep a matching live one, repair a stale one with the same target,
// replace anything else. No process is started.
func (f *Fake) Ensure(ctx context.Context, w Waker, logDir string) (WakeState, WakeDecision, error) {
	if err := f.fail("wake check", w.Root, w.Handle); err != nil {
		return WakeState{}, 0, err
	}
	fs := f.state()
	fs.mu.Lock()
	defer fs.mu.Unlock()
	want := w.Target()
	st := fs.waker(w.Root, w.Handle)
	decision := DecideWake(st, want)
	switch decision {
	case DecisionKeep:
		return st, decision, nil
	case DecisionRepair:
		if err := f.fail("wake repair", w.Root, w.Handle); err != nil {
			return WakeState{}, decision, err
		}
		// A repair restarts the waker's process, so amq checks the injector
		// again: a stale lock whose injector became unusable stays dead.
		if err := launchable(w.InjectVia); err != nil {
			return WakeState{}, decision, fmt.Errorf("waker for %s not live: %w", w.Handle, err)
		}
		fs.seq++
		rep := fs.wakers[wakerKey(w.Root, w.Handle)]
		rep.Live, rep.Status, rep.PID = true, "valid", 100000+fs.seq
	default:
		if err := f.fail("wake retire", w.Root, w.Handle); err != nil {
			return WakeState{}, decision, err
		}
		delete(fs.wakers, wakerKey(w.Root, w.Handle))
		if err := f.fail("wake start", w.Root, w.Handle); err != nil {
			return WakeState{}, decision, err
		}
		if err := launchable(w.InjectVia); err != nil {
			return WakeState{}, decision, fmt.Errorf("waker for %s not live: %w", w.Handle, err)
		}
		fs.seq++
		fs.wakers[wakerKey(w.Root, w.Handle)] = &WakeState{Status: "valid", Live: true, PID: 100000 + fs.seq, Generation: fmt.Sprintf("fake-%d", fs.seq), Target: want, HasTarget: true}
	}
	return fs.waker(w.Root, w.Handle), decision, nil
}

func (fs *fakeState) waker(root, handle string) WakeState {
	if s, ok := fs.wakers[wakerKey(root, handle)]; ok {
		return *s
	}
	return WakeState{Status: "missing"}
}

func (f *Fake) WakeCheck(ctx context.Context, root, handle string) (WakeState, error) {
	if err := f.fail("wake check", root, handle); err != nil {
		return WakeState{}, err
	}
	return f.Waker(root, handle), nil
}

// Waker is handle's waker as the fake holds it, for a test to look at.
func (f *Fake) Waker(root, handle string) WakeState {
	fs := f.state()
	fs.mu.Lock()
	defer fs.mu.Unlock()
	return fs.waker(root, handle)
}

// Kill makes handle's waker die, leaving its lock stale, as a killed amq wake
// does.
func (f *Fake) Kill(root, handle string) {
	fs := f.state()
	fs.mu.Lock()
	defer fs.mu.Unlock()
	if s, ok := fs.wakers[wakerKey(root, handle)]; ok {
		s.Live, s.Status, s.PID = false, "stale", 0
	}
}

// Ring makes handle's live waker answer no check, as one whose loop rings a
// doorbell, until on is false.
func (f *Fake) Ring(root, handle string, on bool) {
	fs := f.state()
	fs.mu.Lock()
	defer fs.mu.Unlock()
	if s, ok := fs.wakers[wakerKey(root, handle)]; ok && s.Live {
		s.Silent, s.Status = on, "valid"
		if on {
			s.Status = "degraded"
		}
	}
}

func (f *Fake) HoldsWakeLock(root, handle string) (bool, error) {
	return f.Waker(root, handle).Status != "missing", nil
}

func (f *Fake) RetireHandle(ctx context.Context, root, handle string) (bool, error) {
	if err := f.fail("wake check", root, handle); err != nil {
		return false, err
	}
	fs := f.state()
	fs.mu.Lock()
	defer fs.mu.Unlock()
	st := fs.waker(root, handle)
	if st.Status == "missing" || !wakes(st.Target, handle, root) {
		return false, nil
	}
	if err := f.fail("wake retire", root, handle); err != nil {
		return false, err
	}
	delete(fs.wakers, wakerKey(root, handle))
	return true, nil
}

// ThreadOpen reports the obligations a test set: computing them is amq's, so
// without them it fails rather than invent an answer.
func (f *Fake) ThreadOpen(ctx context.Context, root, me string, handles []string) (OpenObligations, error) {
	if err := f.fail("thread open", root, me); err != nil {
		return OpenObligations{}, err
	}
	if f.OpenObligations == nil {
		return OpenObligations{}, fmt.Errorf("amq thread open: %w", ErrNotEmulated)
	}
	return *f.OpenObligations, nil
}

// ThreadRead reads exactly ids of thread from the copies agents hold, failing
// the whole read when one is missing, as amq does.
func (f *Fake) ThreadRead(ctx context.Context, root, me, thread string, agents, ids []string) ([]ThreadMessage, error) {
	if err := f.fail("thread", root, me, thread); err != nil {
		return nil, err
	}
	var out []ThreadMessage
	for _, id := range ids {
		m, ok := readCopy(root, agents, id)
		if !ok || m.Thread != thread {
			return nil, fmt.Errorf("amq thread %s: message %s not found", thread, id)
		}
		out = append(out, m)
	}
	return out, nil
}

func readCopy(root string, agents []string, id string) (ThreadMessage, bool) {
	for _, a := range agents {
		for _, dir := range []string{"inbox/new", "inbox/cur", "outbox/sent"} {
			b, err := os.ReadFile(filepath.Join(root, "agents", a, dir, id+".md"))
			if err != nil {
				continue
			}
			h, err := readHeader(strings.NewReader(string(b)))
			if err != nil {
				continue
			}
			_, body, _ := strings.Cut(string(b), "\n---\n")
			return ThreadMessage{ID: h.ID, From: h.From, To: h.To, Thread: h.Thread, Subject: h.Subject, Created: h.Created, Body: body, Priority: h.Priority, Kind: h.Kind}, true
		}
	}
	return ThreadMessage{}, false
}

// Run fails: amq's own verbs (read, drain, thread, trace, dlq, list) are not
// emulated.
func (f *Fake) Run(ctx context.Context, stdin io.Reader, stdout, stderr io.Writer, args ...string) (int, error) {
	verb := ""
	if len(args) > 0 {
		verb = args[0]
	}
	return 2, fmt.Errorf("amq %s: %w", verb, ErrNotEmulated)
}

// launchable reports why amq would not run inject as a waker's injector: it
// must be an executable regular file that neither it nor its directory lets
// other users write (amq refuses --inject-via otherwise).
func launchable(inject string) error {
	st, err := os.Stat(inject)
	if err != nil {
		return err
	}
	if !st.Mode().IsRegular() || st.Mode().Perm()&0o111 == 0 {
		return fmt.Errorf("%s is not an executable file", inject)
	}
	if st.Mode().Perm()&0o022 != 0 {
		return fmt.Errorf("%s is writable by others", inject)
	}
	if dir, err := os.Stat(filepath.Dir(inject)); err != nil {
		return err
	} else if dir.Mode().Perm()&0o022 != 0 {
		return fmt.Errorf("%s is under a directory others can write", inject)
	}
	return nil
}

func writeJSON(path string, v any) error {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	return writeFile(path, string(b)+"\n")
}

// writeFile renames the file into place, as amq does, so a reader sees all of
// it or none.
func writeFile(path, content string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, []byte(content), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// RemoveMailbox removes handle's mailbox as `amq cleanup --mailbox` does:
// one holding unread or in-flight mail, a dead letter, or extension data, or
// held by a live waker, is kept with a refusal.
func (f *Fake) RemoveMailbox(ctx context.Context, root, handle string) (MailboxRemoval, error) {
	if err := f.fail("cleanup", root, handle); err != nil {
		return MailboxRemoval{}, err
	}
	fs := f.state()
	fs.mu.Lock()
	defer fs.mu.Unlock()
	dir := filepath.Join(root, "agents", handle)
	if _, err := os.Stat(dir); errors.Is(err, os.ErrNotExist) {
		return MailboxRemoval{Absent: true}, nil
	}
	for _, d := range []string{"inbox/new", "inbox/tmp", "dlq/new", "dlq/tmp", "dlq/cur", "extensions"} {
		if entries, err := os.ReadDir(filepath.Join(dir, d)); err == nil && len(entries) > 0 {
			return MailboxRemoval{Refusal: "mail_present"}, nil
		}
	}
	if fs.waker(root, handle).Live {
		return MailboxRemoval{Refusal: "wake_live"}, nil
	}
	if err := os.RemoveAll(dir); err != nil {
		return MailboxRemoval{}, err
	}
	return MailboxRemoval{Removed: true}, nil
}

// CleanupHistory bounds read/sent history under root as `amq cleanup
// --history-older-than` / `--history-max-size` does, leaving unread mail,
// dead letters (and their receipts), malformed history messages, extension
// data, and armed follow-ups untouched. Like the rest of Fake, it does not
// compute open thread obligations or scan unread bodies for `[image: <path>]`
// remote-file references (real amq tests cover those upstream contracts).
func (f *Fake) CleanupHistory(ctx context.Context, root string, olderThan time.Duration, maxSize string, dryRun bool) (HistoryCleanup, error) {
	if err := validateHistoryBounds(olderThan, maxSize); err != nil {
		return HistoryCleanup{}, err
	}
	var maxBytes int64
	if s := strings.TrimSpace(maxSize); s != "" {
		var err error
		maxBytes, err = parseHistorySize(s)
		if err != nil {
			return HistoryCleanup{}, err
		}
	}
	if err := f.fail("cleanup history", root, olderThan.String(), maxSize); err != nil {
		return HistoryCleanup{}, err
	}
	fs := f.state()
	fs.mu.Lock()
	defer fs.mu.Unlock()
	if _, err := os.Lstat(root); errors.Is(err, os.ErrNotExist) {
		return HistoryCleanup{}, nil
	} else if err != nil {
		return HistoryCleanup{}, err
	}
	if fi, err := os.Stat(root); err != nil {
		return HistoryCleanup{}, err
	} else if !fi.IsDir() {
		return HistoryCleanup{}, fmt.Errorf("delivery root %s is not a directory", root)
	}
	agentsDir := filepath.Join(root, "agents")
	agents, err := os.ReadDir(agentsDir)
	if errors.Is(err, os.ErrNotExist) {
		return HistoryCleanup{}, nil
	}
	if err != nil {
		return HistoryCleanup{}, err
	}
	now := time.Now().UTC()
	var res HistoryCleanup
	// remove removes path, or in a dry run names it.
	remove := func(path string, size int64) error {
		res.HistoryBytes += size
		if dryRun {
			res.Count++
			res.Candidates = append(res.Candidates, path)
			return nil
		}
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		res.Removed++
		return nil
	}
	type entry struct {
		path  string
		stamp time.Time
		size  int64
	}
	for _, ag := range agents {
		if !ag.IsDir() {
			continue
		}
		boxDir := filepath.Join(agentsDir, ag.Name())
		var items []entry
		for _, rel := range []string{"inbox/cur", "outbox/sent", "receipts", "remote-files"} {
			dir := filepath.Join(boxDir, rel)
			files, err := os.ReadDir(dir)
			if err != nil {
				continue
			}
			for _, fe := range files {
				if !fe.Type().IsRegular() {
					continue
				}
				if rel == "receipts" && strings.HasSuffix(fe.Name(), "__dlq.json") {
					continue
				}
				path := filepath.Join(dir, fe.Name())
				if (rel == "inbox/cur" || rel == "outbox/sent") && strings.HasSuffix(fe.Name(), ".md") {
					if _, herr := ReadFileHeader(path); herr != nil {
						continue
					}
				}
				info, err := fe.Info()
				if err != nil {
					continue
				}
				items = append(items, entry{
					path:  path,
					stamp: historyStamp(fe.Name(), info.ModTime()),
					size:  info.Size(),
				})
			}
		}
		slices.SortFunc(items, func(a, b entry) int {
			return cmp.Or(a.stamp.Compare(b.stamp), cmp.Compare(a.path, b.path))
		})
		var kept []entry
		var keptBytes int64
		for _, it := range items {
			if olderThan > 0 && now.Sub(it.stamp) >= olderThan {
				if err := remove(it.path, it.size); err != nil {
					return res, err
				}
				continue
			}
			kept = append(kept, it)
			keptBytes += it.size
		}
		if maxBytes > 0 {
			for len(kept) > 0 && keptBytes > maxBytes {
				it := kept[0]
				kept = kept[1:]
				if err := remove(it.path, it.size); err != nil {
					return res, err
				}
				keptBytes -= it.size
			}
		}
		if olderThan > 0 {
			fuDir := filepath.Join(boxDir, "follow-ups")
			if files, err := os.ReadDir(fuDir); err == nil {
				for _, fe := range files {
					if !fe.Type().IsRegular() || !strings.HasSuffix(fe.Name(), ".bad") {
						continue
					}
					info, err := fe.Info()
					if err != nil {
						continue
					}
					if now.Sub(info.ModTime()) >= olderThan {
						if err := remove(filepath.Join(fuDir, fe.Name()), info.Size()); err != nil {
							return res, err
						}
					}
				}
			}
		}
	}
	return res, nil
}

// historyStamp mirrors amq cleanup's ordering: creation stamp in the message
// ID prefix (YYYY-MM-DDTHH-MM-SS...), falling back to file modification time.
func historyStamp(name string, modTime time.Time) time.Time {
	if len(name) >= 19 {
		if t, err := time.Parse("2006-01-02T15-04-05", name[:19]); err == nil {
			return t.UTC()
		}
	}
	return modTime.UTC()
}
