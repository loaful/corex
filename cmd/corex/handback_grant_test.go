package main

import (
	"strings"
	"testing"
	"time"

	"github.com/loaful/corex/internal/store"
)

// amendedEpicWorld is epicAttentionWorld whose Epic's grant has a verified
// r2 on top of its r1; it returns r2's grant_sha256.
func amendedEpicWorld(t *testing.T) (s store.Store, session, r2 string) {
	t.Helper()
	s, session, hub := epicAttentionWorld(t, "claude-01")
	now := time.Now().UTC()
	if _, err := s.PutGrant(store.Grant{SessionID: session, Asked: "run it", RelayedBy: "claude-09", RelayedAt: now}); err != nil {
		t.Fatal(err)
	}
	chain, _, err := s.GrantChain(session)
	if err != nil || len(chain.Links) != 1 {
		t.Fatalf("r1: %+v %v", chain, err)
	}
	r1 := chain.Head()
	words := "also cover logout"
	p := store.Amendment{AmID: "am-1", SessionID: session, HubDir: hub, ProposedBy: "claude-09", OpID: "am-op-1", Words: words,
		Releases: []store.Release{}, BaseRevision: 1, BaseGrantSHA256: r1.SHA256, ProposedAt: now}.Sealed()
	rec := store.Revision{Revision: 2, SessionID: session, Supersedes: store.Supersedes{Revision: 1, Path: r1.Path, SHA256: r1.SHA256},
		Proposal: p, Approval: store.Approval{ApprovedAt: now, ApprovedVia: "human", ApprovedWords: &words}}
	if err := s.PutRevision(rec, nil, ""); err != nil {
		t.Fatal(err)
	}
	if chain, _, err = s.GrantChain(session); err != nil || !chain.OK || chain.Head().Revision != 2 {
		t.Fatalf("r2: %+v %v", chain, err)
	}
	return s, session, chain.Head().SHA256
}

// At the CLI seam, once the grant's head is r2, epic handback takes a
// report that declares r2 with its digest, previewed and recorded, and
// refuses an undeclared one and one declared under r1 (stale_grant, exit 5)
// with the head's revision and digest in details and the command to run in
// error.next_action, recording nothing.
func TestEpicHandbackDeclaresTheGrantsHead(t *testing.T) {
	s, session, r2 := amendedEpicWorld(t)
	t.Setenv("CLAUDE_CODE_SESSION_ID", "cli-lead")
	chain, _, _ := s.GrantChain(session)
	r1 := chain.Links[0].SHA256

	for _, args := range [][]string{
		{"epic", "handback", "## Review queue\n- S1 merged\n"},
		{"epic", "handback", "## Review queue\n- S1 merged\n", "--grant-revision", "1", "--grant-sha256", r1},
		{"epic", "handback", "## Review queue\n- S1 merged\n", "--dry-run"},
	} {
		code, env := machine(t, args...)
		if code != 5 || env.code() != "conflict" || env.Error.Details["reason"] != "stale_grant" || env.Error.Details["head_revision"] != float64(2) ||
			env.Error.Details["head_grant_sha256"] != r2 || env.Error.NextAction == nil || !strings.Contains(*env.Error.NextAction, "--grant-revision 2 --grant-sha256 "+r2) {
			t.Errorf("%q: exit %d %+v", args[2:], code, env.Error)
		}
	}
	if _, has, err := s.HandBack(session); err != nil || has {
		t.Fatalf("a refused hand-back was stored: %v %v", has, err)
	}

	declared := []string{"epic", "handback", "## Review queue\n- S1 merged\n", "--grant-revision", "2", "--grant-sha256", r2, "--op-id", "hb-r2"}
	if code, env := machine(t, append(declared, "--dry-run")...); code != 0 {
		t.Fatalf("the r2 hand-back, previewed: exit %d %+v", code, env.Error)
	}
	if code, env := machine(t, declared...); code != 0 {
		t.Fatalf("the r2 hand-back: exit %d %+v", code, env.Error)
	}
	if h, has, err := s.HandBack(session); err != nil || !has || h.GrantRevision != 2 || h.GrantSHA256 != r2 {
		t.Fatalf("the stored hand-back: %+v %v %v", h, has, err)
	}
}
