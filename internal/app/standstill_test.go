package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/loaful/corex/internal/amq"
	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/rex"
	"github.com/loaful/corex/internal/store"
)

// codexIncomplete is how a Codex turn that ran out of output ends its rollout
// (codex-cli 0.180.0): a finished task with an error and no last message.
func codexIncomplete(at time.Time) string {
	return fmt.Sprintf(`{"timestamp":%q,"type":"event_msg","payload":{"type":"task_complete","turn_id":"t-1","last_agent_message":null,"error":{"message":"Incomplete response returned, reason: max_output_tokens","codex_error_info":"other"}}}`, at.UTC().Format(time.RFC3339Nano))
}

func openCodexCall(at time.Time) string {
	return fmt.Sprintf(`{"timestamp":%q,"type":"response_item","payload":{"type":"function_call","name":"shell","call_id":"c-1","arguments":"{}"}}`, at.UTC().Format(time.RFC3339Nano))
}

// stillWorld is attentionWorld in which the lead codex-01 asked the reviewer
// codex-02 for a review, and whose agents ended their turns right after.
type stillWorld struct {
	Env
	t     *testing.T
	term  *fakeTerm
	key   core.SessionKey
	hub   string
	clock time.Time
	asked time.Time
	ref   string
}

func newStillWorld(t *testing.T) *stillWorld {
	e, key, hub := attentionWorld(t)
	w := &stillWorld{Env: e, t: t, term: e.Rex.(*fakeTerm), key: key, hub: hub}
	w.Env.TranscriptHome = t.TempDir()
	// The owner's pane is in the Hub's session, not in the Epic's.
	w.term.windows["block:p"] = "window:p"
	w.term.sessions = map[string]string{"window:p": "session:p"}
	w.Env.Notify = func(Location, string, string) error { return nil }
	w.Env.Children = func(int) ([]child, error) { return nil, nil }
	if err := e.mailAs(context.Background(), "codex-01", "codex-02", "todo", "Review S1", "the range", 0); err != nil {
		t.Fatal(err)
	}
	ids, err := amq.IDs(w.Paths.Root(), "codex-02", amq.BoxUnread)
	if err != nil || len(ids) != 1 {
		t.Fatalf("the reviewer's mail: %v (%v)", ids, err)
	}
	w.ref = ids[0]
	h, err := amq.ReadHeader(w.Paths.Root(), "codex-02", amq.BoxUnread, w.ref)
	if err != nil {
		t.Fatal(err)
	}
	w.clock, w.asked = h.Created, h.Created
	w.Env.Now = func() time.Time { return w.clock }
	w.owes("codex-02", "codex-01")
	for _, h := range []core.Handle{"codex-01", "codex-02", "codex-03"} {
		w.turn(h, core.TurnIdle)
	}
	if err := w.projectLifecycle(context.Background(), w.key.SessionID, w.clock); err != nil {
		t.Fatal(err)
	}
	return w
}

// owes states for amq.Fake the obligation amq itself computes from the mail.
func (w *stillWorld) owes(by, to string) {
	if f, ok := unwrapQueue(w.AMQ).(*amq.Fake); ok {
		f.OpenObligations = &amq.OpenObligations{Obligations: []amq.Obligation{{
			Key: w.ref, Opener: amq.Opener{ID: w.ref, Kind: "todo", Subject: "Review S1", Created: w.asked},
			OwedBy: amq.Party{Handle: by}, OwedTo: amq.Party{Handle: to}, State: "open",
		}}}
	}
}

// reply sends from's reply to the message id.
func (w *stillWorld) reply(from core.Handle, id, kind string) {
	w.t.Helper()
	if _, _, err := w.post(context.Background(), Outgoing{Op: core.Operation{Kind: core.OpReply}, From: from, ReplyTo: id, Check: true,
		Args: []string{"--kind", kind, "--notify", "wake", "--body", "VERDICT: CLEAN"}}); err != nil {
		w.t.Fatal(err)
	}
}

// replies has the reviewer reply to the lead's request with a message of kind,
// which leaves the request open, a minute on; the turns of both end after it.
func (w *stillWorld) replies(kind string) time.Time {
	w.t.Helper()
	w.reply("codex-02", w.ref, kind)
	ids, err := amq.IDs(w.Paths.Root(), "codex-01", amq.BoxUnread)
	if err != nil || len(ids) == 0 {
		w.t.Fatalf("the lead's mail: %v (%v)", ids, err)
	}
	h, err := amq.ReadHeader(w.Paths.Root(), "codex-01", amq.BoxUnread, ids[len(ids)-1])
	if err != nil {
		w.t.Fatal(err)
	}
	if f, ok := unwrapQueue(w.AMQ).(*amq.Fake); ok {
		f.OpenObligations.Obligations[0].State = "acknowledged"
	}
	w.clock = w.clock.Add(time.Minute)
	w.turn("codex-02", core.TurnIdle)
	w.turn("codex-01", core.TurnIdle)
	return h.Created
}

// turn records that h's turn started or ended now.
func (w *stillWorld) turn(h core.Handle, phase core.TurnPhase) {
	w.t.Helper()
	rec := recordOf(w.t, w.Env, h)
	if err := w.Store.UpdateTurn(context.Background(), h, func(prev store.TurnRecord, _ bool) (store.TurnRecord, bool) {
		return store.TurnRecord{Seq: prev.Seq + 1, Phase: phase, At: w.clock, Incarnation: rec.lease.Incarnation}, true
	}); err != nil {
		w.t.Fatal(err)
	}
}

// rollout is h's transcript, last written now.
func (w *stillWorld) rollout(h core.Handle, rows ...string) {
	w.t.Helper()
	rec := seedOf(recordOf(w.t, w.Env, h))
	rec.AgentSessionID = "thread-1"
	plant(w.t, w.Env, rec)
	p := writeRollout(w.t, w.TranscriptHome, rows...)
	if err := os.Chtimes(p, w.clock, w.clock); err != nil {
		w.t.Fatal(err)
	}
}

// heard is what the Epic's owner heard of standstills after a look of the
// watcher, taken twice as the watcher looks again and again.
func (w *stillWorld) heard() (bodies []string) {
	w.t.Helper()
	keepers := []agent{recordOf(w.t, w.Env, "codex-01")}
	for range 2 {
		if err := w.watchOnce(context.Background(), w.key, keepers); err != nil {
			w.t.Fatal(err)
		}
	}
	rows, _ := attentionRows(w.t, w.Env, w.hub)
	for _, r := range rows {
		if r.Subject == attentionStandsStill {
			bodies = append(bodies, r.Body)
			if !w.rings(r) {
				w.t.Errorf("a standstill rings nobody: %+v", r)
			}
		}
	}
	return bodies
}

// An Epic whose reviewer stopped with an answer owed is told to its owner
// once, with who owes what to whom, since when, and the error the reviewer's
// own record ends in. It is told again only when something moved and it
// stands still anew, and nobody inside is written to.
func TestAnEpicThatStandsStillIsToldToItsOwnerOnce(t *testing.T) {
	w := newStillWorld(t)
	w.clock = w.asked.Add(5 * time.Minute)
	w.turn("codex-02", core.TurnIdle)
	w.rollout("codex-02", codexIncomplete(w.clock))
	stopped := w.clock

	w.clock = stopped.Add(standsStillAfter - time.Second)
	if got := w.heard(); len(got) != 0 {
		t.Fatalf("told before %s: %q", standsStillAfter, got)
	}
	unread := len(unreadMail(t, w.Env, "codex-01")) + len(unreadMail(t, w.Env, "codex-02"))
	w.clock = stopped.Add(standsStillAfter)
	got := w.heard()
	if len(got) != 1 {
		t.Fatalf("told %d times, want once: %q", len(got), got)
	}
	for _, want := range []string{
		"codex-02 (reviewer) has owed codex-01 (implementer) an answer since " + w.asked.UTC().Format(time.RFC3339),
		`todo ` + w.ref + ` "Review S1"`,
		"nothing has moved since " + stopped.UTC().Format(time.RFC3339),
		"Its last turn ended in an error at " + stopped.UTC().Format(time.RFC3339),
		"Incomplete response returned, reason: max_output_tokens",
	} {
		if !strings.Contains(got[0], want) {
			t.Errorf("the row does not say %q:\n%s", want, got[0])
		}
	}
	if _, rings := attentionRows(t, w.Env, w.hub); rings != 1 {
		t.Errorf("rang %d times, want once", rings)
	}
	if n := len(unreadMail(t, w.Env, "codex-01")) + len(unreadMail(t, w.Env, "codex-02")); n != unread {
		t.Errorf("the Epic's agents have %d unread messages, had %d: one was written to", n, unread)
	}

	w.clock = w.clock.Add(5 * time.Hour)
	if got := w.heard(); len(got) != 1 {
		t.Fatalf("told again with nothing moved: %q", got)
	}
	w.turn("codex-01", core.TurnWorking)
	if got := w.heard(); len(got) != 1 {
		t.Fatalf("told while the lead works: %q", got)
	}
	w.clock = w.clock.Add(time.Minute)
	w.turn("codex-01", core.TurnIdle)
	w.clock = w.clock.Add(standsStillAfter - time.Second)
	if got := w.heard(); len(got) != 1 {
		t.Fatalf("told too early of the next standstill: %q", got)
	}
	w.clock = w.clock.Add(time.Second)
	if got := w.heard(); len(got) != 2 {
		t.Fatalf("told %d times after it stood still anew, want 2: %q", len(got), got)
	}
}

// rung has the doorbells of h land: it was told of all its mail, read or not.
func (w *stillWorld) rung(h core.Handle) {
	w.t.Helper()
	ids, err := amq.Unread(w.Paths.Root(), string(h))
	if err != nil {
		w.t.Fatal(err)
	}
	must(w.t, w.Store.SetAnnounced(h, ids, w.clock))
}

// fails ends a turn of h in an error, as its stop hook records it.
func (w *stillWorld) fails(h core.Handle) {
	w.t.Helper()
	must(w.t, w.Store.PutTurnError(h, store.TurnError{At: w.clock, By: turnKey(recordOf(w.t, w.Env, h)), Detail: "API Error: 529"}))
	w.turn(h, core.TurnIdle)
}

// works starts a turn of h, which ends the mark of its last one.
func (w *stillWorld) works(h core.Handle) {
	w.t.Helper()
	w.clock = w.clock.Add(time.Second)
	must(w.t, w.Store.ClearTurnError(h))
	w.rung(h)
	w.turn(h, core.TurnWorking)
	w.clock = w.clock.Add(time.Second)
}

// A reviewer whose turn ends in an error is told to the Epic's owner when nobody is
// left who would go on: not while the mail about it is on its way to the lead, nor
// while the lead works on it, and as soon as the lead's turn has ended. It is not told
// again when the reviewer goes on and stops for the same, and is for another request.
func TestAnErrorTellsOfAStandstillAtOnce(t *testing.T) {
	w := newStillWorld(t)
	needsFake(t, w.Env)
	w.works("codex-02")
	if err := w.sendSystem(context.Background(), "codex-02", "codex-01", "codex-02: turn_error", "its turn ended in an error"); err != nil {
		t.Fatal(err)
	}
	w.fails("codex-02")
	if got := w.heard(); len(got) != 0 {
		t.Fatalf("told while the lead's doorbell is on its way: %q", got)
	}
	w.works("codex-01")
	if got := w.heard(); len(got) != 0 {
		t.Fatalf("told while the lead works: %q", got)
	}
	w.turn("codex-01", core.TurnIdle)
	got := w.heard()
	if len(got) != 1 {
		t.Fatalf("told %d times once the lead's turn ended, want once: %q", len(got), got)
	}
	for _, want := range []string{"codex-02 (reviewer) has owed codex-01 (implementer) an answer", "Its last turn ended in an error at ", "API Error: 529"} {
		if !strings.Contains(got[0], want) {
			t.Errorf("the row does not say %q:\n%s", want, got[0])
		}
	}
	rows, _ := attentionRows(t, w.Env, w.hub)
	if by := rows[len(rows)-1].By; by != "codex-02" {
		t.Errorf("the row is by %s", by)
	}

	w.works("codex-02")
	w.fails("codex-02")
	for _, after := range []time.Duration{0, standsStillAfter + time.Minute, 5 * time.Hour} {
		w.clock = w.clock.Add(after)
		if got := w.heard(); len(got) != 1 {
			t.Fatalf("told %d times %s after it stopped for the same: %q", len(got), after, got)
		}
	}

	w.asks("codex-02")
	w.works("codex-02")
	w.fails("codex-02")
	if got := w.heard(); len(got) != 2 {
		t.Errorf("told %d times after it stopped over another request, want 2: %q", len(got), got)
	}
}

// asks has the lead ask by for one more review, now.
func (w *stillWorld) asks(by core.Handle) {
	w.t.Helper()
	f, ok := unwrapQueue(w.AMQ).(*amq.Fake)
	if !ok {
		w.t.Fatal("amq itself computes what is open")
	}
	if err := w.mailAs(context.Background(), "codex-01", by, "todo", "Review another", "the range", 0); err != nil {
		w.t.Fatal(err)
	}
	ids, err := amq.Unread(w.Paths.Root(), string(by))
	if err != nil || len(ids) == 0 {
		w.t.Fatalf("the mail of %s: %v (%v)", by, ids, err)
	}
	ref := ids[len(ids)-1]
	f.OpenObligations.Obligations = append(f.OpenObligations.Obligations, amq.Obligation{
		Key: ref, Opener: amq.Opener{ID: ref, Kind: "todo", Subject: "Review another", Created: w.clock},
		OwedBy: amq.Party{Handle: string(by)}, OwedTo: amq.Party{Handle: "codex-01"}, State: "open",
	})
}

// One row tells of everything that has stopped by then: two requests to one agent, or
// two agents at once. None of them makes another row when one of them stops again.
func TestOneStandstillTellsOfAllThatStopped(t *testing.T) {
	for name, by := range map[string]core.Handle{"two requests to one": "codex-02", "two agents": "codex-03"} {
		t.Run(name, func(t *testing.T) {
			w := newStillWorld(t)
			needsFake(t, w.Env)
			w.asks(by)
			w.works("codex-02")
			w.works(by)
			w.fails("codex-02")
			w.fails(by)
			if got := w.heard(); len(got) != 1 || strings.Count(got[0], "Its last turn ended in an error at ") != 2 {
				t.Fatalf("told %d times of both, want once: %q", len(got), got)
			}
			for range 2 {
				w.works("codex-02")
				w.fails("codex-02")
				if got := w.heard(); len(got) != 1 {
					t.Fatalf("told %d times after one stopped again: %q", len(got), got)
				}
				w.clock = w.clock.Add(standsStillAfter + time.Minute)
				if got := w.heard(); len(got) != 1 {
					t.Fatalf("told %d times by the clock: %q", len(got), got)
				}
			}
		})
	}
}

// An error from before the request says nothing of it: the doorbell was typed, and the
// turn that it starts is not recorded yet.
func TestAnOldErrorStopsNoNewRequest(t *testing.T) {
	w := newStillWorld(t)
	needsFake(t, w.Env)
	w.fails("codex-02")
	w.turn("codex-02", core.TurnIdle)
	w.clock = w.clock.Add(5 * time.Minute)
	w.ref, w.asked = "", w.clock
	unwrapQueue(w.AMQ).(*amq.Fake).OpenObligations.Obligations = nil
	w.asks("codex-02")
	w.turn("codex-02", core.TurnIdle) // as if no doorbell were on its way, so that the error alone decides
	w.rung("codex-02")
	if got := w.heard(); len(got) != 0 {
		t.Fatalf("an error from before the request told of it: %q", got)
	}
	w.works("codex-02")
	w.fails("codex-02")
	if got := w.heard(); len(got) != 1 {
		t.Errorf("told %d times of the error that came after it, want once: %q", len(got), got)
	}
}

// The owner's word to the lead of an Epic it heard of starts the clock again: a lead
// that runs and stops with nothing changed is told of once more, after the thirty
// minutes.
func TestAfterTheOwnersWordTimeTellsAgain(t *testing.T) {
	w := newStillWorld(t)
	w.works("codex-02")
	w.fails("codex-02")
	w.rung("codex-01")
	w.turn("codex-01", core.TurnIdle)
	if got := w.heard(); len(got) != 1 {
		t.Fatalf("told %d times, want once: %q", len(got), got)
	}
	w.clock = w.clock.Add(time.Minute)
	if _, _, err := w.Store.AppendHubInbox(context.Background(), w.hub, store.HubInboxEntry{Kind: store.InboxOperator, Epic: w.key.SessionID, HubKey: core.NewHubKey(fakeServer, w.hub), Body: "look at the reviewer", DedupeKey: "word"}, w.clock); err != nil {
		t.Fatal(err)
	}
	w.works("codex-01")
	w.turn("codex-01", core.TurnIdle)
	stopped := w.clock
	for _, at := range []struct {
		after time.Duration
		want  int
	}{{0, 1}, {standsStillAfter - time.Second, 1}, {standsStillAfter, 2}, {5 * time.Hour, 2}} {
		w.clock = stopped.Add(at.after)
		if got := w.heard(); len(got) != at.want {
			t.Fatalf("told %d times %s after the lead stopped again, want %d: %q", len(got), at.after, at.want, got)
		}
	}
}

// A reviewer that left is told of at once too; a command left running may be the
// work, so it waits for that as long as any standstill does.
func TestALeaveTellsOfAStandstillAtOnce(t *testing.T) {
	for _, running := range []bool{false, true} {
		t.Run(fmt.Sprintf("a command runs=%v", running), func(t *testing.T) {
			w := newStillWorld(t)
			if running {
				w.Env.Children = func(int) ([]child, error) { return []child{{"testserver", 2 * time.Minute}}, nil }
			}
			must(t, putSeed(w.Store, departed(seedOf(recordOf(t, w.Env, "codex-02")), w.clock)))
			w.rung("codex-01")
			got := w.heard()
			if running {
				if len(got) != 0 {
					t.Fatalf("told with a command running: %q", got)
				}
				w.clock = w.clock.Add(backgroundPatience * standsStillAfter)
				got = w.heard()
			}
			if len(got) != 1 || !strings.Contains(got[0], "It left at ") {
				t.Errorf("told %d times, want once that it left: %q", len(got), got)
			}
			w.clock = w.clock.Add(5 * time.Hour)
			if got := w.heard(); len(got) != 1 {
				t.Errorf("told again with nothing moved: %q", got)
			}
		})
	}
}

// What stops the lead has a row of its own at once, and no second one for the
// standstill, however long that lasts.
func TestAnErrorOfTheLeadIsToldOnce(t *testing.T) {
	w := newStillWorld(t)
	w.replies("review_response")
	w.works("codex-01")
	w.fails("codex-01")
	for range 2 {
		if got := w.heard(); len(got) != 0 {
			t.Fatalf("told of a standstill beside the lead's own error: %q", got)
		}
		w.clock = w.clock.Add(standsStillAfter + time.Minute)
	}
	rows, _ := attentionRows(t, w.Env, w.hub)
	if len(rows) != 1 || rows[0].Subject != attentionLeadError {
		t.Errorf("the owner has %+v, want the lead's error alone", rows)
	}
}

// What only StandsStillAfter tells of a standstill, since no event does.
func TestWhatOnlyTimeTellsOfAStandstill(t *testing.T) {
	for name, set := range map[string]func(w *stillWorld){
		"a turn that ended well without the answer": func(w *stillWorld) {
			w.works("codex-02")
			w.turn("codex-02", core.TurnIdle)
		},
		"a harness that hangs in its turn": func(w *stillWorld) {
			w.works("codex-02")
			w.rollout("codex-02", codexRowAt(w.clock, "reading"))
		},
		"an error that no hook reported": func(w *stillWorld) {
			w.works("codex-02")
			w.turn("codex-02", core.TurnIdle)
			w.rollout("codex-02", codexIncomplete(w.clock))
		},
		"a doorbell that starts no turn": func(w *stillWorld) {
			w.works("codex-02")
			if err := w.sendSystem(context.Background(), "codex-02", "codex-01", "codex-02: turn_error", "its turn ended in an error"); err != nil {
				w.t.Fatal(err)
			}
			w.fails("codex-02")
			w.rung("codex-01")
		},
		"a doorbell that never lands": func(w *stillWorld) {
			w.works("codex-02")
			if err := w.sendSystem(context.Background(), "codex-02", "codex-01", "codex-02: turn_error", "its turn ended in an error"); err != nil {
				w.t.Fatal(err)
			}
			w.fails("codex-02")
		},
	} {
		t.Run(name, func(t *testing.T) {
			w := newStillWorld(t)
			set(w)
			stopped := w.clock
			for _, after := range []time.Duration{time.Second, standsStillAfter - time.Second} {
				w.clock = stopped.Add(after)
				if got := w.heard(); len(got) != 0 {
					t.Fatalf("told %s after it: %q", after, got)
				}
			}
			w.clock = stopped.Add(standsStillAfter)
			if got := w.heard(); len(got) != 1 {
				t.Errorf("told %d times after %s, want once: %q", len(got), standsStillAfter, got)
			}
		})
	}
}

// A review that answers a todo leaves it open for amq, which closes one only on
// a status labelled done. Once the lead has the answer the move is its own: the
// owner still hears that the Epic stands still, as soon as ever, and that it is
// the lead that stopped. A mere status may be a word on the way, so its sender
// owes the answer still.
func TestAStandstillNamesWhoseMoveItIs(t *testing.T) {
	const has, owes = "codex-01 (implementer) has had the answer of codex-02 (reviewer) since %s, and has stopped: todo ", "It last wrote about it at %s, a status that did not close it."
	for name, c := range map[string]struct {
		kind      string
		then      func(w *stillWorld) // what is written after it
		by        core.Handle
		says, not string
	}{
		"a review": {"review_response", nil, "codex-01", has, "has owed"},
		"a status": {"status", nil, "codex-02", owes, "has had the answer"},
		"a review the lead wrote back to": {"review_response", func(w *stillWorld) {
			ids, err := amq.IDs(w.Paths.Root(), "codex-01", amq.BoxUnread)
			if err != nil {
				w.t.Fatal(err)
			}
			w.reply("codex-01", ids[len(ids)-1], "status")
		}, "codex-01", has, "has owed"},
		"a review beside mail that cannot be read": {"review_response", func(w *stillWorld) {
			ids, err := amq.IDs(w.Paths.Root(), "codex-01", amq.BoxUnread)
			if err != nil {
				w.t.Fatal(err)
			}
			read := filepath.Join(w.Paths.Root(), "agents", "codex-01", filepath.FromSlash(string(amq.BoxDrained)))
			must(w.t, os.MkdirAll(read, 0o700))
			must(w.t, os.WriteFile(filepath.Join(read, ids[len(ids)-1]+"x.md"), []byte("---json\n{\"schema\":1,"), 0o600))
		}, "codex-01", has, "has owed"},
		"a review the reviewer added to": {"review_response", func(w *stillWorld) { w.reply("codex-02", w.ref, "status") }, "codex-01", has, "has owed"},
	} {
		t.Run(name, func(t *testing.T) {
			w := newStillWorld(t)
			at := w.replies(c.kind)
			if c.then != nil {
				c.then(w)
			}
			stopped := w.clock
			w.clock = stopped.Add(standsStillAfter - time.Second)
			if got := w.heard(); len(got) != 0 {
				t.Fatalf("told before %s: %q", standsStillAfter, got)
			}
			w.clock = stopped.Add(standsStillAfter)
			got := w.heard()
			if len(got) != 1 {
				t.Fatalf("told %d times, want once: %q", len(got), got)
			}
			if want := fmt.Sprintf(c.says, at.UTC().Format(time.RFC3339)); !strings.Contains(got[0], want) || strings.Contains(got[0], c.not) {
				t.Errorf("the row does not say %q, or says %q:\n%s", want, c.not, got[0])
			}
			rows, _ := attentionRows(t, w.Env, w.hub)
			if by := rows[len(rows)-1].By; by != c.by {
				t.Errorf("the row is by %s, want %s", by, c.by)
			}
		})
	}
}

// While one request has no answer, the lead that has another's waits for it.
func TestAnAnsweredRequestIsNotNamedBesideAnOwedOne(t *testing.T) {
	answered := debt{ViewObligation: ViewObligation{Ref: "m1"}, answer: amq.Header{ID: "r1"}}
	owed := debt{ViewObligation: ViewObligation{Ref: "m2"}, word: amq.Header{ID: "r2"}}
	if got := standing([]debt{answered, owed}); len(got) != 1 || got[0].Ref != "m2" {
		t.Errorf("standing: %+v, want m2 alone", got)
	}
	if got := standing([]debt{answered}); len(got) != 1 {
		t.Errorf("standing: %+v, want the answered one", got)
	}
}

// The view a corex before opened_at stored is enough: the Epic is told of the
// moment its watcher is the new one, with no rebuild of the view.
func TestAStandstillIsReadFromAnOlderView(t *testing.T) {
	w := newStillWorld(t)
	w.heard() // stores the view
	editJSON(t, w.Paths.ViewPath(w.key.SessionID), func(doc map[string]any) {
		o := doc["obligations"].([]any)[0].(map[string]any)
		delete(o, "opened_at")
		o["age_seconds"] = 0
	})
	w.clock = w.clock.Add(standsStillAfter + time.Second)
	if got := w.heard(); len(got) != 1 {
		t.Fatalf("told %d times, want once: %q", len(got), got)
	}
}

// A command left running in the background may be a job the Epic waits for or a
// server that never ends. The owner hears of the Epic, later than of one with
// none, once per standstill, and is told what still runs.
func TestAStandstillWithACommandLeftRunningIsToldLater(t *testing.T) {
	claudeShows := func(st rex.Status) func(w *stillWorld) {
		return func(w *stillWorld) {
			s := seedOf(recordOf(w.t, w.Env, "codex-03"))
			s.Kind = core.Claude
			plant(w.t, w.Env, s)
			st.UpdatedAt = w.clock.Add(time.Second)
			w.term.states = map[string]rex.Status{"block:w": st}
		}
	}
	captured := capturedStatus(t, outlivedTurn)
	unnamed := captured
	unnamed.Running = nil
	for name, c := range map[string]struct {
		set  func(w *stillWorld)
		says string
	}{
		"a child of the harness's process": {func(w *stillWorld) {
			w.Env.Children = func(int) ([]child, error) {
				return []child{{"codex-code-mode-", time.Hour}, {"node", 30 * time.Second}, {"testserver", 2 * time.Minute}}, nil
			}
		}, `codex-01 (implementer) left running in the background: "testserver"`},
		"what Claude's status names":                           {claudeShows(captured), `codex-03 (implementer) left running in the background: "Sleep 200 seconds monitor", "Run sleep 100 in the background", "Run sleep 200 in the background"`},
		"what Claude's status lists once a later turn is done": {claudeShows(capturedStatus(t, doneOver)), `codex-03 (implementer) left running in the background: "Run sleep 200 in the background"`},
		"what Claude's status counts":                          {claudeShows(unnamed), `codex-03 (implementer) left running in the background: "1 monitor still running"`},
	} {
		t.Run(name, func(t *testing.T) {
			w := newStillWorld(t)
			c.set(w)
			stopped := w.clock
			w.clock = stopped.Add(backgroundPatience*standsStillAfter - time.Second)
			if got := w.heard(); len(got) != 0 {
				t.Fatalf("told before %s: %q", backgroundPatience*standsStillAfter, got)
			}
			w.clock = stopped.Add(backgroundPatience * standsStillAfter)
			got := w.heard()
			if len(got) != 1 || !strings.Contains(got[0], c.says) || strings.Contains(got[0], "code-mode") || strings.Contains(got[0], "node") {
				t.Fatalf("told %d times, want once, with %q: %q", len(got), c.says, got)
			}
			w.clock = w.clock.Add(5 * time.Hour)
			if got := w.heard(); len(got) != 1 {
				t.Fatalf("told again with nothing moved: %q", got)
			}
		})
	}
}

// An Epic that works, waits for its owner or for the user, or lets a job run
// for less than TestAStandstillWithACommandLeftRunningIsToldLater says does not
// stand still.
func TestWhatIsNoStandstill(t *testing.T) {
	keep := func(kind, subject string) func(w *stillWorld) {
		return func(w *stillWorld) {
			w.t.Helper()
			ctx := context.Background()
			w.clock = w.clock.Add(time.Second)
			x, _, err := w.Store.AppendHubInbox(ctx, w.hub, store.HubInboxEntry{Epic: w.key.SessionID, HubKey: core.NewHubKey(fakeServer, w.hub),
				Kind: kind, Subject: subject, By: "codex-01", Body: "which one?", HandBackSeq: 1, DedupeKey: kind + subject}, w.clock)
			if err != nil {
				w.t.Fatal(err)
			}
			switch kind {
			case store.InboxHandBack:
				w.noteHandBackIntervention(ctx, w.key.SessionID, store.HandBackRef{Seq: 1, Digest: "sha256:hb1", By: "codex-01", At: x.At}, &x, x.At)
			case store.InboxAttention:
				if err := w.noteInterventionOfAttention(ctx, w.key.SessionID, x); err != nil {
					w.t.Fatal(err)
				}
			}
		}
	}
	answer := func(w *stillWorld) { // to what the owner wrote last
		w.t.Helper()
		entries, err := w.Store.HubInbox(w.hub)
		if err != nil {
			w.t.Fatal(err)
		}
		w.clock = w.clock.Add(time.Second)
		if _, _, err := w.Store.AppendHubInbox(context.Background(), w.hub, store.HubInboxEntry{Epic: w.key.SessionID, HubKey: core.NewHubKey(fakeServer, w.hub),
			Kind: store.InboxAttention, Subject: attentionAnswer, By: "codex-01", Body: "main", DedupeKey: "answer", InReplyTo: entries[len(entries)-1].Seq}, w.clock); err != nil {
			w.t.Fatal(err)
		}
	}
	status := func(block string, st rex.Status) func(w *stillWorld) {
		return func(w *stillWorld) {
			w.term.states = map[string]rex.Status{block: st}
		}
	}
	started := func(name string, after time.Duration) func(w *stillWorld) {
		return func(w *stillWorld) {
			w.Env.Children = func(int) ([]child, error) { return []child{{name, after}}, nil }
		}
	}
	for name, c := range map[string]struct {
		set  func(w *stillWorld)
		told bool
	}{
		"an agent in its turn": {set: func(w *stillWorld) {
			w.clock = w.clock.Add(standsStillAfter)
			w.turn("codex-03", core.TurnWorking)
			w.clock = w.clock.Add(-standsStillAfter)
		}},
		"a call that still runs in a quiet turn": {set: func(w *stillWorld) {
			w.turn("codex-02", core.TurnWorking)
			w.rollout("codex-02", openCodexCall(w.clock))
		}},
		"a turn whose record stopped": {told: true, set: func(w *stillWorld) {
			w.turn("codex-02", core.TurnWorking)
			w.rollout("codex-02", codexRowAt(w.clock, "reading"))
		}},
		"a turn that says it works, with no record": {set: func(w *stillWorld) {
			w.turn("codex-02", core.TurnWorking)
			status("block:n", rex.Status{State: "working", App: "codex", UpdatedAt: w.clock.Add(-time.Second)})(w)
		}},
		"a dialog for the user": {set: status("block:n", rex.Status{State: "blocked", App: "codex"})},
		"a hand-back":           {set: keep(store.InboxHandBack, "")},
		"a question":            {set: keep(store.InboxAttention, attentionQuestion)},
		"an amendment": {set: func(w *stillWorld) {
			w.clock = w.clock.Add(time.Second)
			a := store.Amendment{AmID: "am-1", SessionID: w.key.SessionID, HubDir: w.hub, BaseRevision: 1, Words: "expand scope", ProposedAt: w.clock}.Sealed()
			if err := w.Store.PutAmendment(a, nil); err != nil {
				w.t.Fatal(err)
			}
			if err := w.reconcileAmendments(context.Background(), w.key.SessionID, w.clock); err != nil {
				w.t.Fatal(err)
			}
		}},
		"a flare": {set: keep(store.InboxAttention, "lead_flag_blocked")},
		"a flare with an untargeted word after it": {set: func(w *stillWorld) {
			keep(store.InboxAttention, "lead_flag_blocked")(w)
			keep(store.InboxOperator, "go on")(w)
		}},
		"a turn error of the lead, which waits for nobody": {told: true, set: keep(store.InboxAttention, attentionLeadError)},
		"a hand-back that was answered": {told: true, set: func(w *stillWorld) {
			keep(store.InboxHandBack, "")(w)
			keep(store.InboxOperator, "go on")(w)
		}},
		"a hand-back whose owner asked and was answered": {set: func(w *stillWorld) {
			keep(store.InboxHandBack, "")(w)
			keep(store.InboxOperator, "which branch?")(w)
			answer(w)
		}},
		"an answer to the owner with no hand-back": {told: true, set: func(w *stillWorld) {
			keep(store.InboxOperator, "which branch?")(w)
			answer(w)
		}},
		"a hand-back answered with more work after a question was": {told: true, set: func(w *stillWorld) {
			keep(store.InboxHandBack, "")(w)
			keep(store.InboxOperator, "which branch?")(w)
			answer(w)
			keep(store.InboxOperator, "go on")(w)
		}},
		"a stop of the Epic": {set: func(w *stillWorld) {
			if err := w.Store.PutEpicStop(store.EpicStop{SessionID: w.key.SessionID, By: "claude-09", At: w.clock}); err != nil {
				w.t.Fatal(err)
			}
			if err := w.projectStop(context.Background(), w.key.SessionID, w.clock); err != nil {
				w.t.Fatal(err)
			}
		}},
		"nothing owed": {set: func(w *stillWorld) {
			needsFake(w.t, w.Env)
			noOpenObligations(w.Env)
		}},
		"an answer owed outside the Epic": {set: func(w *stillWorld) {
			needsFake(w.t, w.Env)
			w.owes("codex-01", "claude-09")
		}},
		"an agent that left on its own": {told: true, set: func(w *stillWorld) {
			if err := putSeed(w.Store, departed(seedOf(recordOf(w.t, w.Env, "codex-02")), w.clock)); err != nil {
				w.t.Fatal(err)
			}
		}},
		"an agent retired as finished": {set: func(w *stillWorld) {
			s := departed(seedOf(recordOf(w.t, w.Env, "codex-02")), w.clock)
			s.DepartReason = store.DepartRetired
			if err := putSeed(w.Store, s); err != nil {
				w.t.Fatal(err)
			}
		}},
		"a command that outlives its turn":  {set: started("sleep", 2*time.Minute)},
		"a helper of the harness, no job":   {told: true, set: started("codex-code-mode-", 2*time.Minute)},
		"a server the harness started with": {told: true, set: started("node", 30*time.Second)},
		"a background command of Claude's": {set: func(w *stillWorld) {
			s := seedOf(recordOf(w.t, w.Env, "codex-03"))
			s.Kind = core.Claude
			plant(w.t, w.Env, s)
			status("block:w", rex.Status{State: "working", App: "claude-code", Msg: "1 shell still running", UpdatedAt: w.clock.Add(time.Second)})(w)
		}},
	} {
		t.Run(name, func(t *testing.T) {
			w := newStillWorld(t)
			c.set(w)
			w.clock = w.clock.Add(standsStillAfter + time.Minute)
			if got := w.heard(); (len(got) == 1) != c.told || len(got) > 1 {
				t.Errorf("told %d times, want told %v: %q", len(got), c.told, got)
			}
		})
	}
}

// needsFake skips a case that states obligations no mail of its world makes.
func needsFake(t *testing.T, e Env) {
	t.Helper()
	if _, ok := unwrapQueue(e.AMQ).(*amq.Fake); !ok {
		t.Skip("states its obligations to amq.Fake")
	}
}

// An open obligation is as old as it is when it is read, whatever its age was
// when the view was stored, and in a view stored before opened_at too.
func TestAnObligationsAgeIsItsAgeNow(t *testing.T) {
	w := newStillWorld(t)
	w.clock = w.asked.Add(405 * time.Second)
	w.heard()
	age := func() (int64, time.Time) {
		t.Helper()
		b, err := w.ReadSessionView(context.Background(), Location{Block: "block:o"}, "")
		if err != nil {
			t.Fatal(err)
		}
		var v SessionView
		if err := json.Unmarshal(b, &v); err != nil {
			t.Fatal(err)
		}
		if len(v.Obligations) != 1 {
			t.Fatalf("obligations %+v", v.Obligations)
		}
		return v.Obligations[0].AgeSeconds, v.Obligations[0].OpenedAt
	}
	w.clock = w.asked.Add(2271 * time.Second)
	if got, opened := age(); got != 2271 || !opened.Equal(w.asked) {
		t.Errorf("age %d s, opened at %s; want 2271 s since %s", got, opened, w.asked)
	}
	editJSON(t, w.Paths.ViewPath(w.key.SessionID), func(doc map[string]any) {
		o := doc["obligations"].([]any)[0].(map[string]any)
		delete(o, "opened_at")
		o["age_seconds"] = 405
	})
	if got, _ := age(); got != 2271 {
		t.Errorf("age %d s from a view of v1.10.0, want 2271", got)
	}
}

// The processes a pid started are read from the OS, with their names and how
// long after it they started.
func TestChildrenOfAreReadFromTheOS(t *testing.T) {
	p, err := os.StartProcess("/bin/sleep", []string{"sleep", "300"}, &os.ProcAttr{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = p.Kill(); _, _ = p.Wait() })
	children, err := childrenOf(os.Getpid())
	if err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(children, func(c child) bool { return c.Name == "sleep" && c.After >= 0 && c.After < time.Hour }) {
		t.Errorf("children %+v have no sleep", children)
	}
}

func TestStandstillAndLeadStalledAutoResolveOnRecovery(t *testing.T) {
	ctx := context.Background()
	t.Run("standstill resolves when debts clear or activity resumes, not on nil Obligations", func(t *testing.T) {
		w := newStillWorld(t)
		w.clock = w.clock.Add(standsStillAfter + time.Minute)
		if got := w.heard(); len(got) != 1 {
			t.Fatalf("expected 1 standstill notice, got %d", len(got))
		}
		st, ok, err := w.Store.EpicStateOf(w.key.SessionID)
		if err != nil || !ok || len(st.OpenInterventions()) != 1 || st.OpenInterventions()[0].Kind != store.InterventionStandstill {
			t.Fatalf("open interventions = %+v ok=%v err=%v, want 1 open standstill", st.OpenInterventions(), ok, err)
		}
		// Unreadable/nil Obligations + nil term must preserve open standstill.
		w.resolveStandstillIfMoved(ctx, w.key, SessionView{Obligations: nil}, nil)
		st, _, _ = w.Store.EpicStateOf(w.key.SessionID)
		if len(st.OpenInterventions()) != 1 {
			t.Fatalf("nil Obligations resolved standstill prematurely: %+v", st.Interventions)
		}
		// S2-5: Truncated empty Obligations must NOT clear standstill.
		w.resolveStandstillIfMoved(ctx, w.key, SessionView{
			Obligations:  []ViewObligation{},
			Limits:       ViewLimits{ObligationsOmitted: 1},
			CoverageGaps: []CoverageGap{{Kind: GapObligations}},
		}, nil)
		st, _, _ = w.Store.EpicStateOf(w.key.SessionID)
		if len(st.OpenInterventions()) != 1 {
			t.Fatalf("truncated Obligations resolved standstill prematurely: %+v", st.Interventions)
		}
		// S2-5: A blocked permission dialog must NOT count as progress clearing standstill.
		w.term.mu.Lock()
		w.term.states = map[string]rex.Status{"block:w": {State: "blocked", Kind: "permission", Msg: "approve Bash", UpdatedAt: w.clock}}
		w.term.mu.Unlock()
		openDebts := []ViewObligation{{Ref: w.ref, Kind: "todo", Subject: "Review S1", OwedBy: "codex-02", OwedTo: "codex-01", OpenedAt: w.asked}}
		w.resolveStandstillIfMoved(ctx, w.key, SessionView{Obligations: openDebts}, w.term)
		st, _, _ = w.Store.EpicStateOf(w.key.SessionID)
		if len(st.OpenInterventions()) != 1 {
			t.Fatalf("blocked dialog resolved standstill prematurely: %+v", st.Interventions)
		}
		// S2-5 (R2): A delayed unbacked OSC working report predating OpenedAt
		// must NOT clear standstill.
		openedAt := st.OpenInterventions()[0].OpenedAt
		w.term.mu.Lock()
		w.term.states = map[string]rex.Status{"block:w": {State: "working", UpdatedAt: openedAt.Add(-time.Minute)}}
		w.term.mu.Unlock()
		w.resolveStandstillIfMoved(ctx, w.key, SessionView{Obligations: openDebts}, w.term)
		st, _, _ = w.Store.EpicStateOf(w.key.SessionID)
		if len(st.OpenInterventions()) != 1 {
			t.Fatalf("stale working status predating OpenedAt resolved standstill prematurely: %+v", st.Interventions)
		}
		// Positive working activity strictly after OpenedAt resolves standstill.
		w.clock = openedAt.Add(time.Minute)
		w.term.mu.Lock()
		w.term.states = map[string]rex.Status{"block:w": {State: "working", UpdatedAt: openedAt.Add(30 * time.Second)}}
		w.term.mu.Unlock()
		w.resolveStandstillIfMoved(ctx, w.key, SessionView{Obligations: openDebts}, w.term)
		st, _, _ = w.Store.EpicStateOf(w.key.SessionID)
		if len(st.OpenInterventions()) != 0 {
			t.Fatalf("post-standstill working activity did not resolve standstill: %+v", st.Interventions)
		}
		if st.Interventions[0].ResolvedReason != resolveRecovered {
			t.Fatalf("resolved_reason = %q, want %q", st.Interventions[0].ResolvedReason, resolveRecovered)
		}
		// Re-open standstill after fresh quiet window, then verify complete
		// empty Obligations clears it.
		w.clock = w.clock.Add(standsStillAfter + time.Minute)
		w.term.mu.Lock()
		w.term.states = nil
		w.term.mu.Unlock()
		if _, _, err := w.openIntervention(ctx, InterventionRequest{
			Session: w.key.SessionID, Kind: store.InterventionStandstill, Occurrence: "still-2",
			Summary: "stands still again", At: w.clock,
		}); err != nil {
			t.Fatal(err)
		}
		w.clock = w.clock.Add(time.Minute)
		w.resolveStandstillIfMoved(ctx, w.key, SessionView{Obligations: []ViewObligation{}}, nil)
		st, _, _ = w.Store.EpicStateOf(w.key.SessionID)
		if len(st.OpenInterventions()) != 0 {
			t.Fatalf("empty Obligations did not resolve standstill: %+v", st.Interventions)
		}
		if st.Interventions[len(st.Interventions)-1].ResolvedReason != resolveRecovered {
			t.Fatalf("reopened debt-clear resolved_reason = %q, want %q", st.Interventions[len(st.Interventions)-1].ResolvedReason, resolveRecovered)
		}
	})

	// S2-5: Unreadable lead ProgramStatus must NOT resolve an open lead_stalled.
	t.Run("unreadable ProgramStatus does not resolve lead_stalled", func(t *testing.T) {
		e, term, orch, s, now, _ := healthWorld(t)
		stalled := seed{
			Handle: orch.Handle, Kind: core.Codex, Role: implementerRole, Server: orch.Server,
			BlockID: orch.BlockID, SessionID: orch.SessionID, AgentPID: os.Getpid(), AdoptedAt: *now,
			AgentSessionID: "codex-stalled",
		}
		writeRollout(t, e.TranscriptHome, codexCall)
		rec := plant(t, e, stalled)
		*now = time.Date(2026, 11, 10, 1, 0, 0, 0, time.UTC).Add(core.StalledFor + time.Minute)
		if _, _, err := e.openIntervention(ctx, InterventionRequest{
			Session: rec.SessionID, Kind: store.InterventionLeadStalled, Occurrence: "stall-unreadable",
			By: rec.Handle, Incarnation: e.incarnationOf(rec.Handle), Summary: "lead stalled", At: *now,
		}); err != nil {
			t.Fatal(err)
		}
		bad := &errProgramStatusTerm{Terminal: term, err: errors.New("rex: status unreadable")}
		if err := e.healthWithTracker(ctx, rec, s, bad, rec, newAttentionRingTracker()); err != nil {
			t.Fatal(err)
		}
		st, _, _ := e.Store.EpicStateOf(rec.SessionID)
		if len(st.OpenInterventions()) != 1 {
			t.Fatalf("unreadable ProgramStatus resolved lead_stalled: %+v", st.Interventions)
		}
	})

	t.Run("lead_stalled resolves only for the stalled lead's own recovery or takeover", func(t *testing.T) {
		e, key, _ := leadAttentionWorld(t)
		lead := recordOf(t, e, "claude-01")
		inc := e.incarnationOf(lead.Handle)
		if _, _, err := e.openIntervention(ctx, InterventionRequest{
			Session: key.SessionID, Kind: store.InterventionLeadStalled, Occurrence: "stall-1",
			By: lead.Handle, Incarnation: inc, Summary: "lead stalled", At: e.Now(),
		}); err != nil {
			t.Fatal(err)
		}
		// A healthy turn of another handle leaves lead_stalled open.
		other := seed{Handle: "claude-02", Kind: core.Claude, Role: implementerRole, Server: key.Server, SessionID: key.SessionID, BlockID: "block:other", AgentPID: os.Getpid(), AdoptedAt: e.Now()}
		add(t, e, other)
		e.clearTurnError(ctx, core.Claude, Location{Server: key.Server, Block: "block:other"}, HookInput{})
		st, _, _ := e.Store.EpicStateOf(key.SessionID)
		if len(st.OpenInterventions()) != 1 {
			t.Fatalf("another agent resolved lead_stalled: %+v", st.Interventions)
		}
		// A healthy turn of the lead itself resolves lead_stalled as recovered.
		e.clearTurnError(ctx, core.Claude, Location{Server: key.Server, Block: lead.BlockID}, HookInput{})
		st, _, _ = e.Store.EpicStateOf(key.SessionID)
		if len(st.OpenInterventions()) != 0 || st.Interventions[0].ResolvedReason != resolveRecovered {
			t.Fatalf("lead's own turn did not resolve lead_stalled: %+v", st.Interventions)
		}
		// Re-open a second stall and verify takeover resolves it as taken_over.
		if _, _, err := e.openIntervention(ctx, InterventionRequest{
			Session: key.SessionID, Kind: store.InterventionLeadStalled, Occurrence: "stall-2",
			By: lead.Handle, Incarnation: inc, Summary: "lead stalled again", At: e.Now().Add(time.Minute),
		}); err != nil {
			t.Fatal(err)
		}
		e.resolveTakenOverFaults(ctx, key.SessionID, []faultLead{{By: "claude-99", Incarnation: "new"}}, e.Now().Add(2*time.Minute))
		st, _, _ = e.Store.EpicStateOf(key.SessionID)
		if len(st.OpenInterventions()) != 0 || st.Interventions[1].ResolvedReason != resolveTakenOver {
			t.Fatalf("takeover did not resolve lead_stalled: %+v", st.Interventions)
		}
	})
}

type errProgramStatusTerm struct {
	Terminal
	err error
}

func (t *errProgramStatusTerm) ProgramStatus(context.Context, string) (rex.Status, bool, error) {
	return rex.Status{}, false, t.err
}
