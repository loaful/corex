package app

import (
	"context"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/loaful/corex/internal/amq"
	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/store"
)

// bellRow is one row of the spec's policy table (§2), written out
// independently of hubBell.
type bellRow struct {
	kind, subject, state string
	ring, known          bool
}

var bellTable = []bellRow{
	{store.InboxHandBack, "", "", true, true},
	{store.InboxAttention, "waiting_on_the_human", "", true, true},
	{store.InboxAttention, "lead_departed", "", true, true},
	{store.InboxAttention, "lead_flag_blocked", "", true, true},
	{store.InboxAttention, "lead_flag_stalled", "", true, true},
	{store.InboxAttention, "lead_flag_in_pane_reply", "", true, true},
	{store.InboxAttention, "lead_stalled", "", true, true},
	{store.InboxAttention, "lead_turn_error", "", true, true},
	{store.InboxAttention, "lead_turn_limit", "", true, true},
	{store.InboxAttention, "epic_stands_still", "", true, true},
	{store.InboxAttention, "stop_thrash", "", true, true},
	{store.InboxAttention, "lead_question", "", true, true},
	{store.InboxAttention, "lead_answer", "", true, true},
	{store.InboxAttention, "guard_denied", "", false, true},
	{store.InboxAttention, "epic_stopped", "", false, true},
	{store.InboxAmendment, "am-1 proposed", "proposed", true, true},
	{store.InboxAmendment, "am-1 approved", "approved", false, true},
	{store.InboxAmendment, "am-1 void", "void", false, true},
	{store.InboxAmendment, "am-1 dropped", "dropped", false, true},
	{store.InboxOperator, "", "", false, true},
	{store.InboxNotice, "inbox:42", "", true, true},
	{store.InboxMessage, "a first line", "", true, true},
	// Older versions' rows and anything unnamed stay silent, reported.
	{"narrator", "", "", false, false},
	{"reply", "", "", false, false},
	{"", "", "", false, false},
	{store.InboxAttention, "lead_flag_bogus", "", false, false},
	{store.InboxAttention, "lead_flag_", "", false, false},
	{store.InboxAttention, "watcher_stopped", "", false, false},
	{store.InboxAttention, "something_new", "", false, false},
	{store.InboxAmendment, "am-1 withdrawn", "withdrawn", false, false},
}

func TestHubBellPolicyTable(t *testing.T) {
	for _, r := range bellTable {
		b, known := hubBell(r.kind, r.subject, r.state)
		if (b == bellRing) != r.ring || known != r.known {
			t.Errorf("hubBell(%q, %q, %q) = ring %v known %v, want ring %v known %v", r.kind, r.subject, r.state, b == bellRing, known, r.ring, r.known)
		}
	}
}

// constsOf is the string constants of the Go file path whose names start
// with prefix, by name.
func constsOf(t *testing.T, path, prefix string) map[string]string {
	t.Helper()
	f, err := parser.ParseFile(token.NewFileSet(), path, nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]string{}
	for _, d := range f.Decls {
		g, ok := d.(*ast.GenDecl)
		if !ok || g.Tok != token.CONST {
			continue
		}
		for _, spec := range g.Specs {
			vs := spec.(*ast.ValueSpec)
			for i, n := range vs.Names {
				if !strings.HasPrefix(n.Name, prefix) || i >= len(vs.Values) {
					continue
				}
				if lit, ok := vs.Values[i].(*ast.BasicLit); ok && lit.Kind == token.STRING {
					v, err := strconv.Unquote(lit.Value)
					if err != nil {
						t.Fatal(err)
					}
					out[n.Name] = v
				}
			}
		}
	}
	return out
}

// Every attention subject, Inbox kind, and amendment state the code
// declares is one the bell knows, so a new one cannot ring or stay silent
// by default: adding one fails here until hubBell and bellTable name it.
func TestHubBellKnowsEveryDeclaredKindSubjectAndState(t *testing.T) {
	inTable := func(kind, subject, state string) bool {
		for _, r := range bellTable {
			if r.kind == kind && r.subject == subject && r.state == state && r.known {
				return true
			}
		}
		return false
	}
	subjects := constsOf(t, "hubinbox.go", "attention")
	if len(subjects) < 9 {
		t.Fatalf("found %d attention constants: %v", len(subjects), subjects)
	}
	for name, subject := range subjects {
		if name == "attentionLeadFlagPfx" {
			for _, reason := range AttentionReasons {
				if _, known := hubBell(store.InboxAttention, subject+reason, ""); !known || !inTable(store.InboxAttention, subject+reason, "") {
					t.Errorf("lead flag %s%s: known %v, in the table %v", subject, reason, known, inTable(store.InboxAttention, subject+reason, ""))
				}
			}
			continue
		}
		if _, known := hubBell(store.InboxAttention, subject, ""); !known || !inTable(store.InboxAttention, subject, "") {
			t.Errorf("%s (%q): known %v, in the table %v", name, subject, known, inTable(store.InboxAttention, subject, ""))
		}
	}
	kinds := constsOf(t, "../store/hubinbox.go", "Inbox")
	if len(kinds) != 6 {
		t.Fatalf("found Inbox kinds %v", kinds)
	}
	for name, kind := range kinds {
		found := false
		for _, r := range bellTable {
			found = found || r.kind == kind && r.known
		}
		if !found {
			t.Errorf("%s (%q) has no known row", name, kind)
		}
	}
	states := constsOf(t, "../store/revision.go", "Amend")
	if len(states) != 4 {
		t.Fatalf("found amendment states %v", states)
	}
	for name, state := range states {
		if _, known := hubBell(store.InboxAmendment, "am-1 "+state, state); !known || !inTable(store.InboxAmendment, "am-1 "+state, state) {
			t.Errorf("%s (%q): known %v", name, state, known)
		}
	}
}

// Every row of the table rings as it says through the immediate ring and
// its replay: once for Bell, never for Silent; a notice, which is of no Epic,
// rings nobody and is shown on the desktop once. An amendment proposal rings
// unless the stored, digest-verified proposal is a personal agent's; one it
// cannot read or verify rings, reported.
func TestHubBellRowsThroughTheRingAndItsReplay(t *testing.T) {
	ctx := context.Background()
	for i, r := range bellTable {
		if r.kind == "" {
			continue // the store keeps no entry without a kind
		}
		t.Run(r.kind+"/"+r.subject, func(t *testing.T) {
			e, key, hub, diag := ownerWorld(t, "claude-09")
			x := store.HubInboxEntry{Epic: key.SessionID, HubKey: core.NewHubKey(fakeServer, hub), Kind: r.kind, Subject: r.subject, AmendState: r.state,
				By: "codex-01", Body: "row " + strconv.Itoa(i), DedupeKey: "bell-row:" + strconv.Itoa(i)}
			if r.kind == store.InboxAmendment {
				x.AmendID = "am-1"
				putProposal(t, e, key.SessionID, hub, core.GrantRoleUser, true)
			}
			want, shown, wantShown := 0, onDesktop(&e), 0
			if r.ring {
				want = 1
			}
			if r.kind == store.InboxNotice {
				x.Epic, x.By, want, wantShown = "", "", 0, 1
			}
			if r.kind == store.InboxMessage {
				asked, _, err := e.Store.AppendHubInbox(ctx, hub, store.HubInboxEntry{HubKey: noticeHub(hub), Kind: r.kind, By: "claude-09", DedupeKey: "asked"}, e.Now())
				if err != nil {
					t.Fatal(err)
				}
				x.Epic, x.To, x.InReplyTo = "", "claude-09", asked.Seq
			}
			kept, _, err := e.Store.AppendHubInbox(ctx, hub, x, e.Now())
			if err != nil {
				t.Fatal(err)
			}
			for range 2 {
				e.ringHub(ctx, kept)
				if got := hubRings(t, e, "claude-09") + hubRings(t, e, "claude-05"); got != want {
					t.Fatalf("%d rings, want %d", got, want)
				}
				if len(*shown) != wantShown {
					t.Fatalf("shown %q, want %d", *shown, wantShown)
				}
			}
			if reported := strings.Contains(diag.String(), "no kind the Hub's bell knows"); reported == r.known {
				t.Errorf("reported %v for a row known %v:\n%s", reported, r.known, diag)
			}
		})
	}
	for _, c := range []struct {
		name     string
		role     string
		sealed   bool
		stored   bool
		rings    int
		reported string
	}{
		{"a personal agent's own proposal", core.GrantRolePersonal, true, true, 0, ""},
		{"an interactive harness's proposal", core.GrantRoleInteractive, true, true, 1, ""},
		{"the user's proposal", core.GrantRoleUser, true, true, 1, ""},
		{"a proposal not stored", core.GrantRolePersonal, true, false, 1, "is not stored"},
		{"a proposal whose digest fails", core.GrantRolePersonal, false, true, 1, "does not verify"},
	} {
		t.Run(c.name, func(t *testing.T) {
			e, key, hub, diag := ownerWorld(t, "claude-09")
			if c.stored {
				putProposal(t, e, key.SessionID, hub, c.role, c.sealed)
			}
			kept, _, err := e.Store.AppendHubInbox(ctx, hub, store.HubInboxEntry{Epic: key.SessionID, HubKey: core.NewHubKey(fakeServer, hub), Kind: store.InboxAmendment,
				Subject: "am-1 proposed", AmendID: "am-1", AmendState: store.AmendProposed, By: "claude-09", DedupeKey: "amendment:" + key.SessionID + ":am-1:proposed"}, e.Now())
			if err != nil {
				t.Fatal(err)
			}
			e.ringHub(ctx, kept)
			e.ringHub(ctx, kept)
			if got := hubRings(t, e, "claude-09") + hubRings(t, e, "claude-05"); got != c.rings {
				t.Errorf("%d rings, want %d\n%s", got, c.rings, diag)
			}
			if c.reported != "" && !strings.Contains(diag.String(), c.reported) {
				t.Errorf("no %q reported:\n%s", c.reported, diag)
			}
		})
	}
}

// putProposal stores am-1 of session through hub as proposed by role,
// sealed (its digest set) or with a digest that does not verify.
func putProposal(t *testing.T, e Env, session, hub, role string, sealed bool) {
	t.Helper()
	a := store.Amendment{AmID: "am-1", SessionID: session, HubDir: hub, BaseRevision: 1, ProposedBy: "claude-09", ProposedRole: role,
		ProposedAt: e.Now(), OpID: "op-1", Words: "merge it", Releases: []store.Release{}}.Sealed()
	if !sealed {
		a.ProposalSHA256 = strings.Repeat("0", 64)
	}
	if err := e.Store.PutAmendment(a, nil); err != nil {
		t.Fatal(err)
	}
}

// A hand-back stored while the Epic's lifecycle could not be written is
// backfilled into the Hub's inbox when the next one is recorded, and both
// ring: the earlier report is news the Operator has not heard either.
func TestBackfilledHandBackRings(t *testing.T) {
	e, key, hub, diag := ownerWorld(t, "claude-09")
	ctx := context.Background()
	lifecycle := filepath.Join(e.Paths.SessionDir(key.SessionID), "lifecycle.json")
	if err := os.Remove(lifecycle); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(lifecycle, 0o700); err != nil {
		t.Fatal(err)
	}
	if _, _, err := e.RecordHandBackWith(ctx, Location{Block: "block:o"}, HandBackRequest{Body: "first report"}); err == nil || !strings.Contains(err.Error(), "the hand-back is stored") {
		t.Fatalf("first, lifecycle unwritable: %v", err)
	}
	wantRings(t, e, diag, 0, 0)
	if err := os.Remove(lifecycle); err != nil {
		t.Fatal(err)
	}
	if err := e.Store.PutEpicLifecycle(store.EpicLifecycle{SessionID: key.SessionID, Server: key.Server, Hub: core.NewHubKey(fakeServer, hub), PersonalHandle: "claude-09", State: store.EpicOpened}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := e.RecordHandBackWith(ctx, Location{Block: "block:o"}, HandBackRequest{Body: "updated report"}); err != nil {
		t.Fatal(err)
	}
	if x, err := e.Store.HubInbox(hub); err != nil || len(x) != 2 {
		t.Fatalf("Hub inbox: %+v %v", x, err)
	}
	wantRings(t, e, diag, 2, 0)
}

// killFirstPost delivers its first post and then fails as a killed amq
// would (deliveredThenKilled); later posts go through.
type killFirstPost struct {
	Queue
	n *int
}

func (q killFirstPost) Post(ctx context.Context, root, verb string, args ...string) (amq.Sent, []byte, error) {
	if *q.n++; *q.n == 1 {
		return deliveredThenKilled{q.Queue}.Post(ctx, root, verb, args...)
	}
	return q.Queue.Post(ctx, root, verb, args...)
}

// A retry of the report whose lifecycle write failed backfills and keeps
// one entry: it is rung once, even when that ring's amq delivered and then
// failed, leaving no record to dedupe a second ring.
func TestHandBackRetryRingsItsBackfilledEntryOnce(t *testing.T) {
	e, key, hub, diag := ownerWorld(t, "claude-09")
	ctx := context.Background()
	lifecycle := filepath.Join(e.Paths.SessionDir(key.SessionID), "lifecycle.json")
	if err := os.Remove(lifecycle); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(lifecycle, 0o700); err != nil {
		t.Fatal(err)
	}
	if _, _, err := e.RecordHandBackWith(ctx, Location{Block: "block:o"}, HandBackRequest{Body: "the report"}); err == nil {
		t.Fatal("the first record wrote an unwritable lifecycle")
	}
	if err := os.Remove(lifecycle); err != nil {
		t.Fatal(err)
	}
	if err := e.Store.PutEpicLifecycle(store.EpicLifecycle{SessionID: key.SessionID, Server: key.Server, Hub: core.NewHubKey(fakeServer, hub), PersonalHandle: "claude-09", State: store.EpicOpened}); err != nil {
		t.Fatal(err)
	}
	posts := 0
	e.AMQ = killFirstPost{e.AMQ, &posts}
	if _, _, err := e.RecordHandBackWith(ctx, Location{Block: "block:o"}, HandBackRequest{Body: "the report"}); err != nil {
		t.Fatal(err)
	}
	if x, err := e.Store.HubInbox(hub); err != nil || len(x) != 1 {
		t.Fatalf("Hub inbox: %+v %v", x, err)
	}
	// The killed post's copy is written as compact JSON.
	got := 0
	for _, h := range []core.Handle{"claude-09", "claude-05"} {
		for _, m := range unreadMail(t, e, h) {
			if strings.Contains(m, "notify hub:1") {
				got++
			}
		}
	}
	if got != 1 || posts != 1 {
		t.Fatalf("%d rings from %d posts, want 1 from 1\n%s", got, posts, diag)
	}
}
