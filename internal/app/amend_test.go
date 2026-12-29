package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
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

const amendContract = "---\ntitle: v1\n---\n\n```text\nGOAL: ship the cache\n\nSCOPE: propose\n\nBOUNDARIES:\n- Reserved: merging to main\n\nDONE WHEN:\n- `go test ./...`\n```\n"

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

func proposeOK(t *testing.T, e Env, getenv func(string) string, r AmendRequest) AmendResult {
	t.Helper()
	if r.Session == "" {
		r.Session = "session:e"
	}
	res, err := asCommand(e, getenv).ProposeAmendment(context.Background(), getenv, r)
	if err != nil || res.AmID == "" || res.ProposalSHA256 == "" {
		t.Fatalf("propose %+v: %+v %v", r, res, err)
	}
	return res
}

func approve(e Env, getenv func(string) string, p AmendResult, asked string) (ApproveResult, error) {
	return asCommand(e, getenv).ApproveAmendment(context.Background(), getenv, ApproveRequest{AmID: p.AmID, ExpectedSHA256: p.ProposalSHA256, Asked: asked})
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

// Two proposals on base r1: the first approved makes r2, and the other is
// void from then on, its approval refused as stale_base. Each state is kept
// once in the Hub's inbox as kind amendment, with amend_id, amend_state,
// and, for the approval, grant_revision.
func TestAmendTwoProposalsOnOneBase(t *testing.T) {
	e, hub, _ := amendWorld(t)
	a := proposeOK(t, e, userEnv, AmendRequest{Asked: "also cover logout", OpID: "op-a"})
	b := proposeOK(t, e, userEnv, AmendRequest{Asked: "also cover login", OpID: "op-b"})
	if a.AmID != "am-1" || b.AmID != "am-2" || a.BaseRevision != 1 || b.BaseRevision != 1 {
		t.Fatalf("proposals %+v %+v", a, b)
	}
	res, err := approve(e, userEnv, a, "")
	if err != nil || res.Revision != 2 || !slices.Equal(res.Voided, []string{"am-2"}) {
		t.Fatalf("approve am-1: %+v %v", res, err)
	}
	if _, err := approve(e, userEnv, b, ""); !isCode(err, fault.Conflict) || reasonOf(err) != "stale_base" {
		t.Fatalf("approve am-2 after am-1: %v", err)
	}
	if g := grantOf(t, e, "session:e"); g.Revision != 2 || !g.ChainOK || g.Words != "also cover logout" {
		t.Fatalf("grant after am-1: %+v", g)
	}
	all, err := e.ListAmendments(userEnv, AmendListRequest{All: true})
	if err != nil || len(all) != 2 || all[0].State != store.AmendApproved || all[0].Revision != 2 || all[1].State != store.AmendVoid || all[1].Reason != "stale_base" {
		t.Fatalf("list --all: %+v %v", all, err)
	}
	if pending, _ := e.ListAmendments(userEnv, AmendListRequest{}); len(pending) != 0 {
		t.Errorf("pending after the approval: %+v", pending)
	}
	x, _ := e.Store.HubInbox(hub)
	var got []string
	for _, r := range x {
		if r.Kind == store.InboxAmendment {
			got = append(got, r.AmendID+" "+r.AmendState)
			if r.AmendState == store.AmendApproved && r.GrantRevision != 2 || r.DedupeKey != "amendment:session:e:"+r.AmendID+":"+r.AmendState {
				t.Errorf("inbox entry %+v", r)
			}
		}
	}
	if want := []string{"am-1 proposed", "am-2 proposed", "am-1 approved", "am-2 void"}; !slices.Equal(got, want) {
		t.Errorf("inbox amendment entries %v, want %v", got, want)
	}
}

// The same op id with the same input replays the proposal; with other
// input it is op_id_reused. A closed Epic takes no proposal.
func TestAmendProposeReplaysItsOpID(t *testing.T) {
	e, hub, _ := amendWorld(t)
	r := AmendRequest{Session: "session:e", Asked: "merge it", Releases: []string{"Reserved: merging to main=repo x PR 3 base main head abc"}, OpID: "op-1"}
	first := proposeOK(t, e, userEnv, r)
	again, err := e.ProposeAmendment(context.Background(), userEnv, r)
	if err != nil || !again.Replayed || again.AmID != first.AmID || again.ProposalSHA256 != first.ProposalSHA256 || again.Seq != first.Seq {
		t.Fatalf("replay: %+v %v", again, err)
	}
	other := r
	other.Asked = "do not merge it"
	if _, err := e.ProposeAmendment(context.Background(), userEnv, other); !isCode(err, fault.Conflict) || reasonOf(err) != "op_id_reused" {
		t.Fatalf("op id with other input: %v", err)
	}
	if x, _ := e.Store.HubInbox(hub); len(x) != 1 {
		t.Errorf("inbox after a replay and a refusal: %+v", x)
	}
	lc, _, _ := e.Store.EpicLifecycle("session:e")
	lc.Advance(store.EpicClosed, time.Now())
	if err := e.Store.PutEpicLifecycle(lc); err != nil {
		t.Fatal(err)
	}
	if _, err := e.ProposeAmendment(context.Background(), userEnv, AmendRequest{Session: "session:e", Asked: "x", OpID: "op-2"}); reasonOf(err) != "epic_closed" {
		t.Errorf("a closed Epic: %v", err)
	}
}

// --op-id is optional, as on the other mutating commands: a proposal
// without one is new each time, named by a fresh auto: op id the result
// returns, and retried with that op id it replays. A dry run without one
// names none and keeps nothing.
func TestAmendProposeWithoutAnOpID(t *testing.T) {
	e, hub, _ := amendWorld(t)
	r := AmendRequest{Session: "session:e", Asked: "also cover logout"}
	dry := r
	dry.DryRun = true
	if res, err := e.ProposeAmendment(context.Background(), userEnv, dry); err != nil || res.OpID != "" || res.AmID != "" || res.BaseRevision != 1 {
		t.Fatalf("a dry run without an op id: %+v %v", res, err)
	}
	if x, _ := e.Store.HubInbox(hub); len(x) != 0 {
		t.Fatalf("the dry run kept %+v", x)
	}
	a := proposeOK(t, e, userEnv, r)
	b := proposeOK(t, e, userEnv, r)
	if !strings.HasPrefix(a.OpID, "auto:") || !strings.HasPrefix(b.OpID, "auto:") || a.OpID == b.OpID || a.AmID == b.AmID || a.Replayed || b.Replayed {
		t.Fatalf("two proposals without an op id: %+v %+v", a, b)
	}
	retry := r
	retry.OpID = a.OpID
	again, err := e.ProposeAmendment(context.Background(), userEnv, retry)
	if err != nil || !again.Replayed || again.AmID != a.AmID || again.ProposalSHA256 != a.ProposalSHA256 {
		t.Fatalf("a retry with the returned op id: %+v %v", again, err)
	}
	if all, _ := e.ListAmendments(userEnv, AmendListRequest{All: true}); len(all) != 2 {
		t.Errorf("amendments %+v", all)
	}
}

// A proposal without --op-id that is kept but not yet in the Hub's inbox
// names the op id minted for it, so the retry that finishes it replays it
// rather than proposing another.
func TestAmendWithoutAnOpIDNamesItsOpIDWhenItFailsPartWay(t *testing.T) {
	e, hub, _ := amendWorld(t)
	inbox := e.Paths.HubInboxPath(hub)
	if err := os.MkdirAll(inbox, 0o700); err != nil {
		t.Fatal(err)
	}
	_, err := e.ProposeAmendment(context.Background(), userEnv, AmendRequest{Session: "session:e", Asked: "also cover logout"})
	m := regexp.MustCompile(`--op-id (auto:[0-9a-f]{16})`).FindStringSubmatch(fmt.Sprint(err))
	if err == nil || m == nil || !strings.Contains(err.Error(), "am-1 is kept") {
		t.Fatalf("a proposal kept part way: %v", err)
	}
	if err := os.Remove(inbox); err != nil {
		t.Fatal(err)
	}
	again, err := e.ProposeAmendment(context.Background(), userEnv, AmendRequest{Session: "session:e", Asked: "also cover logout", OpID: m[1]})
	if err != nil || !again.Replayed || again.AmID != "am-1" || again.Seq == 0 {
		t.Fatalf("the retry with %s: %+v %v", m[1], again, err)
	}
	if all, _ := e.ListAmendments(userEnv, AmendListRequest{All: true}); len(all) != 1 {
		t.Errorf("amendments %+v", all)
	}
}

// A crash after the revision is notarized, before the lead is told: the
// revision stands, and approving again replays its receipt and sends the
// notice, which the lead's arrival gate keeps.
func TestAmendReplayAfterACrashBeforeTheNotice(t *testing.T) {
	e, _, _ := amendWorld(t)
	p := proposeOK(t, e, userEnv, AmendRequest{Asked: "also cover logout", OpID: "op-1"})
	a, err := e.amendment(mustHub(t, e), p.AmID)
	if err != nil {
		t.Fatal(err)
	}
	scope, err := e.amendScope(Operator{}, "")
	if err != nil {
		t.Fatal(err)
	}
	// The commit alone, as a run that died before its notice did.
	if _, err := e.approve(context.Background(), scope, a, store.Approval{ApprovedVia: store.ApprovedHumanGate}, false); err != nil {
		t.Fatal(err)
	}
	if ids, _ := amq.IDs(e.Paths.Root(), "agy-05", amq.BoxUnread); len(ids) != 0 {
		t.Fatalf("the lead was told before the replay: %v", ids)
	}
	res, err := approve(e, userEnv, p, "")
	if err != nil || !res.Replayed || res.Revision != 2 || res.Notice == nil || !res.Notice.Sent || res.Notice.Lead != "agy-05" {
		t.Fatalf("replayed approval: %+v %v", res, err)
	}
	hdr, err := amq.ReadHeader(e.Paths.Root(), "agy-05", amq.BoxUnread, res.Notice.MsgID)
	if err != nil || hdr.From != "agy-05" || !strings.HasPrefix(hdr.Subject, "grant r2: also cover logout") {
		t.Fatalf("the lead's notice %+v %v", hdr, err)
	}
	kept, err := e.admit(context.Background(), recordNamed(t, e, "agy-05"))
	if err != nil || !slices.Contains(kept, res.Notice.MsgID) {
		t.Fatalf("the lead's arrival gate kept %v %v", kept, err)
	}
	if g := grantOf(t, e, "session:e"); g.Revision != 2 || !g.ChainOK {
		t.Errorf("grant %+v", g)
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

// With no live lead the revision stands; the notice says why it was not
// sent, and the lead reads the revision with epic grant when it is back.
func TestAmendWithNoLiveLead(t *testing.T) {
	e, _, _ := amendWorld(t)
	p := proposeOK(t, e, userEnv, AmendRequest{Asked: "pause after S1", OpID: "op-1"})
	leave(t, e, "agy-05")
	res, err := approve(e, userEnv, p, "")
	if err != nil || res.Revision != 2 || res.Notice == nil || res.Notice.Sent || res.Notice.Reason != "no_live_lead" {
		t.Fatalf("approve with no live lead: %+v %v", res, err)
	}
	if g := grantOf(t, e, "session:e"); g.Revision != 2 || g.GrantPath != e.Paths.RevisionMarkdownPath("session:e", 2) {
		t.Errorf("grant %+v", g)
	}
}

// The --goal file is read when proposed: editing it afterwards changes
// nothing previewed, notarized, run, or checked.
func TestAmendGoalIsSnapshotAtPropose(t *testing.T) {
	e, _, _ := amendWorld(t)
	src := filepath.Join(t.TempDir(), "goal-v2.md")
	v2 := strings.NewReplacer("SCOPE: propose", "SCOPE: land", "title: v1", "title: v2\nsupersedes: [goal.md]").Replace(amendContract)
	if err := os.WriteFile(src, []byte(v2), 0o600); err != nil {
		t.Fatal(err)
	}
	// A replacement is complete and names the contract it replaces.
	n := 0
	for label, bad := range map[string]string{
		"no supersedes":            amendContract,
		"another contract":         strings.Replace(v2, "[goal.md]", "[other-goal.md]", 1),
		"a name that only ends so": strings.Replace(v2, "[goal.md]", "[oal.md]", 1),
		"no DONE WHEN":             v2[:strings.Index(v2, "DONE WHEN:")] + "```\n",
	} {
		n++
		if _, err := e.ProposeAmendment(context.Background(), userEnv, AmendRequest{Session: "session:e", Goal: []byte(bad), Asked: "x", OpID: fmt.Sprintf("op-bad-%d", n)}); !errors.Is(err, ErrUsage) {
			t.Errorf("a replacement with %s: %v", label, err)
		}
	}
	p := proposeOK(t, e, userEnv, AmendRequest{Goal: []byte(v2), GoalPath: src, Asked: "merge it yourself", OpID: "op-1"})
	if err := os.WriteFile(src, []byte(strings.Replace(v2, "go test", "true", 1)), 0o600); err != nil {
		t.Fatal(err)
	}
	show, err := e.ShowAmendment(userEnv, "", p.AmID)
	if err != nil || show.Goal == nil || *show.Goal != v2 || !show.Intact {
		t.Fatalf("show after the source changed: %+v %v", show, err)
	}
	changed := map[string]bool{}
	for _, d := range show.Sections {
		changed[d.Section] = d.Changed
		if d.Section == "DONE WHEN" && d.New != "- `go test ./...`" {
			t.Errorf("DONE WHEN in the diff: %q", d.New)
		}
	}
	if !changed["SCOPE"] || changed["GOAL"] || changed["DONE WHEN"] || !strings.Contains(show.Markdown, "SCOPE (changed)") || !strings.Contains(show.Markdown, "`go test ./...`") {
		t.Errorf("diff %v\n%s", changed, show.Markdown)
	}
	res, err := approve(e, userEnv, p, "")
	if err != nil {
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
}

// A revision with no --goal keeps the contract before it, checked against
// its digest: one edited since is refused (contract_drift). Each revision
// runs its own verified snapshot, so later edits to the opening contract
// leave the head intact.
func TestAmendWordsOnlyRevisionKeepsAVerifiedSnapshot(t *testing.T) {
	e, _, goal := amendWorld(t)
	p := proposeOK(t, e, userEnv, AmendRequest{Asked: "also cover logout", OpID: "op-1"})
	if err := os.WriteFile(goal, []byte(amendContract+"\nDONE WHEN: true\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := approve(e, userEnv, p, ""); !isCode(err, fault.Conflict) || reasonOf(err) != "contract_drift" {
		t.Fatalf("approve over a drifted contract: %v", err)
	}
	if _, ok, _ := e.Store.GrantChain("session:e"); !ok {
		t.Fatal("no chain")
	}
	if g := grantOf(t, e, "session:e"); g.Revision != 1 || g.ContractSHA256OK || g.ContractNote != ContractDrift {
		t.Fatalf("grant over the drifted contract: %+v", g)
	}
	if err := os.WriteFile(goal, []byte(amendContract), 0o600); err != nil {
		t.Fatal(err)
	}
	r2, err := approve(e, userEnv, p, "")
	if err != nil || r2.Revision != 2 {
		t.Fatalf("approve: %+v %v", r2, err)
	}
	p3 := proposeOK(t, e, userEnv, AmendRequest{Asked: "and the session expiry", OpID: "op-2"})
	r3, err := approve(e, userEnv, p3, "")
	if err != nil || r3.Revision != 3 {
		t.Fatalf("approve r3: %+v %v", r3, err)
	}
	if err := os.WriteFile(goal, []byte("rewritten"), 0o600); err != nil {
		t.Fatal(err)
	}
	// A words-only revision on r3 whose snapshot moved: contract_drift.
	p4 := proposeOK(t, e, userEnv, AmendRequest{Asked: "and the audit log", OpID: "op-3"})
	snap3 := e.Paths.RevisionGoalPath("session:e", 3)
	if err := os.Chmod(snap3, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(snap3, []byte("drifted"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := approve(e, userEnv, p4, ""); reasonOf(err) != "contract_drift" {
		t.Errorf("approve over a drifted r3 snapshot: %v", err)
	}
	if err := os.WriteFile(snap3, []byte(amendContract), 0o644); err != nil {
		t.Fatal(err)
	}
	g := grantOf(t, e, "session:e")
	if g.Revision != 3 || !g.ChainOK || !g.ContractSHA256OK || *g.Contract != e.Paths.RevisionGoalPath("session:e", 3) {
		t.Fatalf("grant r3 after the opening contract changed: %+v", g)
	}
	for k := 2; k <= 3; k++ {
		if b, err := os.ReadFile(e.Paths.RevisionGoalPath("session:e", k)); err != nil || string(b) != amendContract {
			t.Errorf("r%d's snapshot %q %v", k, b, err)
		}
	}
}

// A grant of words alone has no contract: epic grant says so as
// words_only, and a revision of it keeps none.
func TestAmendWordsOnlyGrant(t *testing.T) {
	e, _, _ := amendWorld(t)
	if err := os.RemoveAll(e.Paths.SessionDir("session:e")); err != nil {
		t.Fatal(err)
	}
	if err := e.Store.PutEpicLifecycle(store.EpicLifecycle{SessionID: "session:e", Server: fakeServer, State: store.EpicOpened}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.Store.PutGrant(store.Grant{Asked: "fix the login bug", RelayedBy: "claude-02", RelayedAt: e.Now(), SessionID: "session:e"}); err != nil {
		t.Fatal(err)
	}
	g := grantOf(t, e, "session:e")
	if g.Contract != nil || g.ContractSHA256 != nil || g.ContractSHA256OK || g.ContractNote != ContractWordsOnly || g.Revision != 1 || !g.ChainOK || g.Approval != nil {
		t.Fatalf("words-only grant %+v", g)
	}
	b, _ := json.Marshal(g)
	if !strings.Contains(string(b), `"contract":null`) || !strings.Contains(string(b), `"approval":null`) {
		t.Errorf("wire %s", b)
	}
	p := proposeOK(t, e, userEnv, AmendRequest{Asked: "and the signup bug", OpID: "op-1"})
	if res, err := approve(e, userEnv, p, ""); err != nil || res.Contract != nil {
		t.Fatalf("approve: %+v %v", res, err)
	}
	if g := grantOf(t, e, "session:e"); g.Revision != 2 || g.Contract != nil || g.ContractNote != ContractWordsOnly || g.Words != "and the signup bug" || g.Asked != "fix the login bug" {
		t.Errorf("r2 %+v", g)
	}
}

// An approval is the record of the user's yes. A harness no hook adopted is
// admitted to the Operator's commands and approves nothing, with the user's
// words or the bridge's label or neither, whether a session variable or only
// the process tree shows it (Her's agy under `env -i`). A program the user
// runs whose child is a harness (Her's bridge) is the user.
func TestAmendApproveRefusesAnUnrecordedHarness(t *testing.T) {
	e, _, _ := amendWorld(t)
	p := proposeOK(t, e, userEnv, AmendRequest{Asked: "merge it", OpID: "op-1"})
	approveAs := func(getenv func(string) string, asked, via string) (ApproveResult, error) {
		return e.ApproveAmendment(context.Background(), getenv, ApproveRequest{AmID: p.AmID, ExpectedSHA256: p.ProposalSHA256, Asked: asked, Via: via})
	}
	type caller struct {
		name      string
		getenv    func(string) string
		ancestors []proc
	}
	var callers []caller
	for _, k := range core.Kinds() {
		callers = append(callers, caller{"under an unrecorded " + string(k), userEnv,
			[]proc{{PID: fakePID + 7001, Name: "corex"}, {PID: fakePID + 7002, Name: "sh"}, {PID: fakePID + 7003, Name: "env"}, {PID: fakePID + 7004, Name: string(k)}, {PID: fakePID + 7005, Name: "node"}}})
	}
	for _, v := range sessionVars {
		callers = append(callers, caller{"a session only " + v.name + " names", paneEnv("", v.name, "headless"), []proc{{PID: fakePID + 7001, Name: "corex"}, {PID: fakePID + 7002, Name: "sh"}}})
	}
	for _, c := range callers {
		e.Ancestors = func() ([]proc, error) { return c.ancestors, nil }
		if err := e.OperatorGate(c.getenv, core.NoSelfReads); err != nil {
			t.Errorf("%s at the gate: %v", c.name, err)
		}
		for _, r := range [][2]string{{"", ""}, {"yes", ""}, {"", ViaHerWeixin}, {"yes", ViaHerWeixin}} {
			if res, err := approveAs(c.getenv, r[0], r[1]); operatorReason(err) != GuardOperatorOnly || !errors.Is(err, ErrRefused) {
				t.Errorf("%s, --asked %q --via %q: %+v %v", c.name, r[0], r[1], res, err)
			}
		}
	}
	if g := grantOf(t, e, "session:e"); g.Revision != 1 {
		t.Fatalf("a refused approval notarized r%d", g.Revision)
	}
	// The bridge: launchd → node → this command; agy acp is node's child.
	e.Ancestors = func() ([]proc, error) {
		return []proc{{PID: fakePID + 7001, Name: "corex"}, {PID: fakePID + 7010, Name: "node"}}, nil
	}
	for _, v := range []string{"delegated", "1"} {
		if _, err := approveAs(paneEnv("", "ME_LANE", v), "yes", ViaHerWeixin); operatorReason(err) != GuardDelegated {
			t.Errorf("ME_LANE=%s: %v", v, err)
		}
	}
	res, err := approveAs(userEnv, "", ViaHerWeixin)
	if err != nil || res.ApprovedVia != store.ApprovedOwnerChallenge || res.ApprovedBy != nil || res.ApprovedWords != nil {
		t.Fatalf("the bridge's approval: %+v %v", res, err)
	}
	// The retired marker is read by no rule.
	p = proposeOK(t, e, userEnv, AmendRequest{Asked: "merge it", OpID: "op-retired"})
	if res, err := approveAs(paneEnv("", "AGY_UNATTENDED", "1"), "", ""); err != nil || res.ApprovedVia != store.ApprovedHumanGate {
		t.Errorf("AGY_UNATTENDED: %+v %v", res, err)
	}
}

// A top-level agent of no role the user started approves on the user's words
// as itself: the revision records interactive_agent, its handle, and the
// words, and the chain still verifies. Without the words, or with the
// bridge's label, it approves nothing.
func TestAmendAStandaloneAgentApprovesOnTheUsersWords(t *testing.T) {
	e, _, _ := amendWorld(t)
	put(t, e, seed{Handle: "codex-11", Kind: core.Codex, SessionID: "session:plain", AgentPID: agentProcess(t), AdoptedAt: time.Now()})
	p := proposeOK(t, e, userEnv, AmendRequest{Asked: "merge it", OpID: "op-1"})
	solo := paneEnv("block:codex-11")
	if _, err := approve(e, solo, p, " "); !isCode(err, fault.ConfirmationRequired) || !errors.Is(err, ErrRefused) {
		t.Errorf("without the user's words: %v", err)
	}
	if _, err := asCommand(e, solo).ApproveAmendment(context.Background(), solo, ApproveRequest{AmID: p.AmID, ExpectedSHA256: p.ProposalSHA256, Asked: "yes", Via: ViaHerWeixin}); !errors.Is(err, ErrUsage) {
		t.Errorf("with the bridge's label: %v", err)
	}
	res, err := approve(e, solo, p, "可以，批准")
	if err != nil || res.ApprovedVia != store.ApprovedInteractiveAgent || res.ApprovedBy == nil || *res.ApprovedBy != "codex-11" || res.ApprovedWords == nil || *res.ApprovedWords != "可以，批准" {
		t.Fatalf("receipt %+v %v", res, err)
	}
	g := grantOf(t, e, "session:e")
	if !g.ChainOK || g.Revision != 2 || g.Approval.ApprovedVia != "interactive_agent" || *g.Approval.ApprovedBy != "codex-11" {
		t.Errorf("epic grant %+v", g)
	}
	if md := readOnly(t, e.Paths.RevisionMarkdownPath("session:e", 2)); !strings.Contains(md, "- approved_via: interactive_agent\n- approved_by: codex-11\n") {
		t.Errorf("r2.md:\n%s", md)
	}
}

// An attended personal agent approves on the user's words: the revision
// records attended_personal, its handle, and the words. A proposal made
// by one caller with words W1 and approved by another with words W2 keeps
// both apart, in the files, the receipt, and epic grant.
func TestAmendAttendedPersonalApprovesOnTheUsersWords(t *testing.T) {
	e, _, _ := amendWorld(t)
	w1, w2 := "让 X 那个 epic 直接合进 main", "可以，批准 am-1"
	p := proposeOK(t, e, userEnv, AmendRequest{Asked: w1, OpID: "op-1"})
	res, err := approve(e, paneEnv("block:claude-03"), p, w2)
	if err != nil {
		t.Fatal(err)
	}
	if res.ApprovedVia != store.ApprovedAttendedPersonal || res.ApprovedBy == nil || *res.ApprovedBy != "claude-03" || res.ApprovedWords == nil || *res.ApprovedWords != w2 ||
		res.ProposedBy != core.UserHandle || res.Words != w1 {
		t.Fatalf("receipt %+v", res)
	}
	var rec store.Revision
	b, err := os.ReadFile(e.Paths.RevisionPath("session:e", 2))
	if err != nil || json.Unmarshal(b, &rec) != nil {
		t.Fatalf("r2.json %s %v", b, err)
	}
	if rec.Proposal.ProposedBy != core.UserHandle || rec.Proposal.Words != w1 || rec.Approval.ApprovedVia != store.ApprovedAttendedPersonal ||
		*rec.Approval.ApprovedBy != "claude-03" || *rec.Approval.ApprovedWords != w2 {
		t.Fatalf("r2.json %s", b)
	}
	md := readOnly(t, e.Paths.RevisionMarkdownPath("session:e", 2))
	if !strings.Contains(md, "> "+w1+"\n") || !strings.Contains(md, "> "+w2+"\n") || !strings.Contains(md, "approved_by: claude-03") {
		t.Errorf("r2.md:\n%s", md)
	}
	g := grantOf(t, e, "session:e")
	if g.Proposal == nil || g.Proposal.Words != w1 || g.Proposal.ProposedBy != core.UserHandle || g.Approval == nil || *g.Approval.ApprovedWords != w2 ||
		*g.Approval.ApprovedBy != "claude-03" || g.Approval.ApprovedVia != store.ApprovedAttendedPersonal || g.Words != w1 {
		t.Errorf("epic grant %+v", g)
	}
	// And the reverse: a personal agent proposes, a plain shell approves.
	p2 := proposeOK(t, e, paneEnv("block:claude-02"), AmendRequest{Asked: "pause after S2", OpID: "op-2"})
	res2, err := approve(e, userEnv, p2, "")
	if err != nil || res2.ProposedBy != "claude-02" || res2.ProposedRole != core.GrantRolePersonal || res2.ApprovedVia != store.ApprovedHumanGate || res2.ApprovedBy != nil || res2.ApprovedWords != nil {
		t.Errorf("a shell's approval of a personal agent's proposal: %+v %v", res2, err)
	}
}

// Who may not approve: a personal agent without the user's words, or
// recorded delegated; an Epic's lead or member; an agent caller with --via.
// Nothing is notarized. A live personal agent that only inherited ME_LANE
// (or carries a retired marker) is no refusal: its record decides its lane.
func TestAmendApproveRefusals(t *testing.T) {
	e, _, _ := amendWorld(t)
	put(t, e, seed{Handle: "codex-07", Kind: core.Codex, Role: "reviewer", SessionID: "session:e", AgentPID: agentProcess(t), AdoptedAt: time.Now()},
		seed{Handle: "claude-08", Kind: core.Claude, Role: core.PersonalRole, SessionID: "session:claude-02", AgentPID: agentProcess(t), AdoptedAt: time.Now(), Delegated: true})
	p := proposeOK(t, e, userEnv, AmendRequest{Asked: "merge it", OpID: "op-1"})
	try := func(label string, getenv func(string) string, r ApproveRequest, check func(error) bool) {
		t.Helper()
		r.AmID, r.ExpectedSHA256 = p.AmID, p.ProposalSHA256
		if _, err := asCommand(e, getenv).ApproveAmendment(context.Background(), getenv, r); !check(err) {
			t.Errorf("%s: %v", label, err)
		}
	}
	reason := func(want string) func(error) bool { return func(err error) bool { return operatorReason(err) == want } }
	try("a personal agent without --asked", paneEnv("block:claude-03"), ApproveRequest{}, func(err error) bool {
		return isCode(err, fault.ConfirmationRequired) && errors.Is(err, ErrRefused)
	})
	for _, kv := range [][2]string{{"ME_LANE", "delegated"}, {"ME_LANE", "1"}, {"AGY_UNATTENDED", "1"}} {
		getenv := paneEnv("block:claude-03", kv[0], kv[1])
		res, err := asCommand(e, getenv).ApproveAmendment(context.Background(), getenv, ApproveRequest{AmID: p.AmID, ExpectedSHA256: p.ProposalSHA256, Asked: "yes", DryRun: true})
		if err != nil || res.ApprovedVia != store.ApprovedAttendedPersonal || res.ApprovedBy == nil || *res.ApprovedBy != "claude-03" {
			t.Errorf("a personal agent with %s=%s: %+v %v", kv[0], kv[1], res, err)
		}
	}
	try("a personal agent recorded delegated", paneEnv("block:claude-08"), ApproveRequest{Asked: "yes"}, reason(GuardDelegated))
	try("the Epic's lead", paneEnv("block:agy-05"), ApproveRequest{Asked: "yes"}, reason(GuardOperatorOnly))
	try("an Epic member", paneEnv("block:codex-07"), ApproveRequest{Asked: "yes"}, reason(GuardOperatorOnly))
	try("the lead with --via", paneEnv("block:agy-05"), ApproveRequest{Via: ViaHerWeixin}, reason(GuardOperatorOnly))
	try("a personal agent with --via", paneEnv("block:claude-03"), ApproveRequest{Asked: "yes", Via: ViaHerWeixin}, func(err error) bool { return errors.Is(err, ErrUsage) })
	try("the user's shell", userEnv, ApproveRequest{}, func(err error) bool { return err == nil })
	if _, err := e.ApproveAmendment(context.Background(), userEnv, ApproveRequest{AmID: p.AmID, ExpectedSHA256: strings.Repeat("0", 64)}); reasonOf(err) != "sha_mismatch" {
		t.Errorf("another proposal_sha256: %v", err)
	}
	if g := grantOf(t, e, "session:e"); g.Revision != 2 || g.Approval.ApprovedVia != store.ApprovedHumanGate {
		t.Errorf("grant %+v", g)
	}
}

// A revision file rewritten (chmod'ed and changed) breaks the chain:
// epic grant reports chain_ok false, and no approval extends it.
func TestGrantChainReportsARewrittenRevision(t *testing.T) {
	e, _, _ := amendWorld(t)
	p := proposeOK(t, e, userEnv, AmendRequest{Asked: "also cover logout", OpID: "op-1"})
	if _, err := approve(e, userEnv, p, ""); err != nil {
		t.Fatal(err)
	}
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
	p2 := proposeOK(t, e, userEnv, AmendRequest{Asked: "x", OpID: "op-2"})
	if _, err := approve(e, userEnv, p2, ""); reasonOf(err) != "chain_broken" {
		t.Errorf("approving on a broken chain: %v", err)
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
	p := proposeOK(t, e, userEnv, AmendRequest{Asked: "also cover logout", OpID: "op-1"})
	if _, err := approve(e, userEnv, p, ""); err != nil {
		t.Fatal(err)
	}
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
	// And with its readable form gone, the reader falls back to rendering
	// the record, which a malformed one survives.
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
	v2 := "---\ntitle: v2\nsupersedes: [goal.md]\n---\n\n```text\nGOAL: ship the cache\n\nSCOPE: land\n\nBOUNDARIES:\n- Reserved: merging to main\n\nDONE WHEN:\n- `go test ./internal/app`\n```\n\nThe old contract, for reference:\n\n" + amendContract[strings.Index(amendContract, "```text"):]
	p := proposeOK(t, e, userEnv, AmendRequest{Goal: []byte(v2), Asked: "merge it yourself", OpID: "op-1"})
	show, err := e.ShowAmendment(userEnv, "", p.AmID)
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range show.Sections {
		switch d.Section {
		case "SCOPE":
			if !d.Changed || d.New != "land" {
				t.Errorf("SCOPE in the diff: %+v", d)
			}
		case "DONE WHEN":
			if !d.Changed || d.New != "- `go test ./internal/app`" {
				t.Errorf("DONE WHEN in the diff: %+v", d)
			}
		}
	}
	incomplete := "---\nsupersedes: [goal.md]\n---\n\n```text\nGOAL: ship the cache\n\nSCOPE: land\n```\n\nAn example:\n\n```text\nDONE WHEN:\n- `true`\n```\n"
	if _, err := e.ProposeAmendment(context.Background(), userEnv, AmendRequest{Session: "session:e", Goal: []byte(incomplete), Asked: "x", OpID: "op-2"}); !errors.Is(err, ErrUsage) {
		t.Errorf("a contract whose DONE WHEN is only in an example: %v", err)
	}
}

// MODE is not a contract section: a `MODE:` line in a goal file is text of the
// section it stands in, here SCOPE, and the diff names no MODE.
func TestAmendShowHasNoModeSection(t *testing.T) {
	e, _, _ := amendWorld(t)
	v2 := strings.NewReplacer("SCOPE: propose\n", "SCOPE: propose\nMODE: attended\n", "title: v1", "title: v2\nsupersedes: [goal.md]").Replace(amendContract)
	p := proposeOK(t, e, userEnv, AmendRequest{Goal: []byte(v2), Asked: "stay with me", OpID: "op-1"})
	show, err := e.ShowAmendment(userEnv, "", p.AmID)
	if err != nil {
		t.Fatal(err)
	}
	want := []SectionDiff{
		{Section: "GOAL", Old: "ship the cache", New: "ship the cache"},
		{Section: "CONTEXT"},
		{Section: "SCOPE", Old: "propose", New: "propose\nMODE: attended", Changed: true},
		{Section: "BOUNDARIES", Old: "- Reserved: merging to main", New: "- Reserved: merging to main"},
		{Section: "DONE WHEN", Old: "- `go test ./...`", New: "- `go test ./...`"},
	}
	if !slices.Equal(show.Sections, want) {
		t.Errorf("sections\n got %+v\nwant %+v", show.Sections, want)
	}
}

// An amendment that changes only CONTEXT says so: its diff shows the CONTEXT
// it adds, and every other section as unchanged.
func TestAmendShowsAContextOnlyChange(t *testing.T) {
	e, _, _ := amendWorld(t)
	v2 := strings.NewReplacer("SCOPE:", "CONTEXT:\n- Base: main at 2222222\n\nSCOPE:", "title: v1", "title: v2\nsupersedes: [goal.md]").Replace(amendContract)
	p := proposeOK(t, e, userEnv, AmendRequest{Goal: []byte(v2), Asked: "start from the new main", OpID: "op-1"})
	show, err := e.ShowAmendment(userEnv, "", p.AmID)
	if err != nil {
		t.Fatal(err)
	}
	want := []SectionDiff{
		{Section: "GOAL", Old: "ship the cache", New: "ship the cache"},
		{Section: "CONTEXT", New: "- Base: main at 2222222", Changed: true},
		{Section: "SCOPE", Old: "propose", New: "propose"},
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

// A revision committed by a run that died before it recorded the outcome
// stays approved: a later approval that voids its siblings records its
// approval instead, and approving it again replays its receipt.
func TestAmendCommittedRevisionIsNeverVoided(t *testing.T) {
	e, _, _ := amendWorld(t)
	a := proposeOK(t, e, userEnv, AmendRequest{Asked: "also cover logout", OpID: "op-a"})
	b := proposeOK(t, e, userEnv, AmendRequest{Asked: "also cover login", OpID: "op-b"})
	hub := mustHub(t, e)
	am, err := e.amendment(hub, a.AmID)
	if err != nil {
		t.Fatal(err)
	}
	chain, err := e.grantChain("session:e")
	if err != nil {
		t.Fatal(err)
	}
	// What approve notarizes, and nothing after it: the outcome, the inbox
	// entry, and the sibling's void are left undone.
	rec := store.Revision{Revision: 2, SessionID: "session:e", Supersedes: store.Supersedes{Revision: 1, Path: chain.Head().Path, SHA256: chain.Head().SHA256},
		Proposal: am, Approval: store.Approval{ApprovedVia: store.ApprovedHumanGate, ApprovedAt: e.Now().UTC()}}
	snap := []byte(amendContract)
	path, sum := e.Paths.RevisionGoalPath("session:e", 2), store.ContractDigest(snap)
	rec.Contract, rec.ContractSHA256 = &path, &sum
	if err := e.Store.PutRevision(rec, snap, ""); err != nil {
		t.Fatal(err)
	}
	c := proposeOK(t, e, userEnv, AmendRequest{Asked: "and the session expiry", OpID: "op-c"})
	if c.BaseRevision != 2 {
		t.Fatalf("am-3's base %d", c.BaseRevision)
	}
	res, err := approve(e, userEnv, c, "")
	if err != nil || res.Revision != 3 || !slices.Equal(res.Voided, []string{b.AmID}) {
		t.Fatalf("approve am-3: %+v %v", res, err)
	}
	all, _ := e.ListAmendments(userEnv, AmendListRequest{All: true})
	if len(all) != 3 || all[0].State != store.AmendApproved || all[0].Revision != 2 || all[1].State != store.AmendVoid || all[2].Revision != 3 {
		t.Fatalf("list --all: %+v", all)
	}
	again, err := approve(e, userEnv, a, "")
	if err != nil || !again.Replayed || again.Revision != 2 {
		t.Errorf("approve am-1 again: %+v %v", again, err)
	}
}

// Two Hubs linked to one Epic number their proposals apart: each keeps its
// own am-1, lists only its own, and one's approval voids the other's
// pending proposal on the old base.
func TestAmendTwoHubsKeepTheirProposalsApart(t *testing.T) {
	e, hub, _ := amendWorld(t)
	hub2 := physical(t, t.TempDir())
	if err := e.Store.PutLink(core.Link{Hub: core.NewHubKey(fakeServer, hub2), Epic: core.SessionKey{Server: fakeServer, SessionID: "session:e"}}); err != nil {
		t.Fatal(err)
	}
	a := proposeOK(t, e, userEnv, AmendRequest{Hub: hub, Asked: "from hub one", OpID: "op-1"})
	b := proposeOK(t, e, userEnv, AmendRequest{Hub: hub2, Asked: "from hub two", OpID: "op-1"})
	if a.AmID != "am-1" || b.AmID != "am-1" || a.ProposalSHA256 == b.ProposalSHA256 {
		t.Fatalf("proposals %+v %+v", a, b)
	}
	for h, words := range map[string]string{hub: "from hub one", hub2: "from hub two"} {
		l, err := e.ListAmendments(userEnv, AmendListRequest{Hub: h})
		if err != nil || len(l) != 1 || l[0].Words != words || l[0].HubDir != h {
			t.Errorf("list of %s: %+v %v", h, l, err)
		}
	}
	res, err := e.ApproveAmendment(context.Background(), userEnv, ApproveRequest{Hub: hub2, AmID: b.AmID, ExpectedSHA256: b.ProposalSHA256})
	if err != nil || res.Revision != 2 || res.Words != "from hub two" || !slices.Equal(res.Voided, []string{"am-1"}) {
		t.Fatalf("approve hub two's am-1: %+v %v", res, err)
	}
	l, _ := e.ListAmendments(userEnv, AmendListRequest{Hub: hub, All: true})
	if len(l) != 1 || l[0].State != store.AmendVoid || l[0].Reason != "stale_base" {
		t.Errorf("hub one's am-1: %+v", l)
	}
	if _, err := e.ApproveAmendment(context.Background(), userEnv, ApproveRequest{Hub: hub, AmID: a.AmID, ExpectedSHA256: a.ProposalSHA256}); reasonOf(err) != "stale_base" {
		t.Errorf("approve hub one's am-1: %v", err)
	}
}

// A close fences the grant before it kills the Epic's session: a close
// that dies after that (here, its kill fails) leaves every approval and
// proposal refused as epic_closed, and nothing notarized.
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
	p, err := asPane(e, "block:me").ProposeAmendment(context.Background(), personal, AmendRequest{Session: "session:epic", Asked: "merge it", OpID: "op-1"})
	if err != nil {
		t.Fatal(err)
	}
	term.killErr = errors.New("rex went away mid-kill")
	if _, err := closeEpic(e, loc, CloseRequest{Session: "session:epic", Asked: "关掉", Force: true}); err == nil {
		t.Fatal("the close finished despite its kill failing")
	}
	if lc, _, _ := e.Store.EpicLifecycle("session:epic"); lc.State == store.EpicClosed {
		t.Fatal("the close left its tombstone")
	}
	if _, err := asPane(e, "block:me").ApproveAmendment(context.Background(), personal, ApproveRequest{AmID: p.AmID, ExpectedSHA256: p.ProposalSHA256, Asked: "批准"}); reasonOf(err) != "epic_closed" {
		t.Errorf("approve after the close began: %v", err)
	}
	if _, err := asPane(e, "block:me").ProposeAmendment(context.Background(), personal, AmendRequest{Session: "session:epic", Asked: "x", OpID: "op-2"}); reasonOf(err) != "epic_closed" {
		t.Errorf("propose after the close began: %v", err)
	}
	if c, _, _ := e.Store.GrantChain("session:epic"); len(c.Links) != 1 {
		t.Errorf("revisions after the close began: %d", len(c.Links))
	}
}

// Dropping needs no approver; a dropped proposal is never approved, and
// dropping it again changes nothing.
func TestAmendDrop(t *testing.T) {
	e, _, _ := amendWorld(t)
	p := proposeOK(t, e, paneEnv("block:claude-02"), AmendRequest{Asked: "merge it", OpID: "op-1"})
	if res, err := e.DropAmendment(context.Background(), userEnv, "", p.AmID, false); err != nil || !res.Changed || res.State != store.AmendDropped {
		t.Fatalf("drop: %+v %v", res, err)
	}
	if res, err := e.DropAmendment(context.Background(), userEnv, "", p.AmID, false); err != nil || res.Changed {
		t.Errorf("drop again: %+v %v", res, err)
	}
	if _, err := approve(e, userEnv, p, ""); reasonOf(err) != "amend_dropped" {
		t.Errorf("approve a dropped proposal: %v", err)
	}
	if _, err := asPane(e, "block:agy-05").DropAmendment(context.Background(), paneEnv("block:agy-05"), "", p.AmID, false); operatorReason(err) != GuardOperatorOnly {
		t.Errorf("the lead drops: %v", err)
	}
}

// Approve and close race under one lock: either the revision commits
// before the Epic closes, or the approval finds it closed (epic_closed)
// and notarizes nothing.
func TestAmendApproveRacesClose(t *testing.T) {
	for i := 0; i < 6; i++ {
		e, _, loc := closeWorld(t)
		// The test process stands in for the Epic's Pi agents: the
		// personal agent's commands run under none of them.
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
		p, err := asPane(e, "block:me").ProposeAmendment(context.Background(), personal, AmendRequest{Session: "session:epic", Asked: "merge it", OpID: "op-1"})
		if err != nil {
			t.Fatal(err)
		}
		var aerr, cerr error
		approveIt := func() {
			_, aerr = asPane(e, "block:me").ApproveAmendment(context.Background(), personal, ApproveRequest{AmID: p.AmID, ExpectedSHA256: p.ProposalSHA256, Asked: "批准"})
		}
		// Forced: the lead's notice of an approval that came first is mail
		// it has not read, which an unforced close waits on.
		closeIt := func() {
			_, cerr = closeEpic(e, loc, CloseRequest{Session: "session:epic", Asked: "关掉", Force: true})
		}
		switch i % 3 {
		case 0: // the approval first
			approveIt()
			closeIt()
		case 1: // the close first
			closeIt()
			approveIt()
		default: // both at once
			var wg sync.WaitGroup
			wg.Add(2)
			go func() { defer wg.Done(); approveIt() }()
			go func() { defer wg.Done(); closeIt() }()
			wg.Wait()
		}
		if cerr != nil {
			t.Fatalf("close: %v", cerr)
		}
		c, _, _ := e.Store.GrantChain("session:epic")
		switch {
		case i%3 == 0 && aerr != nil, i%3 == 1 && reasonOf(aerr) != "epic_closed":
			t.Fatalf("order %d: approve %v", i%3, aerr)
		case aerr == nil && len(c.Links) == 2:
		case reasonOf(aerr) == "epic_closed" && len(c.Links) == 1:
			if v, _ := asPane(e, "block:me").ListAmendments(personal, AmendListRequest{All: true}); len(v) != 1 || v[0].State != store.AmendVoid {
				t.Errorf("a proposal refused at close: %+v", v)
			}
		default:
			t.Fatalf("approve %v with %d revisions", aerr, len(c.Links))
		}
	}
}

// What waits on the user for an amendment says what it asks, whole: its words,
// each release with its target, and whether the contract changes.
func TestAWaitSaysWhatAnAmendmentAsks(t *testing.T) {
	e, hub, _ := amendWorld(t)
	getenv := paneEnv("", "ME_HUB", hub)
	proposeOK(t, e, getenv, AmendRequest{Asked: "merge it", Releases: []string{"Reserved: merging to main=repo x PR 3 base main head abc"}, OpID: "op-1"})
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
