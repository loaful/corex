package app

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/loaful/corex/internal/amq"
	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/fault"
	"github.com/loaful/corex/internal/store"
)

const amendContract = "---\ntitle: v1\n---\n\n```text\nGOAL: ship the cache\n\nOUTPUT: review\n\nBOUNDARIES:\n- Reserved: merging to main\n\nDONE WHEN:\n- `go test ./...`\n```\n"

// amendWorld is relayWorld (the Hub hub, its Epic session:e led by agy-05,
// personal agents claude-02 and claude-03) with session:e's grant
// notarized: the user's words and the contract at goal.
func amendWorld(t *testing.T) (e Env, hub, goal string) {
	t.Helper()
	e, hub = relayWorld(t)
	// The Hub is the default one, for the user's shell.
	getenv := e.Getenv
	e.Getenv = func(k string) string {
		if k == "ME_HUB" {
			return hub
		}
		if getenv == nil {
			return ""
		}
		return getenv(k)
	}
	goal = filepath.Join(t.TempDir(), "goal.md")
	if err := os.WriteFile(goal, []byte(amendContract), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := e.Store.PutGrant(store.Grant{Asked: "run the cache goal", RelayedBy: "claude-02", RelayedRole: core.GrantRolePersonal,
		RelayedAt: e.Now().UTC(), SessionID: "session:e", Contract: goal, ContractSHA256: store.ContractDigest([]byte(amendContract))}); err != nil {
		t.Fatal(err)
	}
	return e, hub, goal
}

// in is the environment of a command run in block's pane, with kv set.
func paneEnv(block string, kv ...string) func(string) string {
	m := map[string]string{"REX_BLOCK": block}
	for i := 0; i+1 < len(kv); i += 2 {
		m[kv[i]] = kv[i+1]
	}
	return func(k string) string { return m[k] }
}

// locEnv is the environment of a command run at loc, with kv set.
func locEnv(loc Location, kv ...string) func(string) string {
	if loc.Server != "" {
		kv = append([]string{"REX_SERVER", loc.Server}, kv...)
	}
	return paneEnv(loc.Block, kv...)
}

// amendOK is the control plane's one-phase amendment: the revision it
// commits, on the head it read when r names no base.
func amendOK(t *testing.T, e Env, getenv func(string) string, r AmendRequest) AmendResult {
	t.Helper()
	if r.Session == "" {
		r.Session = "session:e"
	}
	if r.BaseRevision == 0 {
		chain, err := e.grantChain(r.Session)
		if err != nil {
			t.Fatal(err)
		}
		r.BaseRevision = chain.Head().Revision
	}
	res, err := asCommand(e, getenv).Amend(context.Background(), getenv, r)
	if err != nil || res.Mode != AmendCommitted || res.Revision <= 1 || res.GrantPath == "" {
		t.Fatalf("amend %+v: %+v %v", r, res, err)
	}
	return res
}

// requester is a top-level agent of no role in a pane of its own: admitted
// to the Operator's commands, and no seat of any Hub. Its amendments are
// requests.
func requester(t *testing.T, e Env) func(string) string {
	t.Helper()
	put(t, e, seed{Handle: "codex-12", Kind: core.Codex, SessionID: "session:codex-12", AgentPID: agentProcess(t), AdoptedAt: time.Now()})
	return paneEnv("block:codex-12")
}

// askOK is a request: an Operator that is no seat of the Hub asks for the
// change, and it grants nothing.
func askOK(t *testing.T, e Env, getenv func(string) string, r AmendRequest) AmendResult {
	t.Helper()
	if r.Session == "" {
		r.Session = "session:e"
	}
	res, err := asCommand(e, getenv).Amend(context.Background(), getenv, r)
	if err != nil || res.Mode != AmendRequested || res.AmID == "" || res.ProposalSHA256 == "" {
		t.Fatalf("request %+v: %+v %v", r, res, err)
	}
	return res
}

func reasonOf(err error) string {
	f, ok := fault.As(err)
	if !ok {
		return ""
	}
	r, _ := f.Details["reason"].(string)
	return r
}

func grantOf(t *testing.T, e Env, session string) GrantRead {
	t.Helper()
	g, err := e.ReadGrantAsOperator(userEnv, session)
	if err != nil {
		t.Fatal(err)
	}
	return g
}

// amendInbox is the Hub's inbox rows of kind amendment, as "am-N state" or
// "rK approved" for the control plane's revisions.
func amendInbox(t *testing.T, e Env, hub string) []string {
	t.Helper()
	x, _ := e.Store.HubInbox(hub)
	var got []string
	for _, r := range x {
		if r.Kind != store.InboxAmendment {
			continue
		}
		id := r.AmendID
		if id == "" {
			id = "r" + fmt.Sprint(r.GrantRevision)
		}
		got = append(got, id+" "+r.AmendState)
	}
	return got
}

// The control plane's amendment is one phase: the user's shell reads the
// head (r1), amends on it, and the grant is r2 at once: the revision
// records who relayed the user's words, the words verbatim, the base it
// was made on, and no approval; the Hub's inbox keeps it as an external
// input to the Epic; the lead is told.
func TestAmendCommitsTheNextRevision(t *testing.T) {
	e, hub, _ := amendWorld(t)
	res := amendOK(t, e, userEnv, AmendRequest{Asked: "also cover logout", OpID: "op-1"})
	if res.BaseRevision != 1 || res.RelayedBy != core.UserHandle || res.Words != "also cover logout" || res.AmID != "" {
		t.Fatalf("receipt %+v", res)
	}
	if res.Notice == nil || !res.Notice.Sent || res.Notice.Lead != "agy-05" {
		t.Fatalf("the lead's notice: %+v", res.Notice)
	}
	hdr, err := amq.ReadHeader(e.Paths.Root(), "agy-05", amq.BoxUnread, res.Notice.MsgID)
	if err != nil || hdr.From != "agy-05" || !strings.HasPrefix(hdr.Subject, "grant r2 or later: also cover logout") {
		t.Fatalf("the lead's notice %+v %v", hdr, err)
	}
	g := grantOf(t, e, "session:e")
	if g.Revision != 2 || !g.ChainOK || g.Approval != nil || g.Proposal == nil || g.Words != "also cover logout" || g.Proposal.ProposedBy != core.UserHandle || g.Proposal.BaseRevision != 1 {
		t.Fatalf("grant %+v", g)
	}
	if g.Chain[1].ApprovedVia != store.ApprovedControlPlane {
		t.Errorf("r2's link %+v", g.Chain[1])
	}
	if got := amendInbox(t, e, hub); !slices.Equal(got, []string{"r2 approved"}) {
		t.Errorf("inbox amendment entries %v", got)
	}
	x, _ := e.Store.HubInbox(hub)
	for _, r := range x {
		if r.Kind == store.InboxAmendment && (r.AmendID != "" || r.GrantRevision != 2 || r.DedupeKey != "amendment:session:e:r2:approved") {
			t.Errorf("inbox entry %+v", r)
		}
	}
	md := readOnly(t, e.Paths.RevisionMarkdownPath("session:e", 2))
	if !strings.Contains(md, "- amendment: direct (") || !strings.Contains(md, "- relayed_by: user (user) at ") || !strings.Contains(md, "> also cover logout") {
		t.Errorf("r2.md:\n%s", md)
	}
	// The revision stands without its notice when the lead is gone, and the
	// notice says why.
	leave(t, e, "agy-05")
	res = amendOK(t, e, userEnv, AmendRequest{Asked: "pause after S1", OpID: "op-2"})
	if res.Revision != 3 || res.Notice == nil || res.Notice.Sent || res.Notice.Reason != "no_live_lead" {
		t.Fatalf("amend with no live lead: %+v", res)
	}
	if g := grantOf(t, e, "session:e"); g.Revision != 3 || g.GrantPath != e.Paths.RevisionMarkdownPath("session:e", 3) {
		t.Errorf("grant %+v", g)
	}
}

// A seat of the Hub amends directly too: a pane's personal agent linked to
// it. The revision names that agent as who relayed the user's words.
func TestAmendDirectByASeatOfTheHub(t *testing.T) {
	e, _, _ := amendWorld(t)
	personal := paneEnv("block:claude-02")
	res := amendOK(t, e, personal, AmendRequest{Asked: "merge it", OpID: "op-1"})
	if res.RelayedBy != "claude-02" || res.RelayedRole != core.GrantRolePersonal || res.Revision != 2 {
		t.Fatalf("receipt %+v", res)
	}
	if g := grantOf(t, e, "session:e"); g.Revision != 2 || g.Proposal.ProposedBy != "claude-02" || g.Approval != nil {
		t.Errorf("grant %+v", g)
	}
}

// Any other Operator only asks: an Epic's lead or member, or a harness no
// hook adopted. The request am-N is kept on the head it was made on, grants
// nothing, and two requests on one base asking for the same change
// coalesce into one card.
func TestAmendRequestGrantsNothingAndCoalesces(t *testing.T) {
	e, hub, _ := amendWorld(t)
	lead := requester(t, e)
	a := askOK(t, e, lead, AmendRequest{Asked: "also cover logout", OpID: "op-a"})
	if a.AmID != "am-1" || a.BaseRevision != 1 || a.Replayed {
		t.Fatalf("first request %+v", a)
	}
	if g := grantOf(t, e, "session:e"); g.Revision != 1 {
		t.Fatalf("a request moved the grant head to r%d", g.Revision)
	}
	// The same change again, with another op id and other spacing: one card.
	again := askOK(t, e, lead, AmendRequest{Asked: "  also   cover logout ", OpID: "op-b"})
	if again.AmID != a.AmID || !again.Replayed || again.ProposalSHA256 != a.ProposalSHA256 {
		t.Fatalf("the same request again: %+v", again)
	}
	b := askOK(t, e, lead, AmendRequest{Asked: "also cover login", OpID: "op-c"})
	if b.AmID != "am-2" || b.Replayed {
		t.Fatalf("another change on the same base: %+v", b)
	}
	if got := amendInbox(t, e, hub); !slices.Equal(got, []string{"am-1 proposed", "am-2 proposed"}) {
		t.Errorf("inbox amendment entries %v", got)
	}
	all, err := e.ListAmendments(userEnv, AmendListRequest{All: true})
	if err != nil || len(all) != 2 || all[0].State != store.AmendProposed || all[1].State != store.AmendProposed {
		t.Fatalf("list: %+v %v", all, err)
	}
	if g := grantOf(t, e, "session:e"); g.Revision != 1 {
		t.Errorf("requests moved the grant head to r%d", g.Revision)
	}
}

// A request replays its op id with the same input, and refuses it with
// other input. A closed Epic takes no request.
func TestAmendRequestReplaysItsOpID(t *testing.T) {
	e, hub, _ := amendWorld(t)
	lead := requester(t, e)
	r := AmendRequest{Session: "session:e", Asked: "merge it", Releases: []string{"Reserved: merging to main=repo x PR 3 base main head abc"}, OpID: "op-1"}
	first := askOK(t, e, lead, r)
	again, err := asCommand(e, lead).Amend(context.Background(), lead, r)
	if err != nil || !again.Replayed || again.AmID != first.AmID || again.ProposalSHA256 != first.ProposalSHA256 || again.Seq != first.Seq {
		t.Fatalf("replay: %+v %v", again, err)
	}
	other := r
	other.Asked = "do not merge it"
	if _, err := asCommand(e, lead).Amend(context.Background(), lead, other); !isCode(err, fault.Conflict) || reasonOf(err) != "op_id_reused" {
		t.Fatalf("op id with other input: %v", err)
	}
	if got := amendInbox(t, e, hub); !slices.Equal(got, []string{"am-1 proposed"}) {
		t.Errorf("inbox after a replay and a refusal: %v", got)
	}
	lc, _, _ := e.Store.EpicLifecycle("session:e")
	lc.Advance(store.EpicClosed, time.Now())
	if err := e.Store.PutEpicLifecycle(lc); err != nil {
		t.Fatal(err)
	}
	if _, err := asCommand(e, lead).Amend(context.Background(), lead, AmendRequest{Session: "session:e", Asked: "x", OpID: "op-2"}); reasonOf(err) != "epic_closed" {
		t.Errorf("a closed Epic: %v", err)
	}
}

// The control plane's amendment is made on the revision it read: a head
// that moved is stale_base, and a call naming no base at all is a usage
// error.
func TestAmendBaseRevisionIsTheCas(t *testing.T) {
	e, _, _ := amendWorld(t)
	if _, err := e.Amend(context.Background(), userEnv, AmendRequest{Session: "session:e", Asked: "x", OpID: "op-0"}); !errors.Is(err, ErrUsage) {
		t.Fatalf("an amendment naming no base: %v", err)
	}
	amendOK(t, e, userEnv, AmendRequest{Session: "session:e", Asked: "also cover logout", BaseRevision: 1, OpID: "op-1"})
	if _, err := e.Amend(context.Background(), userEnv, AmendRequest{Session: "session:e", Asked: "also cover login", BaseRevision: 1, OpID: "op-2"}); !isCode(err, fault.Conflict) || reasonOf(err) != "stale_base" {
		t.Fatalf("an amendment on a moved base: %v", err)
	} else if f, _ := fault.As(err); f.Details["head_revision"] != 2 {
		t.Errorf("the refusal names the head: %+v", f.Details)
	}
	res := amendOK(t, e, userEnv, AmendRequest{Asked: "also cover login", BaseRevision: 2, OpID: "op-3"})
	if res.Revision != 3 || res.BaseRevision != 2 {
		t.Fatalf("r3 on base 2: %+v", res)
	}
}

// A control-plane revision decides the requests pending on an older base:
// the one that asked for exactly this change is approved by it, and the
// rest are void (stale_base).
func TestAmendDirectDecidesPendingRequests(t *testing.T) {
	e, _, _ := amendWorld(t)
	lead := requester(t, e)
	a := askOK(t, e, lead, AmendRequest{Asked: "also cover logout", OpID: "op-a"})
	b := askOK(t, e, lead, AmendRequest{Asked: "also cover login", OpID: "op-b"})
	res := amendOK(t, e, userEnv, AmendRequest{Session: "session:e", Asked: "also cover logout", BaseRevision: 1, OpID: "op-1"})
	if !slices.Equal(res.Voided, []string{a.AmID, b.AmID}) {
		t.Fatalf("voided %v", res.Voided)
	}
	all, err := e.ListAmendments(userEnv, AmendListRequest{All: true})
	if err != nil || len(all) != 2 || all[0].State != store.AmendApproved || all[0].Revision != 2 || all[1].State != store.AmendVoid || all[1].Reason != "stale_base" {
		t.Fatalf("list --all: %+v %v", all, err)
	}
	if pending, _ := e.ListAmendments(userEnv, AmendListRequest{}); len(pending) != 0 {
		t.Errorf("pending after the revision: %+v", pending)
	}
	if g := grantOf(t, e, "session:e"); g.Revision != 2 || !g.ChainOK || g.Words != "also cover logout" {
		t.Fatalf("grant: %+v", g)
	}
}

// The same op id with the same input replays the revision it made; with
// other input it is op_id_reused. A replay sends no second notice.
func TestAmendReplaysItsOpID(t *testing.T) {
	e, hub, _ := amendWorld(t)
	r := AmendRequest{Session: "session:e", Asked: "merge it", BaseRevision: 1, Releases: []string{"Reserved: merging to main=repo x PR 3 base main head abc"}, OpID: "op-1"}
	first := amendOK(t, e, userEnv, r)
	again, err := e.Amend(context.Background(), userEnv, r)
	if err != nil || !again.Replayed || again.Revision != first.Revision || again.GrantSHA256 != first.GrantSHA256 {
		t.Fatalf("replay: %+v %v", again, err)
	}
	other := r
	other.Asked = "do not merge it"
	if _, err := e.Amend(context.Background(), userEnv, other); !isCode(err, fault.Conflict) || reasonOf(err) != "op_id_reused" {
		t.Fatalf("op id with other input: %v", err)
	}
	if got := amendInbox(t, e, hub); !slices.Equal(got, []string{"r2 approved"}) {
		t.Errorf("inbox after a replay and a refusal: %v", got)
	}
	// On the new head the same op id is still the revision it made, not a
	// revision of r2.
	r.BaseRevision = 2
	if again, err := e.Amend(context.Background(), userEnv, r); err != nil || !again.Replayed || again.Revision != 2 {
		t.Errorf("a replay on the new head: %+v %v", again, err)
	}
}

// --op-id is optional, as on the other mutating commands: an amendment
// without one is new each time, named by a fresh auto: op id the result
// returns, and retried with that op id it replays. A dry run without one
// names none and keeps nothing.
func TestAmendWithoutAnOpID(t *testing.T) {
	e, hub, _ := amendWorld(t)
	r := AmendRequest{Session: "session:e", Asked: "also cover logout", BaseRevision: 1}
	dry := r
	dry.DryRun = true
	if res, err := e.Amend(context.Background(), userEnv, dry); err != nil || res.OpID != "" || res.Revision != 2 || res.BaseRevision != 1 {
		t.Fatalf("a dry run without an op id: %+v %v", res, err)
	}
	if x, _ := e.Store.HubInbox(hub); len(x) != 0 {
		t.Fatalf("the dry run kept %+v", x)
	}
	a := amendOK(t, e, userEnv, r)
	r.BaseRevision = 2
	b := amendOK(t, e, userEnv, r)
	if !strings.HasPrefix(a.OpID, "auto:") || !strings.HasPrefix(b.OpID, "auto:") || a.OpID == b.OpID || a.Replayed || b.Replayed || a.Revision != 2 || b.Revision != 3 {
		t.Fatalf("two amendments without an op id: %+v %+v", a, b)
	}
	retry := AmendRequest{Session: "session:e", Asked: "also cover logout", BaseRevision: 1, OpID: a.OpID}
	again, err := e.Amend(context.Background(), userEnv, retry)
	if err != nil || !again.Replayed || again.Revision != 2 || again.GrantSHA256 != a.GrantSHA256 {
		t.Fatalf("a retry with the returned op id: %+v %v", again, err)
	}
}

// A run that notarized the revision and died before the rest leaves the
// inbox without the revision's entry and without the requests' outcomes:
// what became of them is derived from the chain at once (the revision after
// their base answers one and voids the other), and the replay records it.
func TestAmendFinishesARunThatDiedAfterTheRevision(t *testing.T) {
	e, hub, _ := amendWorld(t)
	lead := requester(t, e)
	a := askOK(t, e, lead, AmendRequest{Asked: "also cover logout", OpID: "op-a"})
	b := askOK(t, e, lead, AmendRequest{Asked: "also cover login", OpID: "op-b"})
	scope, err := e.amendScope(Operator{}, "")
	if err != nil {
		t.Fatal(err)
	}
	op, err := e.ResolveOperator(userEnv)
	if err != nil {
		t.Fatal(err)
	}
	r := AmendRequest{Session: "session:e", Asked: "also cover logout", BaseRevision: 1, OpID: "op-1"}
	unlock, err := e.Store.LockEpicLifecycle(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	// The commit alone, as a run that died before its decisions did.
	if _, err := e.commitAmend(context.Background(), e.wantAmendment(scope, op, r, []store.Release{}), r); err != nil {
		unlock()
		t.Fatal(err)
	}
	unlock()
	if v, err := e.ListAmendments(userEnv, AmendListRequest{}); err != nil || len(v) != 0 {
		t.Fatalf("pending before the replay: %+v %v", v, err)
	}
	all, err := e.ListAmendments(userEnv, AmendListRequest{All: true})
	if err != nil || len(all) != 2 || all[0].State != store.AmendApproved || all[0].Revision != 2 || all[1].State != store.AmendVoid || all[1].Reason != "stale_base" {
		t.Fatalf("decided by the chain before the replay: %+v %v", all, err)
	}
	if got := amendInbox(t, e, hub); !slices.Equal(got, []string{"am-1 proposed", "am-2 proposed"}) {
		t.Fatalf("inbox before the replay: %v", got)
	}
	res, err := e.Amend(context.Background(), userEnv, r)
	if err != nil || !res.Replayed || res.Revision != 2 || res.Notice == nil || !res.Notice.Sent {
		t.Fatalf("the replay: %+v %v", res, err)
	}
	if !slices.Equal(res.Voided, []string{a.AmID, b.AmID}) {
		t.Errorf("voided %v", res.Voided)
	}
	if got := amendInbox(t, e, hub); !slices.Equal(got, []string{"am-1 proposed", "am-2 proposed", "am-1 approved", "am-2 void", "r2 approved"}) {
		t.Errorf("inbox after the replay: %v", got)
	}
	if g := grantOf(t, e, "session:e"); g.Revision != 2 || !g.ChainOK {
		t.Errorf("grant %+v", g)
	}
}

// The --goal file is read when the amendment is made: editing it afterwards
// changes nothing notarized, run, or checked. A replacement is complete,
// names the contract it replaces, and declares OUTPUT.
func TestAmendGoalIsSnapshotAtAmend(t *testing.T) {
	e, _, _ := amendWorld(t)
	src := filepath.Join(t.TempDir(), "goal-v2.md")
	v2 := strings.NewReplacer("OUTPUT: review", "OUTPUT: commit base refs/heads/main", "title: v1", "title: v2\nsupersedes: [goal.md]").Replace(amendContract)
	if err := os.WriteFile(src, []byte(v2), 0o600); err != nil {
		t.Fatal(err)
	}
	n := 0
	for label, bad := range map[string]string{
		"no supersedes":            amendContract,
		"another contract":         strings.Replace(v2, "[goal.md]", "[other-goal.md]", 1),
		"a name that only ends so": strings.Replace(v2, "[goal.md]", "[oal.md]", 1),
		"no DONE WHEN":             v2[:strings.Index(v2, "DONE WHEN:")] + "```\n",
	} {
		n++
		if _, err := e.Amend(context.Background(), userEnv, AmendRequest{Session: "session:e", Goal: []byte(bad), Asked: "x", BaseRevision: 1, OpID: fmt.Sprintf("op-bad-%d", n)}); !errors.Is(err, ErrUsage) {
			t.Errorf("a replacement with %s: %v", label, err)
		}
	}
	res := amendOK(t, e, userEnv, AmendRequest{Goal: []byte(v2), GoalPath: src, Asked: "merge it yourself", BaseRevision: 1, OpID: "op-1"})
	if err := os.WriteFile(src, []byte(strings.Replace(v2, "go test", "true", 1)), 0o600); err != nil {
		t.Fatal(err)
	}
	snap := e.Paths.RevisionGoalPath("session:e", 2)
	if b, _ := os.ReadFile(snap); string(b) != v2 || res.Contract == nil || *res.Contract != snap {
		t.Fatalf("r2 runs %v holding %q", res.Contract, b)
	}
	g := grantOf(t, e, "session:e")
	if g.Contract == nil || *g.Contract != snap || !g.ContractSHA256OK || *g.ContractSHA256 != store.ContractDigest([]byte(v2)) {
		t.Errorf("grant %+v", g)
	}
	if show, err := e.ShowAmendment(userEnv, "", res.AmID); err == nil {
		t.Errorf("a direct revision is no am-N request: %+v", show)
	}
}

// A contract's deliverable is OUTPUT: <artifact|commit|branch|review> [base
// <full-ref>]. The SCOPE: and MODE: lines of older contracts are refused,
// and so is any other form, a base on artifact, and a base that is not a
// full ref.
func TestAmendContractSyntaxOutput(t *testing.T) {
	e, _, _ := amendWorld(t)
	for label, text := range map[string]string{
		"SCOPE":             strings.Replace(amendContract, "OUTPUT: review", "SCOPE: propose", 1),
		"MODE":              strings.Replace(amendContract, "OUTPUT: review", "OUTPUT: review\nMODE: attended", 1),
		"unknown form":      strings.Replace(amendContract, "OUTPUT: review", "OUTPUT: anything", 1),
		"artifact base":     strings.Replace(amendContract, "OUTPUT: review", "OUTPUT: artifact base refs/heads/main", 1),
		"short ref":         strings.Replace(amendContract, "OUTPUT: review", "OUTPUT: commit base main", 1),
		"an extra option":   strings.Replace(amendContract, "OUTPUT: review", "OUTPUT: review base refs/heads/main now", 1),
		"another keyword":   strings.Replace(amendContract, "OUTPUT: review", "OUTPUT: review from refs/heads/main", 1),
		"a form with space": strings.Replace(amendContract, "OUTPUT: review", "OUTPUT: review please", 1),
	} {
		_, err := e.Amend(context.Background(), userEnv, AmendRequest{Session: "session:e", Goal: []byte(text), Asked: "x", BaseRevision: 1, OpID: "op-" + strings.ReplaceAll(label, " ", "-")})
		if !errors.Is(err, ErrUsage) {
			t.Errorf("%s: %v", label, err)
		}
	}
	for _, out := range []string{"artifact", "commit base refs/heads/main", "branch base refs/heads/main", "review"} {
		text := strings.NewReplacer("OUTPUT: review", "OUTPUT: "+out, "title: v1", "title: v2\nsupersedes: [goal.md]").Replace(amendContract)
		res, err := e.Amend(context.Background(), userEnv, AmendRequest{Session: "session:e", Goal: []byte(text), Asked: "x", BaseRevision: 1, OpID: "op-ok-" + strings.Fields(out)[0], DryRun: true})
		if err != nil || res.Revision == 0 {
			t.Errorf("OUTPUT: %s: %+v %v", out, res, err)
		}
	}
}

// A revision with no --goal keeps the contract before it, checked against
// its digest: one edited since is refused (contract_drift). Each revision
// runs its own verified snapshot, so later edits to the opening contract
// leave the head intact.
func TestAmendWordsOnlyRevisionKeepsAVerifiedSnapshot(t *testing.T) {
	e, _, goal := amendWorld(t)
	if err := os.WriteFile(goal, []byte(amendContract+"\nDONE WHEN: true\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := e.Amend(context.Background(), userEnv, AmendRequest{Session: "session:e", Asked: "also cover logout", BaseRevision: 1, OpID: "op-1"}); !isCode(err, fault.Conflict) || reasonOf(err) != "contract_drift" {
		t.Fatalf("amend over a drifted contract: %v", err)
	}
	if err := os.WriteFile(goal, []byte(amendContract), 0o600); err != nil {
		t.Fatal(err)
	}
	res := amendOK(t, e, userEnv, AmendRequest{Asked: "also cover logout", BaseRevision: 1, OpID: "op-2"})
	if res.Contract == nil || *res.Contract != e.Paths.RevisionGoalPath("session:e", 2) || res.ContractSHA256 == nil || *res.ContractSHA256 != store.ContractDigest([]byte(amendContract)) {
		t.Fatalf("the words-only revision keeps r1's verified contract: %+v", res)
	}
	// A later edit to the opening contract leaves r2's snapshot, and the
	// head, intact.
	if err := os.WriteFile(goal, []byte(amendContract+"\nedited later\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if g := grantOf(t, e, "session:e"); g.Revision != 2 || !g.ChainOK || !g.ContractSHA256OK {
		t.Fatalf("grant after the opening contract moved: %+v", g)
	}
	// And a words-only revision on r2 keeps r2's snapshot, still verified.
	amendOK(t, e, userEnv, AmendRequest{Asked: "and the expiry", BaseRevision: 2, OpID: "op-3"})
	if b, _ := os.ReadFile(e.Paths.RevisionGoalPath("session:e", 3)); string(b) != amendContract {
		t.Errorf("r3's snapshot %q", b)
	}
}

// An Epic opened with no contract amends words only: the revision carries
// no contract, and the chain verifies.
func TestAmendWordsOnlyGrant(t *testing.T) {
	e, hub, _ := amendWorld(t)
	session := "session:plain"
	if _, err := e.Store.PutGrant(store.Grant{Asked: "run it", RelayedBy: "claude-02", RelayedRole: core.GrantRolePersonal, RelayedAt: e.Now().UTC(), SessionID: session}); err != nil {
		t.Fatal(err)
	}
	if err := e.Store.PutLink(core.Link{Hub: core.NewHubKey(fakeServer, hub), Epic: core.SessionKey{Server: fakeServer, SessionID: session}}); err != nil {
		t.Fatal(err)
	}
	res := amendOK(t, e, userEnv, AmendRequest{Session: session, Asked: "also cover logout", BaseRevision: 1, OpID: "op-1"})
	if res.Contract != nil || res.ContractSHA256 != nil || res.Revision != 2 {
		t.Fatalf("a words-only grant's r2: %+v", res)
	}
	if g := grantOf(t, e, session); g.Revision != 2 || !g.ChainOK || g.Contract != nil || g.Words != "also cover logout" {
		t.Errorf("grant %+v", g)
	}
}

// A revision file rewritten (chmod'ed and changed) breaks the chain:
// epic grant reports chain_ok false, and no amendment extends it.
func TestGrantChainReportsARewrittenRevision(t *testing.T) {
	e, _, _ := amendWorld(t)
	amendOK(t, e, userEnv, AmendRequest{Session: "session:e", Asked: "also cover logout", BaseRevision: 1, OpID: "op-1"})
	if g := grantOf(t, e, "session:e"); !g.ChainOK || len(g.Chain) != 2 {
		t.Fatalf("intact chain: %+v", g)
	}
	rewrite := func(path, old, new string) {
		t.Helper()
		b, err := os.ReadFile(path)
		if err != nil || !strings.Contains(string(b), old) {
			t.Fatalf("%s: %v", path, err)
		}
		if err := os.Chmod(path, 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(strings.Replace(string(b), old, new, 1)), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	r2 := e.Paths.RevisionPath("session:e", 2)
	rewrite(r2, "also cover logout", "and merge to main")
	g := grantOf(t, e, "session:e")
	if g.ChainOK || g.Chain[1].OK || g.Chain[1].Note == "" {
		t.Fatalf("a rewritten r2: %+v", g)
	}
	if _, err := e.Amend(context.Background(), userEnv, AmendRequest{Session: "session:e", Asked: "x", BaseRevision: 2, OpID: "op-2"}); reasonOf(err) != "chain_broken" {
		t.Errorf("amending on a broken chain: %v", err)
	}
	rewrite(r2, "and merge to main", "also cover logout")
	if g := grantOf(t, e, "session:e"); !g.ChainOK {
		t.Fatalf("restored r2: %+v", g.Chain)
	}
	// r1's two files disagree: the readable one rewritten alone, then the
	// record alone (which r2's supersedes digest catches too).
	md := e.Paths.GrantPath("session:e")
	rewrite(md, "run the cache goal", "run every goal")
	if g := grantOf(t, e, "session:e"); g.ChainOK || g.Chain[0].OK || !g.Chain[1].OK {
		t.Errorf("a rewritten grant.md: %+v", g.Chain)
	}
	rewrite(md, "run every goal", "run the cache goal")
	rewrite(e.Paths.GrantJSONPath("session:e"), "run the cache goal", "run every goal")
	if g := grantOf(t, e, "session:e"); g.ChainOK || g.Chain[0].OK || g.Chain[1].OK {
		t.Errorf("a rewritten grant.json: %+v", g.Chain)
	}
}

// A record whose contract and digest disagree reads as a broken link,
// never a crash.
func TestGrantChainReportsAMalformedRevision(t *testing.T) {
	e, _, _ := amendWorld(t)
	amendOK(t, e, userEnv, AmendRequest{Session: "session:e", Asked: "also cover logout", BaseRevision: 1, OpID: "op-1"})
	path := e.Paths.RevisionPath("session:e", 2)
	var m map[string]any
	b, _ := os.ReadFile(path)
	if err := json.Unmarshal(b, &m); err != nil || m["contract_sha256"] == nil {
		t.Fatalf("r2.json %s %v", b, err)
	}
	m["contract_sha256"] = nil
	b, _ = json.Marshal(m)
	if err := os.Chmod(path, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, b, 0o644); err != nil {
		t.Fatal(err)
	}
	g := grantOf(t, e, "session:e")
	if g.ChainOK || g.Chain[1].OK || !strings.Contains(g.Chain[1].Note, "digest") {
		t.Errorf("a malformed r2: %+v", g.Chain)
	}
	if err := os.Remove(e.Paths.RevisionMarkdownPath("session:e", 2)); err != nil {
		t.Fatal(err)
	}
	if g := grantOf(t, e, "session:e"); g.ChainOK || g.Chain[1].OK || !strings.Contains(g.Markdown, "contract_sha256: (none)") {
		t.Errorf("a malformed r2 with no r2.md: %+v", g)
	}
}

// The contract of a goal file is its first fenced text block, as the goal
// runner reads it: a later block (an example quoting the old contract)
// neither hides a change from the diff nor completes a contract.
func TestAmendReadsTheFirstContractBlock(t *testing.T) {
	e, _, _ := amendWorld(t)
	v2 := "---\ntitle: v2\nsupersedes: [goal.md]\n---\n\n```text\nGOAL: ship the cache\n\nOUTPUT: commit base refs/heads/main\n\nBOUNDARIES:\n- Reserved: merging to main\n\nDONE WHEN:\n- `go test ./internal/app`\n```\n\nThe old contract, for reference:\n\n" + amendContract[strings.Index(amendContract, "```text"):]
	p := askOK(t, e, requester(t, e), AmendRequest{Goal: []byte(v2), Asked: "merge it yourself", OpID: "op-1"})
	show, err := e.ShowAmendment(userEnv, "", p.AmID)
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range show.Sections {
		switch d.Section {
		case "OUTPUT":
			if !d.Changed || d.New != "commit base refs/heads/main" {
				t.Errorf("OUTPUT in the diff: %+v", d)
			}
		case "DONE WHEN":
			if !d.Changed || d.New != "- `go test ./internal/app`" {
				t.Errorf("DONE WHEN in the diff: %+v", d)
			}
		}
	}
	incomplete := "---\nsupersedes: [goal.md]\n---\n\n```text\nGOAL: ship the cache\n\nOUTPUT: commit base refs/heads/main\n```\n\nAn example:\n\n```text\nDONE WHEN:\n- `true`\n```\n"
	if _, err := e.Amend(context.Background(), userEnv, AmendRequest{Session: "session:e", Goal: []byte(incomplete), Asked: "x", BaseRevision: 1, OpID: "op-2"}); !errors.Is(err, ErrUsage) {
		t.Errorf("a contract whose DONE WHEN is only in an example: %v", err)
	}
}

// The diff names the sections a contract has, OUTPUT among them, and no
// other: a section changed is shown whole.
func TestAmendShowsAContextOnlyChange(t *testing.T) {
	e, _, _ := amendWorld(t)
	v2 := strings.NewReplacer("OUTPUT:", "CONTEXT:\n- Base: main at 2222222\n\nOUTPUT:", "title: v1", "title: v2\nsupersedes: [goal.md]").Replace(amendContract)
	p := askOK(t, e, requester(t, e), AmendRequest{Goal: []byte(v2), Asked: "start from the new main", OpID: "op-1"})
	show, err := e.ShowAmendment(userEnv, "", p.AmID)
	if err != nil {
		t.Fatal(err)
	}
	want := []SectionDiff{
		{Section: "GOAL", Old: "ship the cache", New: "ship the cache"},
		{Section: "CONTEXT", New: "- Base: main at 2222222", Changed: true},
		{Section: "OUTPUT", Old: "review", New: "review"},
		{Section: "BOUNDARIES", Old: "- Reserved: merging to main", New: "- Reserved: merging to main"},
		{Section: "DONE WHEN", Old: "- `go test ./...`", New: "- `go test ./...`"},
	}
	if !slices.Equal(show.Sections, want) {
		t.Errorf("sections\n got %+v\nwant %+v", show.Sections, want)
	}
	if shown := "### CONTEXT (changed)\n\nOld:\n\n(none)\n\nNew:\n\n```text\n- Base: main at 2222222\n```\n"; !strings.Contains(show.Markdown, shown) {
		t.Errorf("the markdown does not show the CONTEXT change:\n%s", show.Markdown)
	}
}

// Two Hubs linked to one Epic number their requests apart: each keeps its
// own am-1, lists only its own, and a control-plane revision through one
// Hub voids the other's pending request on the old base.
func TestAmendTwoHubsKeepTheirProposalsApart(t *testing.T) {
	e, hub, _ := amendWorld(t)
	hub2 := physical(t, t.TempDir())
	if err := e.Store.PutLink(core.Link{Hub: core.NewHubKey(fakeServer, hub2), Epic: core.SessionKey{Server: fakeServer, SessionID: "session:e"}}); err != nil {
		t.Fatal(err)
	}
	lead := requester(t, e)
	a := askOK(t, e, lead, AmendRequest{Hub: hub, Asked: "from hub one", OpID: "op-1"})
	b := askOK(t, e, lead, AmendRequest{Hub: hub2, Asked: "from hub two", OpID: "op-1"})
	if a.AmID != "am-1" || b.AmID != "am-1" || a.ProposalSHA256 == b.ProposalSHA256 {
		t.Fatalf("requests %+v %+v", a, b)
	}
	for h, words := range map[string]string{hub: "from hub one", hub2: "from hub two"} {
		l, err := e.ListAmendments(userEnv, AmendListRequest{Hub: h})
		if err != nil || len(l) != 1 || l[0].Words != words || l[0].HubDir != h {
			t.Errorf("list of %s: %+v %v", h, l, err)
		}
	}
	res := amendOK(t, e, userEnv, AmendRequest{Hub: hub2, Asked: "from hub two", BaseRevision: 1, OpID: "op-2"})
	if res.Revision != 2 || res.Words != "from hub two" || len(res.Voided) != 2 {
		t.Fatalf("amend through hub two: %+v", res)
	}
	l, _ := e.ListAmendments(userEnv, AmendListRequest{Hub: hub, All: true})
	if len(l) != 1 || l[0].State != store.AmendVoid || l[0].Reason != "stale_base" {
		t.Errorf("hub one's am-1: %+v", l)
	}
	if l2, _ := e.ListAmendments(userEnv, AmendListRequest{Hub: hub2, All: true}); len(l2) != 1 || l2[0].State != store.AmendApproved || l2[0].Revision != 2 {
		t.Errorf("hub two's am-1: %+v", l2)
	}
}

// A close fences the grant before it kills the Epic's session: a close
// that dies after that (here, its kill fails) leaves every amendment and
// request refused as epic_closed, and nothing notarized.
func TestAmendRefusedOnceACloseBegan(t *testing.T) {
	e, term, loc := closeWorld(t)
	e.Ancestors = func() ([]proc, error) { return []proc{{PID: fakePID + 9001}}, nil }
	hub := physical(t, t.TempDir())
	key := core.NewHubKey(fakeServer, hub)
	putHub(t, e, "session:me", key)
	if err := e.Store.PutLink(core.Link{Hub: key, Personal: core.SessionKey{Server: fakeServer, SessionID: "session:me"}, PreferredPersonal: "claude-01",
		Epic: core.SessionKey{Server: fakeServer, SessionID: "session:epic"}}); err != nil {
		t.Fatal(err)
	}
	if err := e.Store.PutEpicLifecycle(store.EpicLifecycle{SessionID: "session:epic", Server: fakeServer, Hub: key, State: store.EpicOpened}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.Store.PutGrant(store.Grant{Asked: "go", RelayedBy: "claude-01", RelayedAt: e.Now(), SessionID: "session:epic"}); err != nil {
		t.Fatal(err)
	}
	personal := paneEnv("block:me")
	term.killErr = errors.New("rex went away mid-kill")
	if _, err := closeEpic(e, loc, CloseRequest{Session: "session:epic", Asked: "关掉", Force: true}); err == nil {
		t.Fatal("the close finished despite its kill failing")
	}
	if lc, _, _ := e.Store.EpicLifecycle("session:epic"); lc.State == store.EpicClosed {
		t.Fatal("the close left its tombstone")
	}
	if _, err := asPane(e, "block:me").Amend(context.Background(), personal, AmendRequest{Session: "session:epic", Asked: "批准", BaseRevision: 1, OpID: "op-1"}); reasonOf(err) != "epic_closed" {
		t.Errorf("amend after the close began: %v", err)
	}
	if _, err := asPane(e, "block:me").Amend(context.Background(), personal, AmendRequest{Session: "session:epic", Asked: "x", OpID: "op-2"}); reasonOf(err) != "epic_closed" {
		t.Errorf("request after the close began: %v", err)
	}
	if c, _, _ := e.Store.GrantChain("session:epic"); len(c.Links) != 1 {
		t.Errorf("revisions after the close began: %d", len(c.Links))
	}
}

// Dropping needs no approver; a dropped request is never approved, and
// dropping it again changes nothing. The grant is untouched either way.
func TestAmendDrop(t *testing.T) {
	e, _, _ := amendWorld(t)
	p := askOK(t, e, requester(t, e), AmendRequest{Asked: "merge it", OpID: "op-1"})
	if res, err := e.DropAmendment(context.Background(), userEnv, "", p.AmID, false); err != nil || !res.Changed || res.State != store.AmendDropped {
		t.Fatalf("drop: %+v %v", res, err)
	}
	if res, err := e.DropAmendment(context.Background(), userEnv, "", p.AmID, false); err != nil || res.Changed {
		t.Errorf("drop again: %+v %v", res, err)
	}
	if _, err := asPane(e, "block:agy-05").DropAmendment(context.Background(), requester(t, e), "", p.AmID, false); operatorReason(err) != GuardOperatorOnly {
		t.Errorf("the lead drops: %v", err)
	}
	// A request dropped on r1 is asked again: the dropped one does not
	// coalesce it away.
	q := askOK(t, e, requester(t, e), AmendRequest{Asked: "merge it", OpID: "op-2"})
	if q.AmID != "am-2" || q.Replayed {
		t.Errorf("a request after the drop: %+v", q)
	}
	if g := grantOf(t, e, "session:e"); g.Revision != 1 {
		t.Errorf("drops moved the grant head to r%d", g.Revision)
	}
}

// Amend and close race under one lock: either the revision commits before
// the Epic closes, or the amendment finds it closed (epic_closed) and
// notarizes nothing.
func TestAmendRacesClose(t *testing.T) {
	for i := 0; i < 6; i++ {
		e, _, loc := closeWorld(t)
		e.Ancestors = func() ([]proc, error) { return []proc{{PID: fakePID + 9001}}, nil }
		hub := physical(t, t.TempDir())
		key := core.NewHubKey(fakeServer, hub)
		putHub(t, e, "session:me", key)
		if err := e.Store.PutLink(core.Link{Hub: key, Personal: core.SessionKey{Server: fakeServer, SessionID: "session:me"}, PreferredPersonal: "claude-01",
			Epic: core.SessionKey{Server: fakeServer, SessionID: "session:epic"}}); err != nil {
			t.Fatal(err)
		}
		if err := e.Store.PutEpicLifecycle(store.EpicLifecycle{SessionID: "session:epic", Server: fakeServer, Hub: key, State: store.EpicOpened}); err != nil {
			t.Fatal(err)
		}
		if _, err := e.Store.PutGrant(store.Grant{Asked: "go", RelayedBy: "claude-01", RelayedAt: e.Now(), SessionID: "session:epic"}); err != nil {
			t.Fatal(err)
		}
		personal := paneEnv("block:me")
		var aerr, cerr error
		amendIt := func() {
			_, aerr = asPane(e, "block:me").Amend(context.Background(), personal, AmendRequest{Session: "session:epic", Asked: "merge it", BaseRevision: 1, OpID: "op-1"})
		}
		closeIt := func() {
			_, cerr = closeEpic(e, loc, CloseRequest{Session: "session:epic", Asked: "关掉", Force: true})
		}
		switch i % 3 {
		case 0: // the amendment first
			amendIt()
			closeIt()
		case 1: // the close first
			closeIt()
			amendIt()
		default: // both at once
			var wg sync.WaitGroup
			wg.Add(2)
			go func() { defer wg.Done(); amendIt() }()
			go func() { defer wg.Done(); closeIt() }()
			wg.Wait()
		}
		if cerr != nil {
			t.Fatalf("close: %v", cerr)
		}
		c, _, _ := e.Store.GrantChain("session:epic")
		switch {
		case i%3 == 0 && aerr != nil, i%3 == 1 && reasonOf(aerr) != "epic_closed":
			t.Fatalf("order %d: amend %v", i%3, aerr)
		case aerr == nil && len(c.Links) == 2:
		case reasonOf(aerr) == "epic_closed" && len(c.Links) == 1:
		default:
			t.Fatalf("amend %v with %d revisions", aerr, len(c.Links))
		}
	}
}

// What waits on the user for an amendment request says what it asks, whole:
// its words, each release with its target, and whether the contract changes.
func TestAWaitSaysWhatAnAmendmentAsks(t *testing.T) {
	e, hub, _ := amendWorld(t)
	lead := requester(t, e)
	askOK(t, e, lead, AmendRequest{Session: "session:e", Asked: "merge it", Releases: []string{"Reserved: merging to main=repo x PR 3 base main head abc"}, OpID: "op-1"})
	epics := []CockpitEpic{{SessionID: "session:e"}}
	if err := e.WaitsOf(physical(t, hub), false, epics); err != nil {
		t.Fatal(err)
	}
	w := epics[0].Waits
	if len(w) != 1 || w[0].Kind != "amendment" || w[0].Words != "merge it" || w[0].Contract ||
		!slices.Equal(w[0].Releases, []store.Release{{Item: "Reserved: merging to main", Target: "repo x PR 3 base main head abc"}}) {
		t.Errorf("what waits: %+v", w)
	}
}

func mustHub(t *testing.T, e Env) string {
	t.Helper()
	scope, err := e.amendScope(Operator{}, "")
	if err != nil {
		t.Fatal(err)
	}
	return scope.hubDir
}

// What became of a request is derived from the revision immediately after
// the base it was pinned on, whichever path settles it: the sweep that runs
// after a crash finds the same answer the committing run would have
// recorded, and a later revision never answers a request pinned to an
// earlier base.
func TestTheRevisionAfterTheBaseDecidesARequest(t *testing.T) {
	e, hub, _ := amendWorld(t)
	ctx := context.Background()
	lead := requester(t, e)
	a := askOK(t, e, lead, AmendRequest{Asked: "also cover logout", OpID: "op-a"})
	b := askOK(t, e, lead, AmendRequest{Asked: "also cover login", OpID: "op-b"})
	if b.AmID == a.AmID {
		t.Fatalf("two different requests coalesced: %+v %+v", a, b)
	}
	scope, err := e.amendScope(Operator{}, "")
	if err != nil {
		t.Fatal(err)
	}
	op, err := e.ResolveOperator(userEnv)
	if err != nil {
		t.Fatal(err)
	}
	r := AmendRequest{Session: "session:e", Asked: "also cover logout", BaseRevision: 1, OpID: "op-1"}
	unlock, err := e.Store.LockEpicLifecycle(ctx)
	if err != nil {
		t.Fatal(err)
	}
	// The commit alone: a run that died before it settled anything.
	if _, err := e.commitAmend(ctx, e.wantAmendment(scope, op, r, []store.Release{}), r); err != nil {
		unlock()
		t.Fatal(err)
	}
	unlock()
	// The sweep (reconcileAmendments, as epicrun's calls it) persists the
	// outcomes the chain derives: r2 answers am-1's change and leaves am-2
	// void.
	if err := e.reconcileAmendments(ctx, "session:e", e.Now()); err != nil {
		t.Fatal(err)
	}
	all, err := e.ListAmendments(userEnv, AmendListRequest{All: true})
	if err != nil || len(all) != 2 || all[0].State != store.AmendApproved || all[0].Revision != 2 || all[1].State != store.AmendVoid || all[1].Reason != "stale_base" {
		t.Fatalf("after the sweep: %+v %v", all, err)
	}
	if o, ok, err := e.Store.AmendOutcome("session:e", hub, a.AmID); err != nil || !ok || o.State != store.AmendApproved || o.Revision != 2 {
		t.Fatalf("am-1's outcome after the sweep: %+v %v %v", o, ok, err)
	}
	// The replay keeps them so.
	if res, err := e.Amend(ctx, userEnv, r); err != nil || !res.Replayed || res.Revision != 2 {
		t.Fatalf("the replay: %+v %v", res, err)
	}
	// r3 asks for what am-2 asked, on r2: am-2 was pinned to r1, and the
	// revision after r1 is r2, so r3 answers nothing of its own.
	amendOK(t, e, userEnv, AmendRequest{Asked: "also cover login", BaseRevision: 2, OpID: "op-r3"})
	all, err = e.ListAmendments(userEnv, AmendListRequest{All: true})
	if err != nil || len(all) != 2 || all[0].State != store.AmendApproved || all[0].Revision != 2 || all[1].State != store.AmendVoid || all[1].Reason != "stale_base" {
		t.Fatalf("after r3: %+v %v", all, err)
	}
	if g := grantOf(t, e, "session:e"); g.Revision != 3 || !g.ChainOK {
		t.Errorf("grant %+v", g)
	}
}

// A request that coalesced into another's am-N answers its own op id: the
// same call replays that request, other input under the op id is a
// conflict, and the base moving past it does not make the op id new.
func TestACoalescedRequestKeepsItsOwnOpID(t *testing.T) {
	e, hub, _ := amendWorld(t)
	ctx := context.Background()
	lead := requester(t, e)
	a := askOK(t, e, lead, AmendRequest{Asked: "also cover logout", OpID: "op-a"})
	b := askOK(t, e, lead, AmendRequest{Asked: "  also   cover logout ", OpID: "op-b"})
	if b.AmID != a.AmID || !b.Replayed {
		t.Fatalf("the coalesced request: %+v (am-1 %s)", b, a.AmID)
	}
	if _, err := asCommand(e, lead).Amend(ctx, lead, AmendRequest{Session: "session:e", Asked: "something else", OpID: "op-b"}); !isCode(err, fault.Conflict) || reasonOf(err) != "op_id_reused" {
		t.Fatalf("op-b with other input: %v", err)
	}
	// The base moves past am-1: the same call still replays am-1, and asks
	// for nothing new.
	amendOK(t, e, userEnv, AmendRequest{Asked: "merge it yourself", BaseRevision: 1, OpID: "op-r2"})
	again := askOK(t, e, lead, AmendRequest{Asked: "  also   cover logout ", OpID: "op-b"})
	if again.AmID != a.AmID || !again.Replayed {
		t.Fatalf("the coalesced op id after the base moved: %+v", again)
	}
	all, err := e.ListAmendments(userEnv, AmendListRequest{All: true})
	if err != nil || len(all) != 1 || all[0].AmID != a.AmID || all[0].State != store.AmendVoid {
		t.Fatalf("the requests of %s: %+v %v", hub, all, err)
	}
}

// A replay of a revision names the base it was made on, not the head it
// found: the receipt is of that revision.
func TestAmendReplayNamesTheBaseItWasMadeOn(t *testing.T) {
	e, _, _ := amendWorld(t)
	first := amendOK(t, e, userEnv, AmendRequest{Session: "session:e", Asked: "also cover logout", BaseRevision: 1, OpID: "op-1"})
	again, err := asCommand(e, userEnv).Amend(context.Background(), userEnv, AmendRequest{Session: "session:e", Asked: "also cover logout", BaseRevision: 1, OpID: "op-1"})
	if err != nil || !again.Replayed || again.Revision != 2 {
		t.Fatalf("the replay: %+v %v", again, err)
	}
	if again.BaseRevision != 1 || again.BaseGrantSHA256 != first.BaseGrantSHA256 {
		t.Errorf("the replay's base r%d %s, want r1 %s", again.BaseRevision, again.BaseGrantSHA256, first.BaseGrantSHA256)
	}
}

// The lead is told once per revision, and only while that revision is the
// head: a replay of the head mails nothing new, and a replay of a revision
// the grant moved past tells nobody.
func TestARevisionTheGrantMovedPastTellsNoLead(t *testing.T) {
	e, _, _ := amendWorld(t)
	ctx := context.Background()
	first := amendOK(t, e, userEnv, AmendRequest{Session: "session:e", Asked: "also cover logout", BaseRevision: 1, OpID: "op-1"})
	if first.Notice == nil || !first.Notice.Sent {
		t.Fatalf("r2's notice: %+v", first.Notice)
	}
	unread, _ := amq.Unread(e.Paths.Root(), string(first.Notice.Lead))
	again, err := asCommand(e, userEnv).Amend(ctx, userEnv, AmendRequest{Session: "session:e", Asked: "also cover logout", BaseRevision: 1, OpID: "op-1"})
	if err != nil || again.Notice == nil || !again.Notice.Sent || again.Notice.MsgID != first.Notice.MsgID {
		t.Fatalf("the replay's notice: %+v %v", again.Notice, err)
	}
	if now, _ := amq.Unread(e.Paths.Root(), string(first.Notice.Lead)); len(now) != len(unread) {
		t.Errorf("the replay mailed the lead again: %v, then %v", unread, now)
	}
	amendOK(t, e, userEnv, AmendRequest{Asked: "and the audit log", BaseRevision: 2, OpID: "op-2"})
	old, err := asCommand(e, userEnv).Amend(ctx, userEnv, AmendRequest{Session: "session:e", Asked: "also cover logout", BaseRevision: 1, OpID: "op-1"})
	if err != nil || !old.Replayed || old.Revision != 2 {
		t.Fatalf("the superseded replay: %+v %v", old, err)
	}
	if old.Notice == nil || old.Notice.Sent || old.Notice.Reason != "superseded" {
		t.Errorf("the superseded revision's notice: %+v", old.Notice)
	}
	if now, _ := amq.Unread(e.Paths.Root(), string(first.Notice.Lead)); len(now) != len(unread)+1 {
		t.Errorf("the superseded replay mailed the lead: %v, then %v", unread, now)
	}
}

// A run that recorded a request's outcome and died before its Hub inbox row
// gets that row on the replay: the outcome is kept, the row is not.
func TestARequestWhoseOutcomeIsKeptGetsItsInboxRow(t *testing.T) {
	e, hub, _ := amendWorld(t)
	ctx := context.Background()
	lead := requester(t, e)
	a := askOK(t, e, lead, AmendRequest{Asked: "also cover logout", OpID: "op-a"})
	scope, err := e.amendScope(Operator{}, "")
	if err != nil {
		t.Fatal(err)
	}
	op, err := e.ResolveOperator(userEnv)
	if err != nil {
		t.Fatal(err)
	}
	r := AmendRequest{Session: "session:e", Asked: "also cover logout", BaseRevision: 1, OpID: "op-1"}
	unlock, err := e.Store.LockEpicLifecycle(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.commitAmend(ctx, e.wantAmendment(scope, op, r, []store.Release{}), r); err != nil {
		unlock()
		t.Fatal(err)
	}
	unlock()
	if _, err := e.Store.PutAmendOutcome("session:e", hub, a.AmID, store.AmendOutcome{State: store.AmendApproved, At: e.Now(), Revision: 2}); err != nil {
		t.Fatal(err)
	}
	if got := amendInbox(t, e, hub); slices.Contains(got, "am-1 approved") {
		t.Fatalf("the inbox before the replay: %v", got)
	}
	if _, err := asCommand(e, userEnv).Amend(ctx, userEnv, r); err != nil {
		t.Fatal(err)
	}
	if got := amendInbox(t, e, hub); !slices.Contains(got, "am-1 approved") {
		t.Errorf("the inbox after the replay: %v", got)
	}
	if o, ok, err := e.Store.AmendOutcome("session:e", hub, a.AmID); err != nil || !ok || o.State != store.AmendApproved || o.Revision != 2 {
		t.Errorf("am-1's outcome: %+v %v %v", o, ok, err)
	}
}

// A revision that stands while what follows it failed answers with the
// revision, its base, and the op id that finishes it, so a caller that got
// no result still knows how to replay; the replay then finishes it.
func TestAPostCommitFailureNamesTheOpIDThatFinishesIt(t *testing.T) {
	e, hub, _ := amendWorld(t)
	ctx := context.Background()
	path := e.Store.P.HubInboxPath(hub)
	good, rerr := os.ReadFile(path)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("{corrupt\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := asCommand(e, userEnv).Amend(ctx, userEnv, AmendRequest{Session: "session:e", Asked: "also cover logout", BaseRevision: 1, OpID: "op-1"})
	if rerr != nil {
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
	} else if err := os.WriteFile(path, good, 0o600); err != nil {
		t.Fatal(err)
	}
	f, ok := fault.As(err)
	if !ok || f.Code != fault.FailedPrecondition || fmt.Sprint(f.Details["revision"]) != "2" || f.Details["op_id"] != "op-1" {
		t.Fatalf("the post-commit failure: %+v (%v)", f, err)
	}
	if !strings.Contains(f.Hint, "--op-id op-1") {
		t.Errorf("its hint: %q", f.Hint)
	}
	if g := grantOf(t, e, "session:e"); g.Revision != 2 {
		t.Fatalf("r2 stands: %+v", g)
	}
	res, err := asCommand(e, userEnv).Amend(ctx, userEnv, AmendRequest{Session: "session:e", Asked: "also cover logout", BaseRevision: 1, OpID: "op-1"})
	if err != nil || !res.Replayed || res.Revision != 2 || res.Notice == nil || !res.Notice.Sent {
		t.Fatalf("the replay: %+v %v", res, err)
	}
	if got := amendInbox(t, e, hub); !slices.Equal(got, []string{"r2 approved"}) {
		t.Errorf("the inbox after the replay: %v", got)
	}
}

// A call without --op-id that notarized r2 and failed after it gets its
// generated op id back in the error, and that id replays it.
func TestAGeneratedOpIDInAPostCommitFailureReplaysIt(t *testing.T) {
	e, hub, _ := amendWorld(t)
	ctx := context.Background()
	path := e.Store.P.HubInboxPath(hub)
	good, rerr := os.ReadFile(path)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("{corrupt\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := asCommand(e, userEnv).Amend(ctx, userEnv, AmendRequest{Session: "session:e", Asked: "also cover logout", BaseRevision: 1})
	if rerr != nil {
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
	} else if err := os.WriteFile(path, good, 0o600); err != nil {
		t.Fatal(err)
	}
	f, ok := fault.As(err)
	if !ok {
		t.Fatalf("the post-commit failure: %v", err)
	}
	op, _ := f.Details["op_id"].(string)
	if op == "" || !strings.HasPrefix(op, "auto:") {
		t.Fatalf("the failure names no generated op id: %+v", f)
	}
	res, err := asCommand(e, userEnv).Amend(ctx, userEnv, AmendRequest{Session: "session:e", Asked: "also cover logout", BaseRevision: 1, OpID: op})
	if err != nil || !res.Replayed || res.Revision != 2 || res.Notice == nil || !res.Notice.Sent {
		t.Fatalf("the replay with the generated op id: %+v %v", res, err)
	}
	if got := amendInbox(t, e, hub); !slices.Equal(got, []string{"r2 approved"}) {
		t.Errorf("the inbox after the replay: %v", got)
	}
}

// A request that was dropped before a revision happened to carry the same
// change stays dropped: a recorded outcome stands, and the projection says
// the same thing ListAmendments says.
func TestADroppedRequestStaysDroppedAfterAMatchingRevision(t *testing.T) {
	e, hub, _ := amendWorld(t)
	ctx := context.Background()
	lead := requester(t, e)
	a := askOK(t, e, lead, AmendRequest{Asked: "also cover logout", OpID: "op-a"})
	if res, err := e.DropAmendment(ctx, userEnv, "", a.AmID, false); err != nil || !res.Changed {
		t.Fatalf("drop: %+v %v", res, err)
	}
	amendOK(t, e, userEnv, AmendRequest{Asked: "also cover logout", BaseRevision: 1, OpID: "op-r2"})
	if err := e.reconcileAmendments(ctx, "session:e", e.Now()); err != nil {
		t.Fatal(err)
	}
	all, err := e.ListAmendments(userEnv, AmendListRequest{All: true})
	if err != nil || len(all) != 1 || all[0].State != store.AmendDropped {
		t.Fatalf("after a matching revision: %+v %v", all, err)
	}
	st, _, err := e.Store.EpicStateOf("session:e")
	if err != nil {
		t.Fatal(err)
	}
	if got := interventionStatus(st, hub, a.AmID); got != store.InterventionResolved || interventionReason(st, hub, a.AmID) != resolveDropped {
		t.Errorf("the intervention of a dropped request: %s (%s)", got, interventionReason(st, hub, a.AmID))
	}
	if got := amendInbox(t, e, hub); !slices.Equal(got, []string{"am-1 proposed", "am-1 dropped", "r2 approved"}) {
		t.Errorf("the inbox: %v", got)
	}
}

// The sweep is recovery: for a revision whose settlement died it records
// the outcome, the Hub inbox row, and the projection, so all three agree
// before the command is replayed.
func TestTheSweepRecordsWhatTheCrashLeft(t *testing.T) {
	e, hub, _ := amendWorld(t)
	ctx := context.Background()
	lead := requester(t, e)
	a := askOK(t, e, lead, AmendRequest{Asked: "also cover logout", OpID: "op-a"})
	scope, err := e.amendScope(Operator{}, "")
	if err != nil {
		t.Fatal(err)
	}
	op, err := e.ResolveOperator(userEnv)
	if err != nil {
		t.Fatal(err)
	}
	r := AmendRequest{Session: "session:e", Asked: "also cover logout", BaseRevision: 1, OpID: "op-1"}
	unlock, err := e.Store.LockEpicLifecycle(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.commitAmend(ctx, e.wantAmendment(scope, op, r, []store.Release{}), r); err != nil {
		unlock()
		t.Fatal(err)
	}
	unlock()
	if err := e.reconcileAmendments(ctx, "session:e", e.Now()); err != nil {
		t.Fatal(err)
	}
	if o, ok, err := e.Store.AmendOutcome("session:e", hub, a.AmID); err != nil || !ok || o.State != store.AmendApproved || o.Revision != 2 {
		t.Fatalf("am-1's outcome: %+v %v %v", o, ok, err)
	}
	if got := amendInbox(t, e, hub); !slices.Contains(got, "am-1 approved") {
		t.Errorf("the inbox after the sweep: %v", got)
	}
	st, _, err := e.Store.EpicStateOf("session:e")
	if err != nil {
		t.Fatal(err)
	}
	if got := interventionStatus(st, hub, a.AmID); got != store.InterventionResolved || interventionReason(st, hub, a.AmID) != resolveApproved {
		t.Errorf("the intervention after the sweep: %s (%s)", got, interventionReason(st, hub, a.AmID))
	}
}

// A revision that does not verify decides nothing: while the chain is
// broken at the revision after a request's base, the request is still
// pending, and no outcome is recorded for it.
func TestAnUnverifiedRevisionDecidesNoRequest(t *testing.T) {
	e, hub, _ := amendWorld(t)
	ctx := context.Background()
	lead := requester(t, e)
	a := askOK(t, e, lead, AmendRequest{Asked: "also cover logout", OpID: "op-a"})
	scope, err := e.amendScope(Operator{}, "")
	if err != nil {
		t.Fatal(err)
	}
	op, err := e.ResolveOperator(userEnv)
	if err != nil {
		t.Fatal(err)
	}
	r := AmendRequest{Session: "session:e", Asked: "also cover logout", BaseRevision: 1, OpID: "op-1"}
	unlock, err := e.Store.LockEpicLifecycle(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.commitAmend(ctx, e.wantAmendment(scope, op, r, []store.Release{}), r); err != nil {
		unlock()
		t.Fatal(err)
	}
	unlock()
	md := e.Paths.RevisionMarkdownPath("session:e", 2)
	if err := os.Chmod(md, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(md, []byte("edited\n"), 0o444); err != nil {
		t.Fatal(err)
	}
	if c, _, err := e.Store.GrantChain("session:e"); err != nil || c.OK {
		t.Fatalf("the chain still verifies: %+v %v", c.OK, err)
	}
	if err := e.reconcileAmendments(ctx, "session:e", e.Now()); err != nil {
		t.Fatal(err)
	}
	if o, ok, err := e.Store.AmendOutcome("session:e", hub, a.AmID); err != nil || ok {
		t.Errorf("an outcome over an unverified revision: %+v %v %v", o, ok, err)
	}
	if all, err := e.ListAmendments(userEnv, AmendListRequest{}); err != nil || len(all) != 1 || all[0].State != store.AmendProposed {
		t.Errorf("after the sweep: %+v %v", all, err)
	}
	if got := amendInbox(t, e, hub); !slices.Equal(got, []string{"am-1 proposed"}) {
		t.Errorf("the inbox: %v", got)
	}
}

// A notice names the head the lead reads, not the revision that triggered
// it: its body says r2 or later and sends the lead to read the current head,
// never to pin r2.
func TestANoticePointsAtTheHeadTheLeadReads(t *testing.T) {
	e, _, _ := amendWorld(t)
	res := amendOK(t, e, userEnv, AmendRequest{Asked: "also cover logout", BaseRevision: 1, OpID: "op-1"})
	if res.Notice == nil || !res.Notice.Sent {
		t.Fatalf("the notice: %+v", res.Notice)
	}
	hdr, err := amq.ReadHeader(e.Paths.Root(), "agy-05", amq.BoxUnread, res.Notice.MsgID)
	if err != nil {
		t.Fatal(err)
	}
	_, raw, err := amq.ReadMessageBody(e.Paths.Root(), "agy-05", amq.BoxUnread, res.Notice.MsgID)
	if err != nil {
		t.Fatal(err)
	}
	body := string(raw)
	if !strings.Contains(body, "r2 or later") || !strings.Contains(body, "read the current head") || strings.Contains(body, "--grant-revision 2") {
		t.Errorf("the notice's body:\n%s", body)
	}
	if !strings.HasPrefix(hdr.Subject, "grant r2 or later: ") {
		t.Errorf("the notice's subject: %q", hdr.Subject)
	}
}

// A run that died after amq took the notice and before its id was recorded
// leaves the record with its token: the next replay finds the message under
// that token and mails nothing again.
func TestANoticeIsDeliveredOnceUnderItsToken(t *testing.T) {
	e, _, _ := amendWorld(t)
	ctx := context.Background()
	first := amendOK(t, e, userEnv, AmendRequest{Asked: "also cover logout", BaseRevision: 1, OpID: "op-1"})
	if first.Notice == nil || !first.Notice.Sent {
		t.Fatalf("the notice: %+v", first.Notice)
	}
	rec, ok, err := e.Store.GrantNotice("session:e", 2)
	if err != nil || !ok || rec.MsgID != first.Notice.MsgID || rec.Token == "" {
		t.Fatalf("the notice's record: %+v %v %v", rec, ok, err)
	}
	before, _ := amq.IDs(e.Paths.Root(), "agy-05", amq.BoxSent)
	// The id was never recorded: the record keeps its token alone.
	rec.MsgID = ""
	if err := e.Store.PutGrantNotice("session:e", rec); err != nil {
		t.Fatal(err)
	}
	again, err := asCommand(e, userEnv).Amend(ctx, userEnv, AmendRequest{Session: "session:e", Asked: "also cover logout", BaseRevision: 1, OpID: "op-1"})
	if err != nil || !again.Replayed || again.Notice == nil || !again.Notice.Sent || again.Notice.MsgID != first.Notice.MsgID {
		t.Fatalf("the replay: %+v %v", again.Notice, err)
	}
	after, _ := amq.IDs(e.Paths.Root(), "agy-05", amq.BoxSent)
	if len(after) != len(before) {
		t.Errorf("the replay mailed the lead again: %v, then %v", before, after)
	}
}

// interventionStatus and interventionReason are the projection of one
// request's intervention in session e's EpicState, "" when there is none.
func interventionStatus(st store.EpicState, hub, am string) string {
	if i := st.Intervention(amendmentInterventionID(hub, am)); i != nil {
		return i.Status
	}
	return ""
}

func interventionReason(st store.EpicState, hub, am string) string {
	if i := st.Intervention(amendmentInterventionID(hub, am)); i != nil {
		return i.ResolvedReason
	}
	return ""
}

// noticeKilledAfterDelivery is a Queue whose send delivers into the
// recipient's inbox and then fails before writing the sender's outbox copy
// or reporting an id, as amq may.
type noticeKilledAfterDelivery struct {
	Queue
	id string
}

func (q noticeKilledAfterDelivery) Post(_ context.Context, root, verb string, args ...string) (amq.Sent, []byte, error) {
	flag := map[string]string{}
	for i := 0; i < len(args); i++ {
		if !strings.HasPrefix(args[i], "--") {
			continue
		}
		if k, v, ok := strings.Cut(args[i], "="); ok {
			flag[k] = v
		} else if i+1 < len(args) {
			flag[args[i]] = args[i+1]
			i++
		}
	}
	to, me, ctxJSON := flag["--to"], flag["--me"], flag["--context"]
	if ctxJSON == "" {
		ctxJSON = "{}"
	}
	subject := cmp.Or(strings.TrimSpace(flag["--subject"]), "s")
	thread := cmp.Or(strings.TrimSpace(flag["--thread"]), amq.P2PThread(me, []string{to}))
	body := flag["--body"]
	if body != "" && !strings.HasSuffix(body, "\n") {
		body += "\n"
	}
	hdrJSON, err := json.Marshal(map[string]any{
		"schema": 1, "id": q.id, "from": me, "to": []string{to}, "thread": thread,
		"subject": subject, "created": "2026-12-31T00:00:00Z", "context": json.RawMessage(ctxJSON),
	})
	if err != nil {
		return amq.Sent{}, nil, err
	}
	dir := filepath.Join(root, "agents", to, "inbox", "new")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return amq.Sent{}, nil, err
	}
	if err := os.WriteFile(filepath.Join(dir, q.id+".md"), []byte("---json\n"+string(hdrJSON)+"\n---\n"+body), 0o600); err != nil {
		return amq.Sent{}, nil, err
	}
	return amq.Sent{}, []byte("killed after delivery"), fmt.Errorf("amq %s: killed after delivery", verb)
}

// A notice amq delivered into the lead's inbox and never wrote to the
// outbox is the delivery: the replay finds it there under its token and
// mails nothing again.
func TestANoticeDeliveredWithoutAnOutboxCopyIsTheDelivery(t *testing.T) {
	e, _, _ := amendWorld(t)
	ctx := context.Background()
	real := e.AMQ
	e.AMQ = noticeKilledAfterDelivery{Queue: real, id: "notice-1"}
	first, err := asCommand(e, userEnv).Amend(ctx, userEnv, AmendRequest{Session: "session:e", Asked: "also cover logout", BaseRevision: 1, OpID: "op-1"})
	e.AMQ = real
	if err != nil {
		t.Fatalf("the amendment: %v", err)
	}
	if first.Revision != 2 {
		t.Fatalf("the revision: %+v", first)
	}
	if first.Notice == nil || !first.Notice.Sent || first.Notice.MsgID != "notice-1" {
		t.Fatalf("the notice amq delivered and did not confirm: %+v", first.Notice)
	}
	if _, err := amq.ReadHeader(e.Paths.Root(), "agy-05", amq.BoxUnread, "notice-1"); err != nil {
		t.Fatalf("the delivered notice: %v", err)
	}
	unread, _ := amq.Unread(e.Paths.Root(), "agy-05")
	again, err := asCommand(e, userEnv).Amend(ctx, userEnv, AmendRequest{Session: "session:e", Asked: "also cover logout", BaseRevision: 1, OpID: "op-1"})
	if err != nil || !again.Replayed || again.Notice == nil || !again.Notice.Sent || again.Notice.MsgID != "notice-1" {
		t.Fatalf("the replay: %+v %v", again.Notice, err)
	}
	now, _ := amq.Unread(e.Paths.Root(), "agy-05")
	if len(now) != len(unread) {
		t.Errorf("the replay mailed the lead again: %v, then %v", unread, now)
	}
}
