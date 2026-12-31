package store

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/loaful/corex/internal/core"
)

// later adds to the JSON object at path, and to every object at each of
// within, a member a later corex would have written.
func later(t *testing.T, path string, within ...string) {
	t.Helper()
	doc := docAt(t, path)
	doc["later"] = map[string]any{"name": "x", "n": 1}
	for _, key := range within {
		switch v := doc[key].(type) {
		case map[string]any:
			v["later"] = key
		case []any:
			for _, o := range v {
				o.(map[string]any)["later"] = key
			}
		default:
			t.Fatalf("%s has no %s to add to: %v", path, key, doc)
		}
	}
	b, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, b, 0o600); err != nil {
		t.Fatal(err)
	}
}

func docAt(t *testing.T, path string) map[string]any {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	if err := json.Unmarshal(b, &doc); err != nil {
		t.Fatal(err)
	}
	return doc
}

// keeps reports each object of path, the whole and those at within, that lost
// what later added.
func keeps(t *testing.T, what, path string, within ...string) {
	t.Helper()
	doc := docAt(t, path)
	if m, _ := doc["later"].(map[string]any); m["name"] != "x" || m["n"] != float64(1) {
		t.Errorf("%s: the record lost what a later corex wrote: %v", what, slices.Sorted(maps.Keys(doc)))
	}
	for _, key := range within {
		objs, ok := doc[key].([]any)
		if !ok {
			objs = []any{doc[key]}
		}
		for _, o := range objs {
			if m, _ := o.(map[string]any); m["later"] != key {
				t.Errorf("%s: %s lost what a later corex wrote: %v", what, key, m)
			}
		}
	}
}

// An agent's records are rewritten all through its life, by a session watcher
// that may be older than the corex that wrote them: a move, a departure and
// its settling, a hook's repeated adoption. None takes away what a later corex
// wrote. (A watcher of v1.9 took the project of each agent it moved.)
func TestAgentRecordsKeepWhatALaterCorexWrote(t *testing.T) {
	s := testStore(t)
	at := time.Now().UTC()
	mustIdentity(t, s, Identity{Handle: "claude-01", Kind: core.Claude, Sessions: []string{"s1"}})
	l := mustLease(t, s, leaseIn("claude-01", "block:1", 7), at)
	id, lease := s.identityPath("claude-01"), s.leasePath("claude-01")
	later(t, id, "fence")
	later(t, lease)

	if err := s.Moved("claude-01", "session:2", "window:2", at); err != nil {
		t.Fatal(err)
	}
	keeps(t, "a move", id, "fence")
	keeps(t, "a move", lease)

	again := leaseIn("claude-01", "block:1", 7)
	again.Adopting = true
	mustLease(t, s, again, at)
	keeps(t, "the same process adopted again", id, "fence")
	keeps(t, "the same process adopted again", lease)

	if err := s.FinishAdoption("claude-01", l.Epoch); err != nil {
		t.Fatal(err)
	}
	keeps(t, "a finished adoption", lease)

	if ok, err := s.ReleaseLease("claude-01", l.Epoch, Departure{Reason: DepartReplaced, At: at, Unfinished: true}); err != nil || !ok {
		t.Fatalf("release: %v %v", ok, err)
	}
	keeps(t, "a departure", id, "fence")
	later(t, id, "fence", "last_placement")
	if err := s.FinishDeparture("claude-01"); err != nil {
		t.Fatal(err)
	}
	keeps(t, "a settled departure", id, "fence", "last_placement")
}

// A new process of a handle is a new lease: it takes nothing from the one
// before it, whatever that held.
func TestANewLeaseTakesNothingFromTheLast(t *testing.T) {
	s := testStore(t)
	at := time.Now().UTC()
	mustIdentity(t, s, Identity{Handle: "claude-01", Kind: core.Claude})
	mustLease(t, s, leaseIn("claude-01", "block:1", 7), at)
	later(t, s.leasePath("claude-01"))
	mustLease(t, s, leaseIn("claude-01", "block:1", 8), at)
	if doc := docAt(t, s.leasePath("claude-01")); doc["later"] != nil {
		t.Errorf("another process's lease has what the last one held: %v", doc)
	}
}

// The records of an Epic's session, changed one after the other as an Epic
// runs, keep what a later corex wrote too.
func TestSessionRecordsKeepWhatALaterCorexWrote(t *testing.T) {
	s := testStore(t)
	at := time.Now().UTC()

	link := core.Link{Hub: "/hub", Epic: core.SessionKey{Server: "srv", SessionID: "session:1"}}
	if err := s.PutLink(link); err != nil {
		t.Fatal(err)
	}
	later(t, s.linkPath(link))
	links, err := s.Links()
	if err != nil || len(links) != 1 {
		t.Fatalf("links %v: %v", links, err)
	}
	links[0].PreferredPersonal = "claude-02"
	if err := s.UpdateLink(links[0]); err != nil {
		t.Fatal(err)
	}
	keeps(t, "a link", s.linkPath(link))

	if err := s.PutSessionPolicy(SessionPolicy{Kind: PolicyEpic, SessionID: "session:1"}); err != nil {
		t.Fatal(err)
	}
	policy := s.P.policyPath("session:1")
	later(t, policy)
	p, _, err := s.SessionPolicy("session:1")
	if err != nil {
		t.Fatal(err)
	}
	p.LeadHandle = "claude-01"
	if err := s.PutSessionPolicy(p); err != nil {
		t.Fatal(err)
	}
	keeps(t, "a claimed lead", policy)

	lc := EpicLifecycle{SessionID: "session:1", State: EpicOpened}
	first := HandBack{By: "claude-01", At: at, Body: "one", Seq: 1, Digest: "d1"}
	lc.NoteHandBack(first)
	if err := s.PutEpicLifecycle(lc); err != nil {
		t.Fatal(err)
	}
	life := s.P.lifecyclePath("session:1")
	later(t, life, "hand_backs")
	if lc, _, err = s.EpicLifecycle("session:1"); err != nil {
		t.Fatal(err)
	}
	first.OpHash = "op"
	lc.NoteHandBack(first)
	lc.Advance(EpicClosed, at)
	if err := s.PutEpicLifecycle(lc); err != nil {
		t.Fatal(err)
	}
	keeps(t, "a closed Epic", life, "hand_backs")

	// A stop is lifted for a message and put back when that was not mailed;
	// a hand-back is stored again under the Seq the lifecycle gave it.
	if err := s.PutEpicStop(EpicStop{SessionID: "session:1", By: "claude-01", At: at}); err != nil {
		t.Fatal(err)
	}
	later(t, s.P.stopPath("session:1"))
	st, _, err := s.EpicStop("session:1")
	if err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(s.EndEpicStop(context.Background(), "session:1", StopClearer{Op: "op-1", Hub: "/hub"}, at), s.PutEpicStop(st)); err != nil {
		t.Fatal(err)
	}
	keeps(t, "a stop put back", s.P.stopPath("session:1"))
	// The record of a stop cleared is written again by the next clear, and
	// takes nothing from what a later corex wrote of it.
	later(t, s.P.stopEndPath("session:1"))
	if err := s.EndEpicStop(context.Background(), "session:1", StopClearer{Agent: "claude-01"}, at.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	keeps(t, "a stop cleared again", s.P.stopEndPath("session:1"))
	if err := s.PutHandBack("session:1", first); err != nil {
		t.Fatal(err)
	}
	later(t, s.P.handBackPath("session:1"))
	hb, _, err := s.HandBack("session:1")
	if err != nil {
		t.Fatal(err)
	}
	hb.Seq = 2
	if err := s.PutHandBack("session:1", hb); err != nil {
		t.Fatal(err)
	}
	keeps(t, "a renumbered hand-back", s.P.handBackPath("session:1"))

	if err := s.PutPendingRevives("session:1", map[core.Handle]PendingRevive{"claude-01": {AgentSessionID: "s1"}}); err != nil {
		t.Fatal(err)
	}
	revive := s.P.revivePath("session:1")
	doc := docAt(t, revive)
	doc["claude-01"].(map[string]any)["later"] = "x"
	b, _ := json.Marshal(doc)
	if err := os.WriteFile(revive, b, 0o600); err != nil {
		t.Fatal(err)
	}
	pending, err := s.PendingRevives("session:1")
	if err != nil {
		t.Fatal(err)
	}
	pending["claude-02"] = PendingRevive{AgentSessionID: "s2"}
	if err := s.PutPendingRevives("session:1", pending); err != nil {
		t.Fatal(err)
	}
	if m := docAt(t, revive)["claude-01"].(map[string]any); m["later"] != "x" {
		t.Errorf("a pending revive lost what a later corex wrote: %v", m)
	}
}

// The bit an earlier version wrote as "delegated", or under its older name
// "unattended", is read from the record's Unknown and never written anew: a
// record it marked is refused the Operator, and the bit leaves when the
// record is written again without it.
func TestTheRetiredDelegatedBitIsReadFromUnknown(t *testing.T) {
	for _, key := range []string{"delegated", "unattended"} {
		s := testStore(t)
		mustIdentity(t, s, Identity{Handle: "claude-01", Kind: core.Claude})
		path := s.identityPath("claude-01")
		doc := docAt(t, path)
		doc[key] = true
		b, _ := json.Marshal(doc)
		if err := os.WriteFile(path, b, 0o600); err != nil {
			t.Fatal(err)
		}
		id, _, err := s.IdentityOf("claude-01")
		if err != nil || !RetiredDelegated(id.Unknown) {
			t.Fatalf("%s: retired bit %v: %v", key, RetiredDelegated(id.Unknown), err)
		}
		id.Unknown = nil
		mustIdentity(t, s, id)
		if id, _, err = s.IdentityOf("claude-01"); err != nil || RetiredDelegated(id.Unknown) {
			t.Errorf("%s: the bit came back: %v (%v)", key, docAt(t, path), err)
		}
	}
}
