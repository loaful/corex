package app

import (
	"context"
	"crypto/sha256"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/store"
)

// jobAncestors is the process tree of a LaunchAgent's `me`.
func jobAncestors() ([]proc, error) {
	return []proc{{PID: fakePID + 7001, Name: "corex"}, {PID: fakePID + 7002, Name: "me"}, {PID: 1, Name: "launchd"}}, nil
}

// tree is every file under dir with its content's digest, or its type when it
// is no regular file: amq keeps a waker's socket in its agent's mailbox.
func tree(t *testing.T, dir string) map[string]string {
	t.Helper()
	awaitWakersStarted(t, dir)
	out := map[string]string{}
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		if !d.Type().IsRegular() {
			out[p] = d.Type().String()
			return nil
		}
		b, err := os.ReadFile(p)
		out[p] = fmt.Sprintf("%x", sha256.Sum256(b))
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// A run in the delegated lane with launchd above it (ME_LANE set, no agent)
// is no Operator: every operation of the Operator's, a read, a write, or a
// ring, refuses it for its lane and changes no file.
func TestDelegatedRunIsRefusedEverywhereAndChangesNothing(t *testing.T) {
	e, hub, _ := amendWorld(t)
	e.Ancestors = jobAncestors
	ctx := context.Background()
	p := proposeOK(t, e, userEnv, AmendRequest{Asked: "also cover logout", OpID: "op-a"})
	spec := store.ArtifactBlob{Name: "spec.md", Data: []byte("spec")}
	if err := e.Store.PutArtifacts(store.Manifest{SessionID: "session:e", Seq: 1, By: "agy-05", At: e.Now().UTC(),
		Artifacts: []store.ArtifactEntry{{Name: spec.Name, SHA256: store.RawSHA256(spec.Data), Bytes: len(spec.Data)}}}, []store.ArtifactBlob{spec}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.ReadHubInbox(ctx, userEnv, HubInboxRequest{Limit: 10}); err != nil {
		t.Fatal(err)
	}
	lane := paneEnv("", LaneEnv, LaneDelegated, "ME_HUB", hub)
	before := tree(t, e.Paths.Home)

	into := filepath.Join(t.TempDir(), "out")
	refusal := func(_ any, err error) error { return err }
	// Were the panel's stream let through, it would end at once.
	ended, end := context.WithCancel(ctx)
	end()
	for name, err := range map[string]error{
		"epic list":       refusal(e.ReadCockpitView(ctx, lane, CockpitViewRequest{IncludeClosed: true})),
		"epic show":       refusal(e.ReadCockpitView(ctx, lane, CockpitViewRequest{Session: "session:e"})),
		"epic grant":      refusal(e.ReadGrantAsOperator(lane, "session:e")),
		"epic diff":       refusal(e.EpicDiffOf(ctx, lane, EpicDiffRequest{Session: "session:e"})),
		"epic amend list": refusal(e.ListAmendments(lane, AmendListRequest{Hub: hub})),
		"epic amend show": refusal(e.ShowAmendment(lane, hub, p.AmID)),
		"epic artifacts":  refusal(e.Artifacts(ctx, lane, "session:e", 0)),
		"hub inbox":       refusal(e.ReadHubInbox(ctx, lane, HubInboxRequest{Hub: hub, Limit: 10})),
		"stream panel":    e.Panel(ended, io.Discard, lane, "session:e", StreamTicks{}),
		// epic open and close, consult open, list, and close, and the commands
		// that resolve nothing of their own (trust, install, logs, hub add,
		// remove, and notify): the registry's gate, or their command, resolves
		// the Operator.
		"the Operator":       func() error { _, err := e.ResolveOperator(lane); return err }(),
		"the gate":           e.OperatorGate(lane, core.MemberSelfReads),
		"epic revive":        refusal(e.ReviveEpic(ctx, lane, ReviveRequest{Session: "session:e", Asked: "revive"})),
		"epic materialize":   refusal(e.Materialize(ctx, lane, MaterializeRequest{Session: "session:e", Into: into})),
		"epic amend":         refusal(e.ProposeAmendment(ctx, lane, AmendRequest{Session: "session:e", Asked: "more", OpID: "op-job"})),
		"epic amend approve": refusal(approve(e, lane, p, "yes")),
		"epic amend drop":    refusal(e.DropAmendment(ctx, lane, hub, p.AmID, false)),
		"hub send":           refusal(e.SendToLead(ctx, lane, HubSendRequest{Session: "session:e", Body: "hi"})),
		"hub reply":          refusal(e.SendToLead(ctx, lane, HubSendRequest{ReplyTo: 1, Body: "hi"})),
	} {
		if operatorReason(err) != GuardDelegated {
			t.Errorf("%s: %v, want guard_denied %s", name, err, GuardDelegated)
		}
	}
	if after := tree(t, e.Paths.Home); !reflect.DeepEqual(after, before) {
		t.Errorf("a refused run changed the state directory:\n%v\nwant\n%v", after, before)
	}
}

// Whatever lane an Epic's or a nested agent's command says it runs in, the
// marker buys it nothing and hides nothing: it is refused with and without
// ME_LANE, a misspelled one included. A run no agent of record makes (the
// user's program, a harness corex has no record of) is refused only for the
// marker, and a live personal agent's own record outranks it.
func TestOperatorRefusesAgentsWhateverTheLane(t *testing.T) {
	e := operatorWorld(t)
	put(t, e,
		seed{Handle: "claude-01", Kind: core.Claude, Role: core.PersonalRole, BlockID: "block:personal", SessionID: "session:hub", AgentPID: 701, AgentSessionID: "s-personal"},
		seed{Handle: "claude-02", Kind: core.Claude, Role: implementerRole, BlockID: "block:lead", SessionID: "session:epic", AgentPID: 702, AgentSessionID: "s-lead", Delegated: true},
		seed{Handle: "codex-03", Kind: core.Codex, Role: "reviewer", BlockID: "block:member", SessionID: "session:epic", AgentPID: 703, Delegated: true},
		seed{Handle: "codex-04", Kind: core.Codex, BlockID: "block:delegated", SessionID: "session:plain", AgentPID: 704, Delegated: true},
	)
	if err := e.Store.PutSessionPolicy(store.SessionPolicy{Kind: store.PolicyEpic, SessionID: "session:epic", Server: fakeServer, LeadRole: implementerRole, LeadHandle: "claude-02"}); err != nil {
		t.Fatal(err)
	}
	under := func(ps ...proc) []proc {
		return append(append([]proc{{PID: fakePID + 7001, Name: "corex"}}, ps...), proc{PID: 1, Name: "launchd"})
	}
	deep := make([]proc, maxAncestors)
	for i := range deep {
		deep[i] = proc{PID: fakePID + 10000 + i, Name: "sh"}
	}
	type caller struct {
		name      string
		env       map[string]string
		ancestors []proc
	}
	resolve := func(c caller, lane string) error {
		e := e
		e.Ancestors = func() ([]proc, error) { return c.ancestors, nil }
		getenv := func(k string) string {
			if k == LaneEnv {
				return lane
			}
			return c.env[k]
		}
		_, err := e.ResolveOperator(getenv)
		if gate := e.OperatorGate(getenv, core.NoSelfReads); (gate == nil) != (err == nil) {
			t.Errorf("%s: the gate says %v, the resolver %v", c.name, gate, err)
		}
		return err
	}

	for _, c := range []caller{
		{"a tree too deep to read", nil, deep},
		{"an Epic's lead's pane", map[string]string{"REX_BLOCK": "block:lead"}, under(proc{PID: 702})},
		{"an Epic's member's pane", map[string]string{"REX_BLOCK": "block:member"}, under(proc{PID: 703})},
		{"a delegated agent of no role", map[string]string{"REX_BLOCK": "block:delegated"}, under(proc{PID: 704})},
		{"the lead's tool shell", map[string]string{"CLAUDE_CODE_SESSION_ID": "s-lead"}, under(proc{PID: 702, Name: "claude"})},
		{"a process under the lead, its environment dropped", nil, under(proc{PID: fakePID + 7003, Name: "sh"}, proc{PID: 702, Name: "claude"})},
		{"a process under a member, its environment dropped", nil, under(proc{PID: fakePID + 7003, Name: "sh"}, proc{PID: 703, Name: "sh"})},
		{"a headless session in a member's pane", map[string]string{"CLAUDE_CODE_SESSION_ID": "headless", "REX_BLOCK": "block:member"}, under()},
	} {
		for _, lane := range []string{"", "delegated", "1"} {
			if err := resolve(c, lane); operatorReason(err) == "" {
				t.Errorf("%s (ME_LANE=%s): %v, want guard_denied", c.name, lane, err)
			}
		}
	}

	unrecorded := []caller{
		{"the user's program", nil, under(proc{PID: fakePID + 7002, Name: "me"})},
		{"a program in a pane no agent holds", map[string]string{"REX_BLOCK": "block:nobody"}, under()},
		{"a harness session no hook adopted", map[string]string{"CODEX_THREAD_ID": "headless"}, under()},
	}
	for _, k := range core.Kinds() {
		unrecorded = append(unrecorded, caller{"under an unrecorded " + string(k), nil, under(proc{PID: fakePID + 7003, Name: "sh"}, proc{PID: fakePID + 7004, Name: string(k)})})
	}
	for _, c := range unrecorded {
		if err := resolve(c, ""); err != nil {
			t.Errorf("%s: %v, want the Operator", c.name, err)
		}
		for _, lane := range []string{"delegated", "1"} {
			if err := resolve(c, lane); operatorReason(err) != GuardDelegated {
				t.Errorf("%s (ME_LANE=%s): %v, want guard_denied %s", c.name, lane, err, GuardDelegated)
			}
		}
	}

	personal := caller{"a personal agent", map[string]string{"REX_BLOCK": "block:personal"}, under(proc{PID: 701})}
	if err := resolve(personal, "delegated"); err != nil {
		t.Errorf("a personal agent that inherited ME_LANE: %v", err)
	}
}
