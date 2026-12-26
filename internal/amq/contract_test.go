package amq

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"
)

// queue is what the adapter drives (app.Queue); CLI and *Fake both provide it.
type queue interface {
	EnsureMailbox(ctx context.Context, root, handle string) error
	RemoveMailbox(ctx context.Context, root, handle string) (MailboxRemoval, error)
	CleanupHistory(ctx context.Context, root string, olderThan time.Duration, maxSize string, dryRun bool) (HistoryCleanup, error)
	Ensure(ctx context.Context, w Waker, logDir string) (WakeState, WakeDecision, error)
	RetireHandle(ctx context.Context, root, handle string) (bool, error)
	ConfigureHolds(ctx context.Context, root, handle string, normal, low time.Duration) error
	Post(ctx context.Context, root, verb string, args ...string) (Sent, []byte, error)
	ThreadOpen(ctx context.Context, root, me string, handles []string) (OpenObligations, error)
	ThreadRead(ctx context.Context, root, me, thread string, agents, ids []string) ([]ThreadMessage, error)
	Run(ctx context.Context, stdin io.Reader, stdout, stderr io.Writer, args ...string) (int, error)
}

var _ = []queue{CLI{}, &Fake{}}

// shortly is a deadline for a test's calls to amq that set none: amq wake
// retire can fail to return, and would hang the whole suite.
func shortly(t *testing.T) context.Context {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	t.Cleanup(cancel)
	return ctx
}

type contractTarget struct {
	name  string
	q     queue
	wakes func(ctx context.Context, root, handle string) (WakeState, error)
	// kill makes handle's waker die as a crash would, leaving its lock.
	kill func(t *testing.T, root, handle string)
}

// targets is the fake, always, and amq itself when it is installed: every
// contract below must hold for both, so the fake cannot drift from amq.
func targets(t *testing.T) []contractTarget {
	f := &Fake{}
	out := []contractTarget{{"fake", f,
		func(_ context.Context, root, h string) (WakeState, error) { return f.Waker(root, h), nil },
		func(_ *testing.T, root, h string) { f.Kill(root, h) }}}
	bin, err := ResolveBin()
	if err != nil && os.Getenv("COREX_REAL") == "1" {
		t.Fatalf("COREX_REAL=1 but %v", err)
	}
	if err == nil {
		out = append(out, contractTarget{"amq", CLI{Bin: bin},
			func(ctx context.Context, root, h string) (WakeState, error) { return WakeCheck(ctx, bin, root, h) },
			func(t *testing.T, root, h string) {
				st, err := WakeCheck(shortly(t), bin, root, h)
				if err != nil || st.PID <= 0 {
					t.Fatalf("no waker to kill: %+v %v", st, err)
				}
				if err := syscall.Kill(st.PID, syscall.SIGKILL); err != nil {
					t.Fatal(err)
				}
				for i := 0; i < 50; i++ {
					if st, _ := WakeCheck(shortly(t), bin, root, h); !st.Live {
						return
					}
					time.Sleep(100 * time.Millisecond)
				}
				t.Fatal("the killed waker still reports live")
			}})
	} else {
		t.Logf("amq not installed: the contract runs against the fake only (%v)", err)
	}
	return out
}

func TestQueueContract(t *testing.T) {
	for _, tc := range targets(t) {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
			defer cancel()
			root := filepath.Join(t.TempDir(), "root")
			q := tc.q

			for _, h := range []string{"bob", "alice", "bob"} {
				if err := q.EnsureMailbox(ctx, root, h); err != nil {
					t.Fatalf("mailbox %s: %v", h, err)
				}
			}
			if got, err := Agents(root); err != nil || strings.Join(got, ",") != "bob,alice" {
				t.Fatalf("registered agents: %v %v (want bob,alice once each, in the order they came)", got, err)
			}
			if !mailboxPresent(root, "alice") || !mailboxPresent(root, "bob") {
				t.Fatal("mailbox directories missing after EnsureMailbox")
			}

			sent, _, err := q.Post(ctx, root, "send", "--me", "alice", "--to", "bob", "--subject", "hi", "--body", "hello",
				"--kind", "question", "--priority", "urgent", "--labels", "l1,l2", "--context", `{"k":{"v":1}}`)
			if err != nil || sent.ID == "" || strings.Join(sent.To, ",") != "bob" || sent.Thread != "p2p/alice__bob" {
				t.Fatalf("send: %+v %v", sent, err)
			}
			if ids, err := Unread(root, "bob"); err != nil || !slices.Equal(ids, []string{sent.ID}) {
				t.Fatalf("bob's unread: %v %v", ids, err)
			}
			h, err := ReadHeader(root, "bob", BoxUnread, sent.ID)
			if err != nil || h.From != "alice" || h.Subject != "hi" || h.Kind != "question" || h.Priority != "urgent" ||
				!slices.Equal(h.Labels, []string{"l1", "l2"}) || string(h.Context["k"]) == "" || h.Thread != sent.Thread {
				t.Fatalf("delivered header: %+v %v", h, err)
			}
			if sh, err := SentHeader(root, "alice", sent.ID); err != nil || sh.ID != sent.ID {
				t.Fatalf("alice's sent copy: %+v %v", sh, err)
			}

			reply, _, err := q.Post(ctx, root, "reply", "--me", "bob", "--id", sent.ID, "--body", "pong")
			if err != nil || strings.Join(reply.To, ",") != "alice" || reply.Thread != sent.Thread {
				t.Fatalf("reply: %+v %v", reply, err)
			}
			rh, err := ReadHeader(root, "alice", BoxUnread, reply.ID)
			if err != nil || rh.Subject != "Re: hi" || rh.From != "bob" {
				t.Fatalf("reply header: %+v %v", rh, err)
			}

			if _, _, err := q.Post(ctx, root, "send", "--me", "alice", "--to", "alice", "--subject", "s", "--body", "b"); err == nil {
				t.Fatal("a send to oneself must be refused")
			}

			if self, _, err := q.Post(ctx, root, "send", "--me", "alice", "--to", "alice", "--allow-self", "--subject", "note", "--body", "n"); err != nil || self.ID == "" {
				t.Fatalf("--allow-self sends to oneself: %+v %v", self, err)
			}
			waited, _, err := q.Post(ctx, root, "send", "--me", "alice", "--to", "bob", "--subject", "w", "--body", "w", "--wait-for", "drained", "--wait-timeout", "20ms")
			if err == nil || waited.ID == "" {
				t.Fatalf("a wait nobody satisfies fails after delivering, with the id: %+v %v", waited, err)
			}
			if ids, _ := Unread(root, "bob"); !slices.Contains(ids, waited.ID) {
				t.Fatalf("the waited send was not delivered: %v", ids)
			}
			withRefs, _, err := q.Post(ctx, root, "send", "--me", "alice", "--to", "bob", "--subject", "r", "--body", "r", "--refs", sent.ID)
			if err != nil || withRefs.ID == "" {
				t.Fatalf("--refs: %+v %v", withRefs, err)
			}

			msgs, err := q.ThreadRead(ctx, root, "alice", sent.Thread, []string{"alice", "bob"}, []string{sent.ID, reply.ID})
			if err != nil || len(msgs) != 2 || msgs[0].Body != "hello\n" || msgs[1].Body != "pong\n" || msgs[0].Kind != "question" || msgs[0].Priority != "urgent" || msgs[0].From != "alice" {
				t.Fatalf("thread read: %+v %v", msgs, err)
			}
			if _, err := q.ThreadRead(ctx, root, "alice", sent.Thread, []string{"alice", "bob"}, []string{sent.ID, "no-such-id"}); err == nil {
				t.Fatal("a thread read naming a missing id must fail as a whole")
			}

			if err := q.ConfigureHolds(ctx, root, "bob", 30*time.Second, 2*time.Minute); err != nil {
				t.Fatal(err)
			}
			if n, l, err := ReadHolds(root, "bob"); err != nil || n != 30*time.Second || l != 2*time.Minute {
				t.Fatalf("holds: %v %v %v", n, l, err)
			}
			if err := q.ConfigureHolds(ctx, root, "bob", 0, 0); err != nil {
				t.Fatal(err)
			}
			if n, l, err := ReadHolds(root, "bob"); err != nil || n != 0 || l != 0 {
				t.Fatalf("unset holds: %v %v %v", n, l, err)
			}

			dir := t.TempDir()
			injector := filepath.Join(dir, "inject.sh")
			if err := os.WriteFile(injector, []byte("#!/bin/sh\necho AMQ_INJECT_PROGRESS=deferred >&2\nexit 1\n"), 0o700); err != nil {
				t.Fatal(err)
			}
			w := Waker{InjectVia: injector, Handle: "bob", Root: root}
			st, decision, err := q.Ensure(ctx, w, filepath.Join(dir, "logs"))
			if err != nil || decision != DecisionStart || !st.Live || st.Generation == "" {
				t.Fatalf("first ensure: %+v %s %v", st, decision, err)
			}
			t.Cleanup(func() { _, _ = q.RetireHandle(shortly(t), root, "bob") })
			if again, decision, err := q.Ensure(ctx, w, filepath.Join(dir, "logs")); err != nil || decision != DecisionKeep || again.Generation != st.Generation || again.PID != st.PID {
				t.Fatalf("second ensure keeps the waker: %+v %s %v", again, decision, err)
			}
			if got, err := tc.wakes(ctx, root, "bob"); err != nil || !got.Live || got.Generation != st.Generation || !slices.Equal(got.Target.InjectArgs, w.Target().InjectArgs) {
				t.Fatalf("waker as checked: %+v %v", got, err)
			}
			if retired, err := q.RetireHandle(ctx, root, "alice"); err != nil || retired {
				t.Fatalf("another handle's waker is left alone: %v %v", retired, err)
			}
			if retired, err := q.RetireHandle(ctx, root, "bob"); err != nil || !retired {
				t.Fatalf("retire the handle's waker: %v %v", retired, err)
			}
			if retired, err := q.RetireHandle(ctx, root, "bob"); err != nil || retired {
				t.Fatalf("nothing left to retire: %v %v", retired, err)
			}
			if got, err := tc.wakes(ctx, root, "bob"); err != nil || got.Live {
				t.Fatalf("after retiring, no live waker: %+v %v", got, err)
			}
		})
	}
}

// amq refuses a send to more than one distinct recipient that names no
// thread, and delivers it to every recipient under the thread it names.
// Repeated or empty handles count once, so they need no thread.
func TestQueueContractMultiRecipient(t *testing.T) {
	for _, tc := range targets(t) {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			root := filepath.Join(t.TempDir(), "root")
			for _, h := range []string{"alice", "bob", "carol"} {
				if err := tc.q.EnsureMailbox(ctx, root, h); err != nil {
					t.Fatalf("mailbox %s: %v", h, err)
				}
			}

			if sent, _, err := tc.q.Post(ctx, root, "send", "--me", "alice", "--to", "bob,carol", "--subject", "s", "--body", "b"); err == nil {
				t.Fatalf("a send to bob,carol with no thread was accepted: %+v", sent)
			}
			for _, h := range []string{"bob", "carol"} {
				if ids, err := Unread(root, h); err != nil || len(ids) != 0 {
					t.Fatalf("the refused send reached %s: %v %v", h, ids, err)
				}
			}

			for _, to := range []string{"bob,bob", "bob,"} {
				sent, _, err := tc.q.Post(ctx, root, "send", "--me", "alice", "--to", to, "--subject", "s", "--body", "b")
				if err != nil || !slices.Equal(sent.To, []string{"bob"}) || sent.Thread != "p2p/alice__bob" {
					t.Fatalf("--to %s is one recipient on the p2p thread: %+v %v", to, sent, err)
				}
			}
			if ids, _ := Unread(root, "bob"); len(ids) != 2 {
				t.Fatalf("bob holds one copy of each single-recipient send: %v", ids)
			}

			sent, _, err := tc.q.Post(ctx, root, "send", "--me", "alice", "--to", "bob,carol", "--thread", "design/x", "--subject", "ledger", "--body", "b")
			if err != nil || !slices.Equal(sent.To, []string{"bob", "carol"}) || sent.Thread != "design/x" {
				t.Fatalf("named-thread multicast: %+v %v", sent, err)
			}
			for _, h := range []string{"bob", "carol"} {
				hd, err := ReadHeader(root, h, BoxUnread, sent.ID)
				if err != nil || hd.Thread != "design/x" || hd.From != "alice" || !slices.Equal(hd.To, []string{"bob", "carol"}) {
					t.Fatalf("%s's copy of the multicast: %+v %v", h, hd, err)
				}
			}
		})
	}
}

// An override that names no binary is an error, so a run without amq skips
// its real-amq tests instead of failing each one on a missing executable.
func TestResolveBinRejectsAMissingOverride(t *testing.T) {
	t.Setenv("COREX_AMQ", filepath.Join(t.TempDir(), "no-amq"))
	if bin, err := ResolveBin(); err == nil {
		t.Fatalf("resolved %q for a path that does not exist", bin)
	}
	t.Setenv("COREX_AMQ", t.TempDir())
	if bin, err := ResolveBin(); err == nil {
		t.Fatalf("resolved directory %q as amq", bin)
	}
}

// An injector amq would not run starts no waker, on either target: a missing
// file, a file that is not executable, and one under a directory other users
// can write (amq refuses --inject-via there).
func TestQueueContractRefusesAnUnsafeInjector(t *testing.T) {
	for _, tc := range targets(t) {
		t.Run(tc.name, func(t *testing.T) {
			root := filepath.Join(t.TempDir(), "root")
			if err := tc.q.EnsureMailbox(shortly(t), root, "bob"); err != nil {
				t.Fatal(err)
			}
			dir := t.TempDir()
			noExec := filepath.Join(dir, "noexec.sh")
			if err := os.WriteFile(noExec, []byte("#!/bin/sh\nexit 1\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			shared := filepath.Join(dir, "shared")
			if err := os.Mkdir(shared, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(shared, 0o777); err != nil {
				t.Fatal(err)
			}
			inShared := filepath.Join(shared, "inject.sh")
			if err := os.WriteFile(inShared, []byte("#!/bin/sh\nexit 1\n"), 0o700); err != nil {
				t.Fatal(err)
			}
			for name, inject := range map[string]string{"missing": filepath.Join(dir, "absent"), "not executable": noExec, "shared directory": inShared} {
				ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
				w := Waker{InjectVia: inject, Handle: "bob", Root: root}
				st, _, err := tc.q.Ensure(ctx, w, filepath.Join(dir, "logs"))
				cancel()
				if err == nil || st.Live {
					t.Errorf("%s injector: a waker came up: %+v %v", name, st, err)
				}
				_, _ = tc.q.RetireHandle(shortly(t), root, "bob")
			}
		})
	}
}

// Open obligations are amq's to compute: amq reports an unanswered question,
// and the fake refuses rather than report none.
func TestThreadOpenIsAmqsOrStated(t *testing.T) {
	for _, tc := range targets(t) {
		t.Run(tc.name, func(t *testing.T) {
			ctx := shortly(t)
			root := filepath.Join(t.TempDir(), "root")
			for _, h := range []string{"alice", "bob"} {
				if err := tc.q.EnsureMailbox(ctx, root, h); err != nil {
					t.Fatal(err)
				}
			}
			if _, _, err := tc.q.Post(ctx, root, "send", "--me", "alice", "--to", "bob", "--kind", "question", "--subject", "q", "--body", "?"); err != nil {
				t.Fatal(err)
			}
			open, err := tc.q.ThreadOpen(ctx, root, "alice", []string{"alice", "bob"})
			if f, ok := tc.q.(*Fake); ok {
				if !errors.Is(err, ErrNotEmulated) {
					t.Fatalf("the fake invented obligations: %+v %v", open, err)
				}
				f.OpenObligations = &OpenObligations{}
				if got, err := f.ThreadOpen(ctx, root, "alice", []string{"bob"}); err != nil || len(got.Obligations) != 0 {
					t.Fatalf("a stated world: %+v %v", got, err)
				}
				return
			}
			if err != nil || len(open.Obligations) != 1 || open.Obligations[0].OwedBy.Handle != "bob" {
				t.Fatalf("amq's open obligations: %+v %v", open, err)
			}
		})
	}
}

// A crashed waker whose injector became unusable is not brought back: a
// recovery restarts the process, and amq checks the injector again.
func TestQueueContractDoesNotRecoverAWakerWithABrokenInjector(t *testing.T) {
	for _, tc := range targets(t) {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			root := filepath.Join(t.TempDir(), "root")
			if err := tc.q.EnsureMailbox(ctx, root, "bob"); err != nil {
				t.Fatal(err)
			}
			dir := t.TempDir()
			inject := filepath.Join(dir, "inject.sh")
			if err := os.WriteFile(inject, []byte("#!/bin/sh\necho AMQ_INJECT_PROGRESS=deferred >&2\nexit 1\n"), 0o700); err != nil {
				t.Fatal(err)
			}
			w := Waker{InjectVia: inject, Handle: "bob", Root: root}
			if st, _, err := tc.q.Ensure(ctx, w, filepath.Join(dir, "logs")); err != nil || !st.Live {
				t.Fatalf("start: %+v %v", st, err)
			}
			t.Cleanup(func() { _, _ = tc.q.RetireHandle(shortly(t), root, "bob") })
			tc.kill(t, root, "bob")
			if err := os.Chmod(inject, 0o666); err != nil {
				t.Fatal(err)
			}
			short, stop := context.WithTimeout(ctx, 4*time.Second)
			st, _, err := tc.q.Ensure(short, w, filepath.Join(dir, "logs"))
			stop()
			if err == nil || st.Live {
				t.Fatalf("recovered a waker with an unusable injector: %+v %v", st, err)
			}
			if got, _ := tc.wakes(ctx, root, "bob"); got.Live {
				t.Fatalf("a waker is live after the refused recovery: %+v", got)
			}
		})
	}
}

// A handle leaves the root by its mailbox, which amq removes (or keeps, with
// its reason, while it holds mail) without touching another handle. Its
// roster entry stays, and making its mailbox again repairs just that
// mailbox: the other removed ones stay gone.
func TestRosterRetirementContract(t *testing.T) {
	for _, tc := range targets(t) {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
			defer cancel()
			root := filepath.Join(t.TempDir(), "root")
			q := tc.q
			for _, h := range []string{"alice", "bob", "carol"} {
				if err := q.EnsureMailbox(ctx, root, h); err != nil {
					t.Fatal(err)
				}
			}
			if _, _, err := q.Post(ctx, root, "send", "--me", "alice", "--to", "bob", "--subject", "hi", "--body", "hello"); err != nil {
				t.Fatal(err)
			}
			if r, err := q.RemoveMailbox(ctx, root, "carol"); err != nil || !r.Removed || mailboxPresent(root, "carol") {
				t.Fatalf("removing carol's empty mailbox: %+v %v", r, err)
			}
			if r, err := q.RemoveMailbox(ctx, root, "carol"); err != nil || !r.Absent || !r.Gone() {
				t.Fatalf("removing it again: %+v %v", r, err)
			}
			if r, err := q.RemoveMailbox(ctx, root, "bob"); err != nil || r.Gone() || r.Refusal == "" || !mailboxPresent(root, "bob") {
				t.Fatalf("removing bob's mailbox, which holds mail: %+v %v", r, err)
			}
			if got, err := Agents(root); err != nil || !slices.Contains(got, "carol") || len(got) != 3 {
				t.Fatalf("roster after removing carol's mailbox: %v %v (want her entry kept)", got, err)
			}
			if r, err := q.RemoveMailbox(ctx, root, "alice"); err != nil || !r.Removed {
				t.Fatalf("removing alice's empty mailbox: %+v %v", r, err)
			}
			if err := q.EnsureMailbox(ctx, root, "carol"); err != nil || !mailboxPresent(root, "carol") {
				t.Fatalf("making carol's removed mailbox again: %v", err)
			}
			if mailboxPresent(root, "alice") {
				t.Fatal("repairing carol's mailbox brought back alice's")
			}
			if ids, err := Unread(root, "bob"); err != nil || len(ids) != 1 {
				t.Fatalf("bob's mail after the repair: %v %v", ids, err)
			}
		})
	}
}

// Bounded history cleanup removes old or oversized read/sent history while
// preserving unread mail, DLQ entries, extension data, and (for real amq)
// open obligations. Missing roots are clean no-ops; missing/invalid bounds fail
// closed.
func TestHistoryCleanupContract(t *testing.T) {
	for _, tc := range targets(t) {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			q := tc.q

			// Unbounded or invalid calls fail closed before touching anything.
			if _, err := q.CleanupHistory(ctx, filepath.Join(t.TempDir(), "root"), 0, "", false); err == nil {
				t.Fatal("CleanupHistory with neither olderThan nor maxSize must fail")
			}
			if _, err := q.CleanupHistory(ctx, filepath.Join(t.TempDir(), "root"), -time.Hour, "", false); err == nil {
				t.Fatal("CleanupHistory with negative olderThan must fail")
			}
			if _, err := q.CleanupHistory(ctx, filepath.Join(t.TempDir(), "root"), 0, "0B", false); err == nil {
				t.Fatal("CleanupHistory with 0B maxSize must fail")
			}
			if _, err := q.CleanupHistory(ctx, filepath.Join(t.TempDir(), "root"), 0, "100M", false); err == nil {
				t.Fatal("CleanupHistory with invalid maxSize unit must fail")
			}

			// An uninitialized root is a clean no-op, while a dangling symlink fails.
			missingRoot := filepath.Join(t.TempDir(), "absent")
			if rep, err := q.CleanupHistory(ctx, missingRoot, 720*time.Hour, "100MB", false); err != nil || rep.Removed != 0 {
				t.Fatalf("missing root cleanup: %+v %v", rep, err)
			}
			danglingRoot := filepath.Join(t.TempDir(), "dangling")
			if err := os.Symlink(filepath.Join(t.TempDir(), "no-such-target"), danglingRoot); err != nil {
				t.Fatal(err)
			}
			if _, err := q.CleanupHistory(ctx, danglingRoot, 720*time.Hour, "100MB", false); err == nil {
				t.Fatal("CleanupHistory on dangling symlink root must fail")
			}

			root := filepath.Join(t.TempDir(), "root")
			for _, h := range []string{"alice", "bob"} {
				if err := q.EnsureMailbox(ctx, root, h); err != nil {
					t.Fatal(err)
				}
			}

			// Seed an old read message, a fresh read message, an old unread message,
			// and an old DLQ message.
			oldTime := time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)
			oldReadID := "2020-01-01T00-00-00.000Z_pid1_11111111"
			oldUnreadID := "2020-01-01T00-00-01.000Z_pid1_22222222"
			oldDLQID := "2020-01-01T00-00-02.000Z_pid1_33333333"
			freshReadID := time.Now().UTC().Format("2006-01-02T15-04-05") + ".000Z_pid1_44444444"

			writeMsg := func(rel, id, kind, body string, ts time.Time) string {
				p := filepath.Join(root, "agents", "bob", rel, id+".md")
				content := messageFile(Header{
					Schema:  MailboxSchema,
					ID:      id,
					From:    "alice",
					To:      []string{"bob"},
					Thread:  "p2p/alice__bob",
					Subject: id,
					Created: ts,
					Kind:    kind,
				}, nil, body)
				if err := writeFile(p, content); err != nil {
					t.Fatal(err)
				}
				if err := os.Chtimes(p, ts, ts); err != nil {
					t.Fatal(err)
				}
				return p
			}
			oldReadPath := writeMsg("inbox/cur", oldReadID, "status", "old read history", oldTime)
			freshReadPath := writeMsg("inbox/cur", freshReadID, "status", strings.Repeat("x", 200), time.Now().UTC())
			oldUnreadPath := writeMsg("inbox/new", oldUnreadID, "status", "old unread", oldTime)
			oldDLQPath := filepath.Join(root, "agents", "bob", "dlq", "new", "dlq_1577836802000000000_1_33333333.md")
			dlqOrig := messageFile(Header{
				Schema:  MailboxSchema,
				ID:      oldDLQID,
				From:    "alice",
				To:      []string{"bob"},
				Thread:  "p2p/alice__bob",
				Subject: oldDLQID,
				Created: oldTime,
				Kind:    "status",
				Notify:  "wake",
			}, nil, "old dlq")
			dlqEnv := "---\n" +
				`{"schema":"amq/dlq/v1","id":"dlq_1577836802000000000_1_33333333","original_id":"` + oldDLQID + `","original_file":"` + oldDLQID + `.md","failure_reason":"parse_error","failure_detail":"test","failure_time":"2020-01-01T00:00:02Z","retry_count":0,"retry_state":"ready","source_dir":"cur"}` +
				"\n---\n" + dlqOrig
			if err := writeFile(oldDLQPath, dlqEnv); err != nil {
				t.Fatal(err)
			}
			if err := os.Chtimes(oldDLQPath, oldTime, oldTime); err != nil {
				t.Fatal(err)
			}

			// Seed malformed old history, extension data, and an armed follow-up
			// timer: both Fake and real amq preserve all three.
			malformedPath := filepath.Join(root, "agents", "bob", "inbox", "cur", "2020-01-01T00-00-04.000Z_pid1_66666666.md")
			if err := writeFile(malformedPath, "not a valid header\n"); err != nil {
				t.Fatal(err)
			}
			extPath := filepath.Join(root, "agents", "bob", "extensions", "ext.json")
			if err := writeFile(extPath, `{"keep":true}`); err != nil {
				t.Fatal(err)
			}
			armedFollowUpPath := filepath.Join(root, "agents", "bob", "follow-ups", "2099-01-01T00-00-00Z_armed.json")
			if err := writeFile(armedFollowUpPath, `{"due":"2099-01-01T00:00:00Z"}`); err != nil {
				t.Fatal(err)
			}
			for _, p := range []string{malformedPath, extPath, armedFollowUpPath} {
				if err := os.Chtimes(p, oldTime, oldTime); err != nil {
					t.Fatal(err)
				}
			}

			// For real amq, also seed an old read question with no answer and an
			// old remote file referenced by an unread message: real amq must
			// preserve both.
			var oldOpenPath, oldRefImagePath string
			if _, isCLI := q.(CLI); isCLI {
				oldOpenID := "2020-01-01T00-00-03.000Z_pid1_55555555"
				oldOpenPath = writeMsg("inbox/cur", oldOpenID, "question", "still open question", oldTime)
				oldRefImagePath = filepath.Join(root, "agents", "bob", "remote-files", "keep.png")
				if err := writeFile(oldRefImagePath, "png-bytes"); err != nil {
					t.Fatal(err)
				}
				if err := os.Chtimes(oldRefImagePath, oldTime, oldTime); err != nil {
					t.Fatal(err)
				}
				refUnreadID := "2020-01-01T00-00-05.000Z_pid1_77777777"
				writeMsg("inbox/new", refUnreadID, "status", "see [image: "+oldRefImagePath+"]", oldTime)
			}

			// Its dry run names oldReadPath only, and removes nothing.
			dry, err := q.CleanupHistory(ctx, root, 720*time.Hour, "100MB", true)
			if err != nil || dry.Removed != 0 || dry.Count != 1 || len(dry.Candidates) != 1 || filepath.Base(dry.Candidates[0]) != filepath.Base(oldReadPath) {
				t.Fatalf("age cleanup dry run: %+v %v", dry, err)
			}
			if _, err := os.Stat(oldReadPath); err != nil {
				t.Fatalf("the dry run removed old read history: %v", err)
			}
			// Age-bounded cleanup removes oldReadPath only.
			rep, err := q.CleanupHistory(ctx, root, 720*time.Hour, "100MB", false)
			if err != nil || rep.Removed != 1 || rep.HistoryBytes <= 0 {
				t.Fatalf("age cleanup: %+v %v", rep, err)
			}
			if _, err := os.Stat(oldReadPath); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("old read history was not removed: err=%v", err)
			}
			for name, p := range map[string]string{
				"fresh read":     freshReadPath,
				"old unread":     oldUnreadPath,
				"old dlq":        oldDLQPath,
				"malformed":      malformedPath,
				"extension data": extPath,
				"armed followup": armedFollowUpPath,
			} {
				if _, err := os.Stat(p); err != nil {
					t.Errorf("%s was unexpectedly removed: %v", name, err)
				}
			}
			if oldOpenPath != "" {
				if _, err := os.Stat(oldOpenPath); err != nil {
					t.Errorf("open obligation was unexpectedly removed by real amq: %v", err)
				}
			}
			if oldRefImagePath != "" {
				if _, err := os.Stat(oldRefImagePath); err != nil {
					t.Errorf("unread-referenced remote file was unexpectedly removed by real amq: %v", err)
				}
			}

			// Size-bounded cleanup removes the oversized fresh read message while
			// still preserving unread, DLQ, malformed history, extension data,
			// armed follow-ups, open obligations, and unread-referenced remote files.
			rep, err = q.CleanupHistory(ctx, root, 0, "1B", false)
			if err != nil || rep.Removed != 1 || rep.HistoryBytes <= 0 {
				t.Fatalf("size cleanup: %+v %v", rep, err)
			}
			if _, err := os.Stat(freshReadPath); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("oversized fresh read history was not removed: err=%v", err)
			}
			for name, p := range map[string]string{
				"old unread":     oldUnreadPath,
				"old dlq":        oldDLQPath,
				"malformed":      malformedPath,
				"extension data": extPath,
				"armed followup": armedFollowUpPath,
			} {
				if _, err := os.Stat(p); err != nil {
					t.Errorf("%s was unexpectedly removed by size cleanup: %v", name, err)
				}
			}
			if oldOpenPath != "" {
				if _, err := os.Stat(oldOpenPath); err != nil {
					t.Errorf("open obligation was unexpectedly removed by size cleanup: %v", err)
				}
			}
			if oldRefImagePath != "" {
				if _, err := os.Stat(oldRefImagePath); err != nil {
					t.Errorf("unread-referenced remote file was unexpectedly removed by size cleanup: %v", err)
				}
			}
		})
	}
}

// Send and reply carry amq 0.280.0 notification intent (including status
// requiring explicit --notify on send and inferred-status replies, with
// non-urgent --labels done defaulting to passive) and follow-up/news deadlines
// consistently across Fake and real amq, rejecting invalid combinations before
// delivering.
func TestQueueContractNotifyAndFollowUp(t *testing.T) {
	for _, tc := range targets(t) {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			root := filepath.Join(t.TempDir(), "root")
			for _, h := range []string{"alice", "bob", "carol"} {
				if err := tc.q.EnsureMailbox(ctx, root, h); err != nil {
					t.Fatal(err)
				}
			}

			// Invalid combinations fail closed without delivering.
			for _, bad := range [][]string{
				{"--me", "alice", "--to", "bob", "--subject", "s", "--body", "b", "--priority", "urgent", "--notify", "passive"},
				{"--me", "alice", "--to", "bob", "--subject", "s", "--body", "b", "--notify", "bogus"},
				{"--me", "alice", "--to", "bob", "--subject", "s", "--body", "b", "--kind", "status"},
				{"--me", "alice", "--to", "bob", "--subject", "s", "--body", "b", "--kind", "status", "--labels", "done"},
				{"--me", "alice", "--to", "bob", "--subject", "s", "--body", "b", "--kind", "status", "--priority", "urgent"},
				{"--me", "alice", "--to", "bob", "--subject", "s", "--body", "b", "--reminder-notify", "passive"},
				{"--me", "alice", "--to", "bob", "--subject", "s", "--body", "b", "--follow-up", "-5m"},
				{"--me", "alice", "--to", "bob,carol", "--thread", "t/m", "--subject", "s", "--body", "b", "--follow-up", "30m"},
				{"--me", "alice", "--to", "bob,carol", "--thread", "t/m", "--subject", "s", "--body", "b", "--news-within", "20m"},
			} {
				if _, _, err := tc.q.Post(ctx, root, "send", bad...); err == nil {
					t.Fatalf("expected failure for %v", bad)
				}
			}
			if ids, _ := Unread(root, "bob"); len(ids) != 0 {
				t.Fatalf("refused sends delivered: %v", ids)
			}

			// Passive and wake status sends.
			passive, _, err := tc.q.Post(ctx, root, "send", "--me", "alice", "--to", "bob", "--kind", "status", "--notify", "passive", "--subject", "fyi", "--body", "quiet")
			if err != nil || passive.ID == "" {
				t.Fatalf("passive send: %+v %v", passive, err)
			}
			ph, err := ReadHeader(root, "bob", BoxUnread, passive.ID)
			if err != nil || ph.Notify != "passive" || !ph.Passive() {
				t.Fatalf("passive header: %+v %v", ph, err)
			}

			wakeStatus, _, err := tc.q.Post(ctx, root, "send", "--me", "alice", "--to", "bob", "--kind", "status", "--notify", "wake", "--subject", "alert", "--body", "act")
			if err != nil || wakeStatus.ID == "" {
				t.Fatalf("wake status send: %+v %v", wakeStatus, err)
			}
			wsh, err := ReadHeader(root, "bob", BoxUnread, wakeStatus.ID)
			if err != nil || wsh.Notify != "wake" || wsh.Passive() {
				t.Fatalf("wake status header: %+v %v", wsh, err)
			}

			// Todo send for reply inferred-status checks.
			todo, _, err := tc.q.Post(ctx, root, "send", "--me", "alice", "--to", "bob", "--kind", "todo", "--subject", "task", "--body", "do it")
			if err != nil || todo.ID == "" {
				t.Fatalf("todo send: %+v %v", todo, err)
			}

			// Wake send with follow-up, news-within, and passive reminder-notify.
			wake, raw, err := tc.q.Post(ctx, root, "send", "--me", "alice", "--to", "bob", "--kind", "question", "--notify", "wake",
				"--follow-up", "30m", "--news-within", "20m", "--reminder-notify", "passive", "--subject", "q", "--body", "?")
			if err != nil || wake.ID == "" || wake.FollowUp == nil || wake.FollowUp.NoticeID == "" || wake.News == nil || wake.News.NoticeID == "" {
				t.Fatalf("wake follow-up send: %+v %v (%s)", wake, err, raw)
			}
			wh, err := ReadHeader(root, "bob", BoxUnread, wake.ID)
			if err != nil || wh.Notify != "wake" || wh.Passive() || wh.ReplyBy == nil || wh.NewsBy == nil {
				t.Fatalf("wake follow-up header: %+v %v", wh, err)
			}

			// Effective-status replies without --notify fail closed (inferred from
			// todo or status, or explicit --kind status; urgent + done still needs
			// explicit --notify).
			for _, badReply := range [][]string{
				{"--me", "bob", "--id", todo.ID, "--body", "working"},
				{"--me", "bob", "--id", todo.ID, "--priority", "urgent", "--labels", "done", "--body", "urgent done"},
				{"--me", "bob", "--id", wakeStatus.ID, "--body", "ack"},
				{"--me", "bob", "--id", wake.ID, "--kind", "status", "--body", "progress"},
			} {
				if _, _, err := tc.q.Post(ctx, root, "reply", badReply...); err == nil {
					t.Fatalf("expected reply failure for %v", badReply)
				}
			}
			if ids, _ := Unread(root, "alice"); len(ids) != 0 {
				t.Fatalf("refused replies delivered to alice: %v", ids)
			}

			// Non-urgent reply --labels done to todo, status, and explicit --kind
			// status persists kind=status and resolves to passive; a subsequent
			// bare reply to that persisted status reply is also refused.
			var persistedStatusID string
			for _, doneReply := range [][]string{
				{"--me", "bob", "--id", todo.ID, "--labels", " done ", "--body", "finished"},
				{"--me", "bob", "--id", wakeStatus.ID, "--labels", "done", "--body", "noted"},
				{"--me", "bob", "--id", wake.ID, "--kind", "status", "--labels", "done", "--body", "closed"},
			} {
				rep, _, err := tc.q.Post(ctx, root, "reply", doneReply...)
				if err != nil || rep.ID == "" {
					t.Fatalf("done reply %v: %+v %v", doneReply, rep, err)
				}
				rh, err := ReadHeader(root, "alice", BoxUnread, rep.ID)
				if err != nil || rh.Kind != "status" || rh.Notify != "passive" || !rh.Passive() {
					t.Fatalf("done reply %v header: %+v %v", doneReply, rh, err)
				}
				if persistedStatusID == "" {
					persistedStatusID = rep.ID
				}
			}

			bobBefore, _ := Unread(root, "bob")
			if _, _, err := tc.q.Post(ctx, root, "reply", "--me", "alice", "--id", persistedStatusID, "--body", "bare follow-up"); err == nil {
				t.Fatalf("expected bare reply to persisted status reply %s to fail", persistedStatusID)
			}
			if bobAfter, _ := Unread(root, "bob"); len(bobAfter) != len(bobBefore) {
				t.Fatalf("refused reply to status reply delivered: before=%v after=%v", bobBefore, bobAfter)
			}

			// Non-urgent --labels done reply to a question also resolves to
			// passive while persisting kind=answer; urgent + done stays waking.
			qDone, _, err := tc.q.Post(ctx, root, "reply", "--me", "bob", "--id", wake.ID, "--labels", "done", "--body", "answered")
			if err != nil || qDone.ID == "" {
				t.Fatalf("done reply to question: %+v %v", qDone, err)
			}
			qdh, err := ReadHeader(root, "alice", BoxUnread, qDone.ID)
			if err != nil || qdh.Kind != "answer" || qdh.Notify != "passive" || !qdh.Passive() {
				t.Fatalf("done reply to question header: %+v %v", qdh, err)
			}
			qUrgDone, _, err := tc.q.Post(ctx, root, "reply", "--me", "bob", "--id", wake.ID, "--priority", "urgent", "--labels", "done", "--body", "urgent answer")
			if err != nil || qUrgDone.ID == "" {
				t.Fatalf("urgent done reply to question: %+v %v", qUrgDone, err)
			}
			qudh, err := ReadHeader(root, "alice", BoxUnread, qUrgDone.ID)
			if err != nil || qudh.Kind != "answer" || qudh.Passive() {
				t.Fatalf("urgent done reply to question header: %+v %v", qudh, err)
			}

			wakeTodoRep, _, err := tc.q.Post(ctx, root, "reply", "--me", "bob", "--id", todo.ID, "--notify", "wake", "--body", "need input")
			if err != nil || wakeTodoRep.ID == "" {
				t.Fatalf("wake todo reply: %+v %v", wakeTodoRep, err)
			}
			wtrh, err := ReadHeader(root, "alice", BoxUnread, wakeTodoRep.ID)
			if err != nil || wtrh.Kind != "status" || wtrh.Notify != "wake" || wtrh.Passive() {
				t.Fatalf("wake todo reply header: %+v %v", wtrh, err)
			}

			ansRep, _, err := tc.q.Post(ctx, root, "reply", "--me", "bob", "--id", todo.ID, "--kind", "answer", "--body", "clarified")
			if err != nil || ansRep.ID == "" {
				t.Fatalf("answer reply to todo: %+v %v", ansRep, err)
			}
			if arh, err := ReadHeader(root, "alice", BoxUnread, ansRep.ID); err != nil || arh.Kind != "answer" {
				t.Fatalf("answer reply to todo header: %+v %v", arh, err)
			}

			// Reply with passive notify + follow-up + news-within + reminder-notify.
			rep, _, err := tc.q.Post(ctx, root, "reply", "--me", "bob", "--id", wake.ID, "--notify", "passive",
				"--follow-up", "15m", "--news-within", "10m", "--reminder-notify", "wake", "--body", "pong")
			if err != nil || rep.ID == "" {
				t.Fatalf("passive reply: %+v %v", rep, err)
			}
			rh, err := ReadHeader(root, "alice", BoxUnread, rep.ID)
			if err != nil || rh.Notify != "passive" || !rh.Passive() || rh.ReplyBy == nil || rh.NewsBy == nil {
				t.Fatalf("reply header: %+v %v", rh, err)
			}
		})
	}
}
