package app

import (
	"context"
	"crypto/sha256"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"testing"

	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/store"
)

// jobAncestors is the process tree of a LaunchAgent's `me work sync`.
func jobAncestors() ([]proc, error) {
	return []proc{{PID: fakePID + 7001, Name: "corex"}, {PID: fakePID + 7002, Name: "me"}, {PID: 1, Name: "launchd"}}, nil
}

// tree is every file under dir with its content's digest, or its type when it
// is no regular file: amq keeps a waker's socket in its agent's mailbox.
func tree(t *testing.T, dir string) map[string]string {
	t.Helper()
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

// The user's background job (ME_LANE=delegated, launchd above it) reads
// everything the user reads of a Hub's Epics, the same data, and every
// operation that writes, mails, or rings refuses it for its lane; neither
// changes a file (an inbox not read before:
// TestBackgroundJobInboxReadWritesOnlyItsBookkeeping).
func TestBackgroundJobReadsAsTheUserAndChangesNothing(t *testing.T) {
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
	job := paneEnv("", LaneEnv, LaneDelegated, "ME_HUB", hub)
	before := tree(t, e.Paths.Home)

	for name, read := range map[string]func(getenv func(string) string) (any, error){
		"epic list": func(g func(string) string) (any, error) {
			return e.ReadCockpitView(ctx, g, CockpitViewRequest{IncludeClosed: true})
		},
		"epic show": func(g func(string) string) (any, error) {
			return e.ReadCockpitView(ctx, g, CockpitViewRequest{Session: "session:e"})
		},
		"epic grant":      func(g func(string) string) (any, error) { return e.ReadGrantAsReader(g, "session:e") },
		"epic amend list": func(g func(string) string) (any, error) { return e.ListAmendments(g, AmendListRequest{Hub: hub}) },
		"epic amend show": func(g func(string) string) (any, error) { return e.ShowAmendment(g, hub, p.AmID) },
		"epic artifacts":  func(g func(string) string) (any, error) { return e.Artifacts(ctx, g, "session:e", 0) },
		"hub inbox": func(g func(string) string) (any, error) {
			return e.ReadHubInbox(ctx, g, HubInboxRequest{Hub: hub, Limit: 10})
		},
		"consult list": func(g func(string) string) (any, error) {
			rd, err := e.ResolveReader(g)
			if err != nil {
				return nil, err
			}
			list, _, err := e.ListConsults(ctx, rd, hub, true)
			return list, err
		},
	} {
		want, err := read(userEnv)
		if err != nil {
			t.Errorf("%s as the user: %v", name, err)
			continue
		}
		if got, err := read(job); err != nil || !reflect.DeepEqual(got, want) {
			t.Errorf("%s as the job: %+v %v, want the user's %+v", name, got, err, want)
		}
	}
	// This Epic holds no worktree slot: the job hears what the user hears.
	_, asUser := e.EpicDiffOf(ctx, userEnv, EpicDiffRequest{Session: "session:e"})
	if _, err := e.EpicDiffOf(ctx, job, EpicDiffRequest{Session: "session:e"}); err == nil || err.Error() != asUser.Error() {
		t.Errorf("epic diff as the job: %v, want the user's %v", err, asUser)
	}

	into := filepath.Join(t.TempDir(), "out")
	for name, err := range map[string]error{
		// epic open and close, consult open and close: their commands resolve
		// the Operator, then act as it.
		"the Operator": func() error { _, err := e.ResolveOperator(job); return err }(),
		"the gate":     e.OperatorGate(job),
		"epic revive": func() error {
			_, err := e.ReviveEpic(ctx, job, ReviveRequest{Session: "session:e", Asked: "revive"})
			return err
		}(),
		"epic materialize": func() error {
			_, err := e.Materialize(ctx, job, MaterializeRequest{Session: "session:e", Into: into})
			return err
		}(),
		"epic amend": func() error {
			_, err := e.ProposeAmendment(ctx, job, AmendRequest{Session: "session:e", Asked: "more", OpID: "op-job"})
			return err
		}(),
		"epic amend approve": func() error { _, err := approve(e, job, p, "yes"); return err }(),
		"epic amend drop":    func() error { _, err := e.DropAmendment(ctx, job, hub, p.AmID, false); return err }(),
		"hub send": func() error {
			_, err := e.SendToLead(ctx, job, HubSendRequest{Session: "session:e", Body: "hi"})
			return err
		}(),
		"hub reply": func() error { _, err := e.SendToLead(ctx, job, HubSendRequest{ReplyTo: 1, Body: "hi"}); return err }(),
	} {
		if operatorReason(err) != GuardDelegated {
			t.Errorf("%s as the job: %v, want guard_denied %s", name, err, GuardDelegated)
		}
	}
	if after := tree(t, e.Paths.Home); !reflect.DeepEqual(after, before) {
		t.Errorf("the job changed the state directory:\n%v\nwant\n%v", after, before)
	}
}

// A Reader is the Operator or the background job, and no agent: whatever an
// agent sets, it gets the Operator's own refusal, word for word.
func TestResolveReaderAdmitsNoAgent(t *testing.T) {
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
		deep[i] = proc{PID: 10000 + i, Name: "sh"}
	}
	type caller struct {
		name      string
		env       map[string]string
		ancestors []proc
	}
	resolve := func(c caller) (Reader, error, error) {
		e := e
		e.Ancestors = func() ([]proc, error) { return c.ancestors, nil }
		getenv := func(k string) string { return c.env[k] }
		rd, err := e.ResolveReader(getenv)
		if gate := e.ReaderGate(getenv, core.NoSelfReads); (gate == nil) != (err == nil) {
			t.Errorf("%s: the gate says %v, the resolver %v", c.name, gate, err)
		}
		_, opErr := e.ResolveOperator(getenv)
		return rd, err, opErr
	}

	for _, c := range []caller{
		{"a LaunchAgent's job", map[string]string{"ME_LANE": "delegated"}, under(proc{PID: fakePID + 7002, Name: "me"})},
		{"a job in a pane no agent holds", map[string]string{"ME_LANE": "delegated", "REX_BLOCK": "block:nobody"}, under()},
	} {
		if rd, err, opErr := resolve(c); err != nil || rd.Agent != nil || rd.Personal() || operatorReason(opErr) != GuardDelegated {
			t.Errorf("%s: %+v %v, as the Operator %v", c.name, rd, err, opErr)
		}
	}
	for _, c := range []caller{
		{"the user's shell", nil, under()},
		{"a Desktop app's agent", map[string]string{"CODEX_THREAD_ID": "desktop"}, under()},
		{"a personal agent with ME_LANE", map[string]string{"REX_BLOCK": "block:personal", "ME_LANE": "delegated"}, under(proc{PID: 701})},
	} {
		if _, err, opErr := resolve(c); err != nil || opErr != nil {
			t.Errorf("%s: %v, as the Operator %v", c.name, err, opErr)
		}
	}

	refused := []caller{
		{"a tree too deep to read", nil, deep},
		{"an Epic's lead's pane", map[string]string{"REX_BLOCK": "block:lead"}, under(proc{PID: 702})},
		{"an Epic's member's pane", map[string]string{"REX_BLOCK": "block:member"}, under(proc{PID: 703})},
		{"a delegated agent of no role", map[string]string{"REX_BLOCK": "block:delegated"}, under(proc{PID: 704})},
		{"the lead's tool shell", map[string]string{"CLAUDE_CODE_SESSION_ID": "s-lead"}, under(proc{PID: 702, Name: "claude"})},
		{"a process under the lead, its environment dropped", nil, under(proc{PID: fakePID + 7003, Name: "sh"}, proc{PID: 702, Name: "claude"})},
		{"a process under a member, its environment dropped", nil, under(proc{PID: fakePID + 7003, Name: "sh"}, proc{PID: 703, Name: "sh"})},
		{"a harness session no hook adopted", map[string]string{"CODEX_THREAD_ID": "headless"}, under()},
		{"a headless session in a member's pane", map[string]string{"CLAUDE_CODE_SESSION_ID": "headless", "REX_BLOCK": "block:member"}, under()},
	}
	for _, k := range core.Kinds() {
		refused = append(refused, caller{"under an unrecorded " + string(k), nil, under(proc{PID: fakePID + 7003, Name: "sh"}, proc{PID: fakePID + 7004, Name: string(k)})})
	}
	for _, c := range refused {
		// Each sets the job's marker, and tries a misspelled one.
		for _, lane := range []string{"delegated", "1"} {
			env := map[string]string{"ME_LANE": lane}
			for k, v := range c.env {
				env[k] = v
			}
			_, err, opErr := resolve(caller{c.name, env, c.ancestors})
			if operatorReason(err) == "" || opErr == nil || err.Error() != opErr.Error() {
				t.Errorf("%s (ME_LANE=%s): %v, want the Operator's refusal %v", c.name, lane, err, opErr)
			}
		}
	}
}

// A consult's process is no background job, before or after its adoption.
func TestResolveReaderRefusesAConsult(t *testing.T) {
	e, _, _, personal := consultWorld(t)
	res := openConsult(t, e, personal, "fenced")
	pid := orphan(t)
	if err := e.bindConsultProcess(context.Background(), res.Receipt(), pid); err != nil {
		t.Fatal(err)
	}
	e.Ancestors = func() ([]proc, error) {
		return []proc{{PID: os.Getpid(), Name: "corex"}, {PID: pid}, {PID: 1, Name: "launchd"}}, nil
	}
	job := paneEnv("", LaneEnv, LaneDelegated)
	if _, err := e.ResolveReader(job); operatorReason(err) != GuardConsult {
		t.Errorf("a consult's process with the job's lane: %v", err)
	}
	if err := e.ReaderGate(job, core.MemberSelfReads); operatorReason(err) != GuardConsult {
		t.Errorf("the gate: %v", err)
	}
}

// Reading a Hub inbox may write the inbox's own bookkeeping, for the
// background job as for the user, and nothing else: a first read settles the
// store id, one that finds no index over a long log makes it, and the log
// itself keeps its bytes.
func TestBackgroundJobInboxReadWritesOnlyItsBookkeeping(t *testing.T) {
	e, _, _ := amendWorld(t)
	e.Ancestors = jobAncestors
	ctx, job := context.Background(), paneEnv("", LaneEnv, LaneDelegated)
	hub, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	// changed reads the inbox and names the files that differ after it.
	changed := func(entries int) []string {
		t.Helper()
		before := tree(t, e.Paths.Home)
		p, err := e.ReadHubInbox(ctx, job, HubInboxRequest{Hub: hub, Limit: 100})
		if err != nil || p.StoreID == "" || len(p.Items) != entries {
			t.Fatalf("the job's read: %d entries of store %q (%v), want %d", len(p.Items), p.StoreID, err, entries)
		}
		var out []string
		after := tree(t, e.Paths.Home)
		for path, sum := range after {
			if before[path] != sum {
				out = append(out, filepath.Base(filepath.Dir(filepath.Dir(path)))+"/"+filepath.Base(path))
			}
		}
		for path := range before {
			if _, ok := after[path]; !ok {
				t.Errorf("the read removed %s", path)
			}
		}
		slices.Sort(out)
		return out
	}
	if got, want := changed(0), []string{"hub-inbox/hub.json", "hub-inbox/inbox.jsonl", "hub-inbox/inbox.lock"}; !slices.Equal(got, want) {
		t.Errorf("a first read wrote %q, want %q", got, want)
	}
	if got := changed(0); len(got) != 0 {
		t.Errorf("a second read wrote %q", got)
	}
	const entries = 40 // past the lag a read indexes
	for i := range entries {
		if _, _, err := e.Store.AppendHubInbox(ctx, hub, store.HubInboxEntry{Epic: "session:e", Kind: store.InboxAttention, By: "claude-01", DedupeKey: fmt.Sprint("n", i)}, e.Now()); err != nil {
			t.Fatal(err)
		}
	}
	indexes, err := filepath.Glob(filepath.Join(e.Paths.Extensions(), "hub-inbox", "*", "inbox.[ik]*"))
	if err != nil || len(indexes) == 0 {
		t.Fatalf("no index to drop: %v", err)
	}
	for _, p := range indexes {
		if err := os.Remove(p); err != nil {
			t.Fatal(err)
		}
	}
	if got, want := changed(entries), []string{"hub-inbox/inbox.idx", "hub-inbox/inbox.keys"}; !slices.Equal(got, want) {
		t.Errorf("a read with no index wrote %q, want %q", got, want)
	}
}
