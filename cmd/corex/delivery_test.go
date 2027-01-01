package main

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/store"
)

// epicDeliveryWorld is an Epic of a Hub with a grant at r1 and its lead's
// hand-back recorded, the Hub's personal agent as the Control-Plane seat that
// claims and drives the delivery through the CLI, and no network.
func epicDeliveryWorld(t *testing.T) (s store.Store, session, digest string) {
	t.Helper()
	var hub string
	s, session, hub = epicAttentionWorld(t, "claude-09")
	now := time.Now().UTC()
	// The personal agent's session is the Hub's: the seat it speaks for.
	if err := s.PutSessionPolicy(store.SessionPolicy{Kind: store.PolicyHub, SessionID: "session:hub", Server: "unix:///t.sock",
		HubKey: core.NewHubKey("unix:///t.sock", hub), CreatedAt: now}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.PutGrant(store.Grant{SessionID: session, Asked: "run it", RelayedBy: "claude-09", RelayedAt: now}); err != nil {
		t.Fatal(err)
	}
	chain, _, err := s.GrantChain(session)
	if err != nil || len(chain.Links) != 1 {
		t.Fatalf("r1: %+v %v", chain, err)
	}
	r1 := chain.Head()
	const report = "## Review queue\n- S1 merged\n"
	digest = store.HandBackWithGrant(store.HandBackDigest(report), 1, r1.SHA256)
	if err := s.PutHandBack(session, store.HandBack{By: "claude-01", At: now, Body: report, Seq: 1, Digest: digest, GrantRevision: 1, GrantSHA256: r1.SHA256}); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CLAUDE_CODE_SESSION_ID", "cli-personal")
	return s, session, digest
}

// The publication path is driven end to end through the CLI the publishing
// adapter runs, offline: the claim, its durable intent (which mints the
// attempt), the dispatch fence written before the external call, and the
// remote's outcome of that attempt. The mutex, the fence, the attempt's
// identity, and the landed identity hold at every step.
func TestEpicDeliveryPublicationThroughTheCLI(t *testing.T) {
	s, session, digest := epicDeliveryWorld(t)
	claim := func(opID string) (int, envelope) {
		return machine(t, "epic", "delivery-claim", session, "--expected-seq", "1", "--expected-digest", digest, "--work-epoch", "0", "--op-id", opID)
	}
	deliver := func(attemptID, state, opID string) (int, envelope) {
		args := []string{"epic", "delivery", session, "--state", state, "--op-id", opID}
		if attemptID != "" {
			args = append(args, "--attempt-id", attemptID)
		}
		return machine(t, args...)
	}
	code, env := claim("op-claim")
	if code != 0 || !env.OK {
		t.Fatalf("the claim: exit %d %+v", code, env.Error)
	}
	var c struct {
		ClaimID             string `json:"claim_id"`
		State               string `json:"state"`
		PublicationInFlight bool   `json:"publication_in_flight"`
	}
	if err := json.Unmarshal(env.Data, &c); err != nil || c.ClaimID == "" || c.State != store.DeliveryHeld || !c.PublicationInFlight {
		t.Fatalf("the claim: %s (%v)", env.Data, err)
	}
	// A second claim while it stands is refused publication_in_flight.
	if code, env := claim("op-claim-2"); code != 5 || env.code() != "conflict" || env.Error.Details["reason"] != "publication_in_flight" {
		t.Fatalf("a second claim: exit %d %+v", code, env.Error)
	}
	// The intent names the claim and mints the attempt.
	code, env = machine(t, "epic", "delivery", session, "--state", "intent", "--claim-id", c.ClaimID, "--op-id", "op-1")
	if code != 0 || !env.OK {
		t.Fatalf("the intent: exit %d %+v", code, env.Error)
	}
	var attempt struct {
		AttemptID string `json:"attempt_id"`
		Attempt   string `json:"attempt"`
	}
	if err := json.Unmarshal(env.Data, &attempt); err != nil || attempt.AttemptID == "" || attempt.Attempt != store.AttemptIntent {
		t.Fatalf("the intent: %s (%v)", env.Data, err)
	}
	// The intent's retry with the same op id replays that attempt.
	code, env = machine(t, "epic", "delivery", session, "--state", "intent", "--claim-id", c.ClaimID, "--op-id", "op-1")
	if code != 0 || !env.OK {
		t.Fatalf("the intent's retry: exit %d %+v", code, env.Error)
	}
	var retry struct {
		AttemptID string `json:"attempt_id"`
		Replayed  bool   `json:"replayed"`
		Changed   bool   `json:"changed"`
	}
	if err := json.Unmarshal(env.Data, &retry); err != nil || !retry.Replayed || retry.Changed || retry.AttemptID != attempt.AttemptID {
		t.Fatalf("the intent's retry: %s (%v)", env.Data, err)
	}
	// A fence naming another attempt is refused, and the intent stands.
	if code, env := deliver("0000000000000000", "dispatched", "op-1"); code != 5 || env.code() != "conflict" || env.Error.Details["reason"] != "attempt_mismatch" {
		t.Fatalf("a fence naming another attempt: exit %d %+v", code, env.Error)
	}
	// The fence is the dispatch of that attempt, once.
	code, env = deliver(attempt.AttemptID, "dispatched", "op-1")
	if code != 0 || !env.OK {
		t.Fatalf("the fence: exit %d %+v", code, env.Error)
	}
	var dispatched struct {
		Attempt       string `json:"attempt"`
		AttemptID     string `json:"attempt_id"`
		RemoteOutcome string `json:"remote_outcome"`
	}
	if err := json.Unmarshal(env.Data, &dispatched); err != nil || dispatched.Attempt != store.AttemptDispatched || dispatched.AttemptID != attempt.AttemptID || dispatched.RemoteOutcome != store.RemotePending {
		t.Fatalf("the fence: %s (%v)", env.Data, err)
	}
	if code, env := deliver(attempt.AttemptID, "dispatched", "op-1"); code != 5 || env.code() != "conflict" || env.Error.Details["reason"] != "publication_unreconciled" {
		t.Fatalf("a second fence: exit %d %+v", code, env.Error)
	}
	// An unresolved dispatch admits no second claim until its outcome is in.
	if code, env := claim("op-claim-2"); code != 5 || env.code() != "conflict" || env.Error.Details["reason"] != "publication_unreconciled" {
		t.Fatalf("a claim over the dispatched attempt: exit %d %+v", code, env.Error)
	}
	// The remote rejects: that attempt is not_landed, and a receipt naming
	// another attempt settles nothing.
	if code, env := deliver("0000000000000000", "rejected", "op-1"); code != 5 || env.code() != "conflict" || env.Error.Details["reason"] != "attempt_mismatch" {
		t.Fatalf("a receipt naming another attempt: exit %d %+v", code, env.Error)
	}
	code, env = deliver(attempt.AttemptID, "rejected", "op-1")
	if code != 0 || !env.OK {
		t.Fatalf("the rejection: exit %d %+v", code, env.Error)
	}
	var rejected struct {
		Attempt string `json:"attempt"`
	}
	if err := json.Unmarshal(env.Data, &rejected); err != nil || rejected.Attempt != store.AttemptNotLanded {
		t.Fatalf("the rejection: %s (%v)", env.Data, err)
	}
	// The claim still stands: another intent is another attempt with its own
	// token, and the earlier attempt's receipt settles neither.
	code, env = machine(t, "epic", "delivery", session, "--state", "intent", "--claim-id", c.ClaimID, "--op-id", "op-2")
	if code != 0 || !env.OK {
		t.Fatalf("the second intent: exit %d %+v", code, env.Error)
	}
	var second struct {
		AttemptID string `json:"attempt_id"`
	}
	if err := json.Unmarshal(env.Data, &second); err != nil || second.AttemptID == "" || second.AttemptID == attempt.AttemptID {
		t.Fatalf("the second intent: %s (%v)", env.Data, err)
	}
	if code, env := deliver(second.AttemptID, "dispatched", "op-2"); code != 0 || !env.OK {
		t.Fatalf("the second fence: exit %d %+v", code, env.Error)
	}
	if code, env := deliver(attempt.AttemptID, "accepted", "op-1"); code != 5 || env.code() != "conflict" || env.Error.Details["reason"] != "attempt_mismatch" {
		t.Fatalf("a late receipt of the earlier attempt: exit %d %+v", code, env.Error)
	}
	// The second attempt's own acceptance lands the delivery.
	code, env = deliver(second.AttemptID, "accepted", "op-2")
	if code != 0 || !env.OK {
		t.Fatalf("the acceptance: exit %d %+v", code, env.Error)
	}
	var landed struct {
		State      string            `json:"state"`
		PubOutcome string            `json:"pub_outcome"`
		Landed     store.DeliveryKey `json:"landed"`
	}
	if err := json.Unmarshal(env.Data, &landed); err != nil || landed.State != store.DeliveryDone || landed.PubOutcome != store.PubOutcomeLanded ||
		landed.Landed != (store.DeliveryKey{Revision: 1, Seq: 1, Digest: digest}) {
		t.Fatalf("the acceptance: %s (%v)", env.Data, err)
	}
	// The landed identity is never claimed again.
	if code, env := claim("op-claim-3"); code != 5 || env.code() != "conflict" || env.Error.Details["reason"] != "delivery_landed" {
		t.Fatalf("a claim on the landed identity: exit %d %+v", code, env.Error)
	}
	st, ok, err := s.EpicStateOf(session)
	if err != nil || !ok || st.Delivery == nil || st.Delivery.Landed.Seq != 1 || st.Delivery.Landed.Digest != digest || st.Delivery.ClaimState != store.DeliveryDone {
		t.Fatalf("the stored record: %+v %v %v", st.Delivery, ok, err)
	}
}
