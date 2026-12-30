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
	"sync"
	"testing"
	"time"

	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/fault"
	"github.com/loaful/corex/internal/fsutil"
	"github.com/loaful/corex/internal/store"
)

// whole is a report that says all of in.
func whole(in store.ProgressInput) store.ProgressChange {
	c := store.ProgressChange{PlanComplete: &in.PlanComplete}
	if in.GoalID != "" {
		c.GoalID = &in.GoalID
	}
	for _, s := range in.Slices {
		c.Slices = append(c.Slices, store.SliceChange{ID: s.ID, Stage: &s.Stage, Title: &s.Title, Branch: &s.Branch, Note: &s.Note})
	}
	return c
}

func TestRefreshSessionViewProgressLifecycle(t *testing.T) {
	e := viewWorld(t)
	noOpenObligations(e)
	ctx := context.Background()
	now := time.Date(2026, 11, 27, 2, 0, 0, 0, time.UTC)
	e.Now = func() time.Time { return now }

	lead := Location{Block: "block:claude-01"}
	worker := Location{Block: "block:claude-02"}
	reviewer := Location{Block: "block:codex-03"}
	personal := Location{Block: "block:pi-05"}

	in1 := store.ProgressInput{
		GoalID:       "goal-01",
		PlanComplete: false,
		Slices: []store.SliceProgress{
			{ID: "S1", Title: "Core model", Stage: store.StageImplementing, Branch: "feat/s1-core"},
		},
	}

	// Only the session's live lead may mutate or dry-run view progress.
	for _, loc := range []Location{worker, reviewer, personal} {
		for _, dry := range []bool{false, true} {
			if _, err := e.RecordProgress(ctx, loc, ProgressReport{Change: whole(in1), DryRun: dry}); !errors.Is(err, ErrRefused) {
				t.Errorf("loc=%v dry=%v: err=%v, want ErrRefused", loc, dry, err)
			}
		}
	}
	if _, ok, _ := e.Store.ReadView("session:a"); ok {
		t.Fatal("refused non-lead refresh wrote view.json")
	}

	// Invalid progress is rejected as invalid_input before any write.
	bad := store.ProgressInput{
		PlanComplete: true,
		Slices:       []store.SliceProgress{{ID: "S1", Title: "bad\x07title", Stage: store.StageQueued}},
	}
	if _, err := e.RecordProgress(ctx, lead, ProgressReport{Change: whole(bad)}); err == nil {
		t.Fatal("invalid progress was accepted")
	} else if f, ok := fault.As(err); !ok || f.Code != fault.InvalidInput {
		t.Fatalf("invalid progress error: %v, want invalid_input", err)
	}

	// 1. Initial write with plan_complete=false -> percent is nil, revision=1.
	r1, err := e.RecordProgress(ctx, lead, ProgressReport{Summary: "S1 started", Change: whole(in1)})
	if err != nil {
		t.Fatalf("initial refresh: %v", err)
	}
	if r1.Schema != ViewSchema || r1.DryRun || r1.Narrative == nil || r1.Narrative.Text != "S1 started" {
		t.Fatalf("r1 header: %+v", r1)
	}
	if r1.Progress == nil || r1.Progress.Revision != 1 || r1.Progress.Percent != nil || r1.Progress.TotalSlices != 1 || !r1.Progress.UpdatedAt.Equal(now) {
		t.Fatalf("r1 progress: %+v", r1.Progress)
	}
	// Locking view writes must leave only the session policy, view, and EpicState
	// record/lock on disk, with no separate views lock directory.
	ents, err := os.ReadDir(e.Paths.SessionDir("session:a"))
	var names []string
	for _, ent := range ents {
		names = append(names, ent.Name())
	}
	if err != nil || !slices.Equal(names, []string{"policy.json", "state.json", "state.lock", "view.json"}) {
		t.Fatalf("unexpected files in session dir after refresh: %v %v", names, err)
	}
	if _, err := os.Stat(filepath.Join(e.Paths.Home, "views")); err == nil {
		t.Fatal("refresh created an extra views lock directory on disk")
	}

	// 2. Idempotent replay at a later time keeps revision and updated_at.
	now = now.Add(5 * time.Minute)
	r2, err := e.RecordProgress(ctx, lead, ProgressReport{Change: whole(in1)})
	if err != nil {
		t.Fatalf("idempotent replay: %v", err)
	}
	if r2.Progress == nil || r2.Progress.Revision != 1 || !r2.Progress.UpdatedAt.Equal(r1.Progress.UpdatedAt) {
		t.Fatalf("idempotent replay changed metadata: r1=%+v r2=%+v", r1.Progress, r2.Progress)
	}
	if r2.Narrative == nil || r2.Narrative.Text != "S1 started" {
		t.Fatalf("replay dropped narrative: %+v", r2.Narrative)
	}

	// 3. Summary-only refresh preserves previous progress unchanged.
	now = now.Add(5 * time.Minute)
	r3, err := e.RecordProgress(ctx, lead, ProgressReport{Summary: "still working"})
	if err != nil {
		t.Fatalf("summary-only refresh: %v", err)
	}
	if r3.Narrative == nil || r3.Narrative.Text != "still working" || r3.Progress == nil || r3.Progress.Revision != 1 || len(r3.Progress.Slices) != 1 {
		t.Fatalf("summary-only refresh did not preserve progress: %+v", r3)
	}

	// 4. Dry-run previews derived progress without writing anything to disk.
	now = now.Add(5 * time.Minute)
	in2 := store.ProgressInput{
		GoalID:       "goal-01",
		PlanComplete: true,
		Slices: []store.SliceProgress{
			{ID: "S1", Title: "Core model", Stage: store.StageDone, Branch: "feat/s1-core"},
			{ID: "S2", Title: "CLI list", Stage: store.StageReview, Branch: "feat/s2-list"},
		},
	}
	before := settledState(t, e)
	dryRes, err := e.RecordProgress(ctx, lead, ProgressReport{Summary: "S1 done, S2 in review", Change: whole(in2), DryRun: true})
	if err != nil {
		t.Fatalf("dry-run refresh: %v", err)
	}
	if !dryRes.DryRun || dryRes.Progress == nil || dryRes.Progress.Revision != 2 || dryRes.Progress.Percent == nil || *dryRes.Progress.Percent != 88 {
		t.Fatalf("dry-run preview wrong: %+v", dryRes.Progress)
	}
	sameState(t, "epic progress --dry-run", before, stateFiles(t, e))

	// 5. Real write persists derived progress (100+75)/2 = 87.5 -> 88.
	r4, err := e.RecordProgress(ctx, lead, ProgressReport{Summary: "S1 done, S2 in review", Change: whole(in2)})
	if err != nil {
		t.Fatalf("real write: %v", err)
	}
	if r4.Progress == nil || r4.Progress.Revision != 2 || r4.Progress.Percent == nil || *r4.Progress.Percent != 88 || r4.Progress.DoneSlices != 1 || r4.Progress.TotalSlices != 2 {
		t.Fatalf("r4 progress: %+v", r4.Progress)
	}

	// 6. Revive's internal refreshView preserves both Narrative and Progress.
	now = now.Add(5 * time.Minute)
	rRevive, err := e.refreshView(ctx, core.SessionKey{Server: fakeServer, SessionID: "session:a"}, ProgressReport{})
	if err != nil {
		t.Fatalf("revive refresh: %v", err)
	}
	if rRevive.Progress == nil || rRevive.Progress.Revision != 2 || len(rRevive.Progress.Slices) != 2 || rRevive.Narrative == nil || rRevive.Narrative.Text != "S1 done, S2 in review" {
		t.Fatalf("revive refresh lost narrative or progress: %+v", rRevive)
	}

	// 7. Clear-progress dry-run previews nil without mutating disk.
	beforeClear := settledState(t, e)
	clearDry, err := e.RecordProgress(ctx, lead, ProgressReport{Clear: true, DryRun: true})
	if err != nil || !clearDry.DryRun || clearDry.Progress != nil {
		t.Fatalf("clear dry-run: %+v %v", clearDry, err)
	}
	sameState(t, "epic progress --clear --dry-run", beforeClear, stateFiles(t, e))

	// 8. Real clear-progress sets Progress to nil and omits "progress" from view.json (schema v1 compat).
	rCleared, err := e.RecordProgress(ctx, lead, ProgressReport{Clear: true})
	if err != nil || rCleared.Progress != nil {
		t.Fatalf("clear-progress: %+v %v", rCleared.Progress, err)
	}
	rawView, ok, err := e.Store.ReadView("session:a")
	if err != nil || !ok {
		t.Fatalf("read view.json: ok=%v err=%v", ok, err)
	}
	if strings.Contains(string(rawView), `"progress"`) {
		t.Errorf("cleared view.json should omit progress: %s", rawView)
	}
	var decoded SessionView
	if err := json.Unmarshal(rawView, &decoded); err != nil || decoded.Schema != ViewSchema || decoded.Progress != nil {
		t.Fatalf("decoded cleared view: %+v %v", decoded, err)
	}

	// 9. Second clear-progress is idempotent.
	if rCleared2, err := e.RecordProgress(ctx, lead, ProgressReport{Clear: true}); err != nil || rCleared2.Progress != nil {
		t.Fatalf("idempotent second clear: %+v %v", rCleared2.Progress, err)
	}
}

// Concurrent refreshes of the same session serialize their view.json
// read-derive-write section so every distinct update gets a unique,
// monotonically increasing revision and the final stored revision never
// moves backward.
func TestRefreshSessionViewProgressConcurrentRevisionsMonotonic(t *testing.T) {
	e := viewWorld(t)
	noOpenObligations(e)
	ctx := context.Background()
	lead := Location{Block: "block:claude-01"}

	seed := store.ProgressInput{
		PlanComplete: true,
		Slices:       []store.SliceProgress{{ID: "S1", Title: "seed", Stage: store.StageQueued}},
	}
	if r, err := e.RecordProgress(ctx, lead, ProgressReport{Change: whole(seed)}); err != nil || r.Progress == nil || r.Progress.Revision != 1 {
		t.Fatalf("seed refresh: %+v %v", r.Progress, err)
	}

	const n = 20
	revs := make([]int, n)
	errs := make([]error, n)
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := range n {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-start
			in := store.ProgressInput{
				PlanComplete: true,
				Slices:       []store.SliceProgress{{ID: "S1", Title: fmt.Sprintf("update-%02d", idx), Stage: store.StageImplementing}},
			}
			r, err := e.RecordProgress(ctx, lead, ProgressReport{Change: whole(in)})
			errs[idx] = err
			if err == nil && r.Progress != nil {
				revs[idx] = r.Progress.Revision
			}
		}(i)
	}
	close(start)
	wg.Wait()

	seen := make(map[int]bool, n)
	for i := range n {
		if errs[i] != nil {
			t.Fatalf("worker %d failed: %v", i, errs[i])
		}
		if revs[i] < 2 || revs[i] > n+1 {
			t.Fatalf("worker %d got out-of-range revision %d", i, revs[i])
		}
		if seen[revs[i]] {
			t.Fatalf("duplicate revision %d across concurrent refreshes: %v", revs[i], revs)
		}
		seen[revs[i]] = true
	}

	raw, ok, err := e.Store.ReadView("session:a")
	if err != nil || !ok {
		t.Fatalf("read final view: ok=%v err=%v", ok, err)
	}
	var final SessionView
	if err := json.Unmarshal(raw, &final); err != nil {
		t.Fatal(err)
	}
	if final.Progress == nil || final.Progress.Revision != n+1 {
		t.Fatalf("final stored revision = %+v, want %d", final.Progress, n+1)
	}
}

// epic list projects goal_path, narrative, and progress (null when unrecorded)
// onto CockpitEpic without N+1 fan-out; --include-closed scans existing closed
// lifecycle.json + archived view.json within --closed-within while respecting
// Hub and --personal boundaries and writing zero files to disk.
func TestCockpitEpicListProgressAndIncludeClosed(t *testing.T) {
	e, hubA := cockpitWorld(t)
	ctx := context.Background()
	now := time.Date(2026, 11, 27, 12, 0, 0, 0, time.UTC)
	e.Now = func() time.Time { return now }

	// Give session:a a goal grant and recorded progress (65%).
	if _, err := e.Store.PutGrant(store.Grant{
		SessionID:      "session:a",
		RelayedBy:      "pi-05",
		RelayedAt:      now.Add(-2 * time.Hour),
		Contract:       "/tmp/goals/01-auth.md",
		ContractSHA256: "deadbeef",
	}); err != nil {
		t.Fatal(err)
	}
	inA := store.ProgressInput{
		GoalID:       "goal-01",
		PlanComplete: true,
		Slices: []store.SliceProgress{
			{ID: "S1", Title: "Token model", Stage: store.StageDone},
			{ID: "S2", Title: "Refresh hook", Stage: store.StageImplementing},
		},
	}
	if _, err := e.RecordProgress(ctx, Location{Block: "block:claude-01"}, ProgressReport{Summary: "S1 done, S2 implementing", Change: whole(inA)}); err != nil {
		t.Fatal(err)
	}

	// Seed closed Epics in Hub A (2h ago, 48h ago), Hub B (1h ago), and unlinked (1h ago).
	hubAResolved, err := fsutil.ResolvePath(hubA)
	if err != nil {
		t.Fatal(err)
	}
	hubB := t.TempDir()
	hubBResolved, err := fsutil.ResolvePath(hubB)
	if err != nil {
		t.Fatal(err)
	}
	hubAKey := core.NewHubKey(fakeServer, hubAResolved)
	hubBKey := core.NewHubKey(fakeServer, hubBResolved)
	// Record session:p's Hub policy so pi-05 matches Hub A links strictly too.
	if err := e.Store.PutSessionPolicy(store.SessionPolicy{Kind: store.PolicyHub, SessionID: "session:p", Server: fakeServer, HubKey: hubAKey}); err != nil {
		t.Fatal(err)
	}

	closed2h := now.Add(-2 * time.Hour)
	closed48h := now.Add(-48 * time.Hour)
	closed1h := now.Add(-1 * time.Hour)
	for _, lc := range []store.EpicLifecycle{
		{
			SessionID: "session:closed-recent", Server: fakeServer, Hub: hubAKey, Name: "shipped-today", Dir: "/repo/x", PersonalHandle: "pi-05", PersonalSessionID: "session:p", State: store.EpicClosed, ClosedAt: &closed2h, UpdatedAt: closed2h,
			ClosedLinks: []core.Link{{Hub: hubAKey, Personal: core.SessionKey{Server: fakeServer, SessionID: "session:p"}, PreferredPersonal: "pi-05", Epic: core.SessionKey{Server: fakeServer, SessionID: "session:closed-recent"}}},
		},
		{
			SessionID: "session:closed-old", Server: fakeServer, Hub: hubAKey, Name: "shipped-2d-ago", Dir: "/repo/x", PersonalHandle: "pi-05", PersonalSessionID: "session:p", State: store.EpicClosed, ClosedAt: &closed48h, UpdatedAt: closed48h,
			ClosedLinks: []core.Link{{Hub: hubAKey, Personal: core.SessionKey{Server: fakeServer, SessionID: "session:p"}, PreferredPersonal: "pi-05", Epic: core.SessionKey{Server: fakeServer, SessionID: "session:closed-old"}}},
		},
		{
			SessionID: "session:closed-other-hub", Server: fakeServer, Hub: hubBKey, Name: "other-hub", Dir: "/repo/y", PersonalHandle: "pi-06", PersonalSessionID: "session:q", State: store.EpicClosed, ClosedAt: &closed1h, UpdatedAt: closed1h,
			ClosedLinks: []core.Link{{Hub: hubBKey, Personal: core.SessionKey{Server: fakeServer, SessionID: "session:q"}, PreferredPersonal: "pi-06", Epic: core.SessionKey{Server: fakeServer, SessionID: "session:closed-other-hub"}}},
		},
		{SessionID: "session:closed-unlinked", Server: fakeServer, Name: "orphan", State: store.EpicClosed, ClosedAt: &closed1h, UpdatedAt: closed1h},
	} {
		if err := e.Store.PutEpicLifecycle(lc); err != nil {
			t.Fatal(err)
		}
	}
	pct100 := 100
	if err := e.Store.PutView("session:closed-recent", SessionView{
		Schema:    ViewSchema,
		Session:   ViewSession{Server: fakeServer, SessionID: "session:closed-recent", Epic: "shipped-today"},
		Narrative: &ViewNarrative{Text: "All 2 slices landed", At: closed2h},
		GoalPath:  "/tmp/goals/00-shipped.md",
		Progress: &store.EpicProgress{
			PlanComplete: true,
			Slices:       []store.SliceProgress{{ID: "S1", Title: "Done", Stage: store.StageDone}},
			TotalSlices:  1,
			DoneSlices:   1,
			Counts:       store.StageCounts{Done: 1},
			Percent:      &pct100,
			Revision:     3,
			UpdatedAt:    closed2h,
		},
	}); err != nil {
		t.Fatal(err)
	}

	before := settledState(t, e)

	// 1. Default epic list (IncludeClosed=false): live Epics only (session:a, session:b),
	// with session:a carrying progress=65, narrative, goal_path and session:b carrying explicit null progress.
	rawDefault, err := e.ReadCockpitView(ctx, cockpitEnv(nil), CockpitViewRequest{Hub: hubA})
	if err != nil {
		t.Fatalf("default epic list: %v", err)
	}
	var vDefault CockpitView
	if err := json.Unmarshal(rawDefault, &vDefault); err != nil {
		t.Fatal(err)
	}
	if len(vDefault.Epics) != 2 {
		t.Fatalf("default list returned %d epics, want 2: %+v", len(vDefault.Epics), vDefault.Epics)
	}
	var rawMap struct {
		Epics []map[string]any `json:"epics"`
	}
	if err := json.Unmarshal(rawDefault, &rawMap); err != nil {
		t.Fatal(err)
	}
	for _, ep := range vDefault.Epics {
		switch ep.SessionID {
		case "session:a":
			if ep.GoalPath != "/tmp/goals/01-auth.md" || ep.Narrative == nil || ep.Narrative.Text != "S1 done, S2 implementing" ||
				ep.Progress == nil || ep.Progress.Percent == nil || *ep.Progress.Percent != 65 || ep.Progress.DoneSlices != 1 || ep.Progress.TotalSlices != 2 {
				t.Errorf("session:a projection: %+v", ep)
			}
		case "session:b":
			if ep.Progress != nil {
				t.Errorf("session:b without progress got non-nil %+v", ep.Progress)
			}
		default:
			t.Errorf("unexpected epic in default list: %s", ep.SessionID)
		}
	}
	// Verify explicit `"progress": null` key on session:b in raw JSON (never fabricated 0%).
	foundNull := false
	for _, m := range rawMap.Epics {
		if m["session_id"] == "session:b" {
			val, present := m["progress"]
			if !present || val != nil {
				t.Errorf("session:b raw progress field present=%v val=%v, want explicit null", present, val)
			}
			foundNull = true
		}
	}
	if !foundNull {
		t.Fatal("session:b not found in raw JSON")
	}

	// 2. --closed-within without --include-closed is ErrUsage.
	if _, err := e.ReadCockpitView(ctx, cockpitEnv(nil), CockpitViewRequest{Hub: hubA, ClosedWithin: time.Hour}); !errors.Is(err, ErrUsage) {
		t.Errorf("ClosedWithin without IncludeClosed: %v, want ErrUsage", err)
	}

	// 3. --include-closed (default 24h) returns live + closed-recent (100%), excludes 48h-old, other-hub, and unlinked.
	for name, envMap := range map[string]map[string]string{
		"outside_hub":    nil,
		"personal_agent": {"REX_BLOCK": "block:pi-05"},
	} {
		req := CockpitViewRequest{IncludeClosed: true}
		if envMap == nil {
			req.Hub = hubA
		}
		rawClosed, err := asCommand(e, cockpitEnv(envMap)).ReadCockpitView(ctx, cockpitEnv(envMap), req)
		if err != nil {
			t.Fatalf("%s include-closed: %v", name, err)
		}
		var vClosed CockpitView
		if err := json.Unmarshal(rawClosed, &vClosed); err != nil {
			t.Fatal(err)
		}
		var ids []string
		var recent CockpitEpic
		for _, ep := range vClosed.Epics {
			ids = append(ids, ep.SessionID)
			if ep.SessionID == "session:closed-recent" {
				recent = ep
			}
		}
		if len(ids) != 3 || recent.SessionID == "" {
			t.Fatalf("%s include-closed ids=%v, want [session:a session:b session:closed-recent]", name, ids)
		}
		if recent.Lifecycle == nil || recent.Lifecycle.State != store.EpicClosed ||
			recent.Progress == nil || recent.Progress.Percent == nil || *recent.Progress.Percent != 100 ||
			recent.Narrative == nil || recent.Narrative.Text != "All 2 slices landed" || recent.GoalPath != "/tmp/goals/00-shipped.md" {
			t.Errorf("%s closed-recent projection: %+v", name, recent)
		}
	}

	// 4. --include-closed --closed-within 72h also includes session:closed-old (48h ago), still excludes other-hub/unlinked.
	raw72, err := e.ReadCockpitView(ctx, cockpitEnv(nil), CockpitViewRequest{Hub: hubA, IncludeClosed: true, ClosedWithin: 72 * time.Hour})
	if err != nil {
		t.Fatalf("include-closed 72h: %v", err)
	}
	var v72 CockpitView
	if err := json.Unmarshal(raw72, &v72); err != nil {
		t.Fatal(err)
	}
	if len(v72.Epics) != 4 || v72.Epics[2].SessionID != "session:closed-recent" || v72.Epics[3].SessionID != "session:closed-old" {
		t.Fatalf("include-closed 72h order/items: %+v", v72.Epics)
	}

	// 5. Pure read: zero new files or mutations anywhere in state dir.
	sameState(t, "epic list --include-closed", before, stateFiles(t, e))
}

// Regression tests for S2-1 and S2-2:
//  1. When Hub A opens an Epic, Hub B links it, Hub A unlinks it, and Hub B
//     closes it, Hub A must NOT regain archived visibility via historical opener
//     metadata while Hub B (who held the grant at close) MUST see the archived row.
//  2. When both Hub A and Hub B hold links and Hub A closes the Epic (leaving
//     Hub B's link intact), Hub B's default `epic list` must NOT return the
//     closed Epic, `--include-closed --closed-within` must enforce the cutoff,
//     and unlinking Hub B afterwards revokes Hub B's archived access.
func TestCockpitClosedAccessFollowsGrantsAtCloseAndExcludesClosedFromDefault(t *testing.T) {
	term := &fakeTerm{state: "idle", statusGone: true, windows: map[string]string{}}
	e := realAmqEnv(t, term)
	noOpenObligations(e)
	e.Ancestors = func() ([]proc, error) { return []proc{{PID: fakePID + 9001}}, nil }
	ctx := context.Background()
	now := time.Date(2026, 11, 27, 15, 0, 0, 0, time.UTC)
	e.Now = func() time.Time { return now }

	hubA, err := fsutil.ResolvePath(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	hubB, err := fsutil.ResolvePath(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	hubAKey := core.NewHubKey(fakeServer, hubA)
	hubBKey := core.NewHubKey(fakeServer, hubB)

	put(t, e,
		seed{Handle: "pi-a", Kind: core.Pi, Role: core.PersonalRole, BlockID: "block:pa", SessionID: "session:hub-a", Cwd: hubA, AgentPID: 801, AgentSessionID: "s-pa"},
		seed{Handle: "pi-b", Kind: core.Pi, Role: core.PersonalRole, BlockID: "block:pb", SessionID: "session:hub-b", Cwd: hubB, AgentPID: 802, AgentSessionID: "s-pb"},
	)
	if err := e.Store.PutSessionPolicy(store.SessionPolicy{Kind: store.PolicyHub, SessionID: "session:hub-a", Server: fakeServer, HubKey: hubAKey}); err != nil {
		t.Fatal(err)
	}
	if err := e.Store.PutSessionPolicy(store.SessionPolicy{Kind: store.PolicyHub, SessionID: "session:hub-b", Server: fakeServer, HubKey: hubBKey}); err != nil {
		t.Fatal(err)
	}

	listIDs := func(block string, req CockpitViewRequest) []string {
		t.Helper()
		b, err := asPane(e, block).ReadCockpitView(ctx, cockpitEnv(map[string]string{"REX_BLOCK": block}), req)
		if err != nil {
			t.Fatalf("list %s %+v: %v", block, req, err)
		}
		var v CockpitView
		if err := json.Unmarshal(b, &v); err != nil {
			t.Fatal(err)
		}
		ids := make([]string, 0, len(v.Epics))
		for _, ep := range v.Epics {
			ids = append(ids, ep.SessionID)
		}
		return ids
	}

	// --- Scenario 1 (S2-1): A opens E1, B links E1, A unlinks E1, B closes E1. ---
	e1 := core.SessionKey{Server: fakeServer, SessionID: "session:e1"}
	if err := e.Store.PutEpicLifecycle(store.EpicLifecycle{
		SessionID: e1.SessionID, Server: fakeServer, Hub: hubAKey, Name: "e1",
		PersonalHandle: "pi-a", PersonalSessionID: "session:hub-a", State: store.EpicOpened, OpenedAt: now.Add(-time.Hour), UpdatedAt: now.Add(-time.Hour),
	}); err != nil {
		t.Fatal(err)
	}
	if err := e.Store.PutView(e1.SessionID, SessionView{
		Schema: ViewSchema, Session: ViewSession{Server: fakeServer, SessionID: e1.SessionID, Epic: "e1"},
		Narrative: &ViewNarrative{Text: "sensitive e1 narrative", At: now},
	}); err != nil {
		t.Fatal(err)
	}
	for _, l := range []core.Link{
		{Hub: hubAKey, Personal: core.SessionKey{Server: fakeServer, SessionID: "session:hub-a"}, PreferredPersonal: "pi-a", Epic: e1},
		{Hub: hubBKey, Personal: core.SessionKey{Server: fakeServer, SessionID: "session:hub-b"}, PreferredPersonal: "pi-b", Epic: e1},
	} {
		if err := e.Store.PutLink(l); err != nil {
			t.Fatal(err)
		}
	}
	// Hub A revokes its grant.
	if _, _, err := e.Link(ctx, Location{Block: "block:pa"}, e1.SessionID, false); err != nil {
		t.Fatalf("Hub A unlink: %v", err)
	}
	if got := listIDs("block:pa", CockpitViewRequest{}); len(got) != 0 {
		t.Fatalf("Hub A after unlink still sees live %v", got)
	}
	// Hub B closes E1.
	opB, err := asPane(e, "block:pb").ResolveOperator(paneEnv("block:pb"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.CloseEpicFor(ctx, opB, CloseRequest{Session: e1.SessionID, Asked: "close e1"}); err != nil {
		t.Fatalf("Hub B close: %v", err)
	}
	// Revoked Hub A MUST NOT regain access via historical opener metadata (both personal and outside-Rex --hub).
	if got := listIDs("block:pa", CockpitViewRequest{IncludeClosed: true}); len(got) != 0 {
		t.Errorf("revoked Hub A regained closed epic via opener metadata: %v", got)
	}
	if raw, err := e.ReadCockpitView(ctx, cockpitEnv(nil), CockpitViewRequest{Hub: hubA, IncludeClosed: true}); err != nil {
		t.Fatal(err)
	} else if strings.Contains(string(raw), e1.SessionID) {
		t.Errorf("outside-Rex --hub A regained closed epic: %s", raw)
	}
	// Hub B (who held the effective grant at close) MUST see E1 in --include-closed.
	if got := listIDs("block:pb", CockpitViewRequest{IncludeClosed: true}); len(got) != 1 || got[0] != e1.SessionID {
		t.Errorf("closing Hub B lost closed epic: %v", got)
	}
	if raw, err := e.ReadCockpitView(ctx, cockpitEnv(nil), CockpitViewRequest{Hub: hubB, IncludeClosed: true}); err != nil {
		t.Fatal(err)
	} else if !strings.Contains(string(raw), e1.SessionID) || !strings.Contains(string(raw), "sensitive e1 narrative") {
		t.Errorf("outside-Rex --hub B missing closed epic or narrative: %s", raw)
	}

	// --- Scenario 2 (S2-2): A and B both link E2; A closes E2 (B's link remains). ---
	e2 := core.SessionKey{Server: fakeServer, SessionID: "session:e2"}
	if err := e.Store.PutEpicLifecycle(store.EpicLifecycle{
		SessionID: e2.SessionID, Server: fakeServer, Hub: hubAKey, Name: "e2",
		PersonalHandle: "pi-a", PersonalSessionID: "session:hub-a", State: store.EpicOpened, OpenedAt: now.Add(-time.Hour), UpdatedAt: now.Add(-time.Hour),
	}); err != nil {
		t.Fatal(err)
	}
	for _, l := range []core.Link{
		{Hub: hubAKey, Personal: core.SessionKey{Server: fakeServer, SessionID: "session:hub-a"}, PreferredPersonal: "pi-a", Epic: e2},
		{Hub: hubBKey, Personal: core.SessionKey{Server: fakeServer, SessionID: "session:hub-b"}, PreferredPersonal: "pi-b", Epic: e2},
	} {
		if err := e.Store.PutLink(l); err != nil {
			t.Fatal(err)
		}
	}
	opA, err := asPane(e, "block:pa").ResolveOperator(paneEnv("block:pa"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.CloseEpicFor(ctx, opA, CloseRequest{Session: e2.SessionID, Asked: "close e2"}); err != nil {
		t.Fatalf("Hub A close e2: %v", err)
	}
	// Advance clock by 10 seconds so --closed-within 1s excludes E2.
	now = now.Add(10 * time.Second)
	// Hub B still holds its link, yet default epic list MUST exclude closed E2.
	if got := listIDs("block:pb", CockpitViewRequest{}); len(got) != 0 {
		t.Errorf("Hub B default epic list leaked closed E2 via remaining link: %v", got)
	}
	// Hub B with --include-closed --closed-within 1s MUST respect the cutoff (excludes E1 and E2).
	if got := listIDs("block:pb", CockpitViewRequest{IncludeClosed: true, ClosedWithin: time.Second}); len(got) != 0 {
		t.Errorf("Hub B --closed-within 1s bypassed cutoff for remaining link: %v", got)
	}
	// Hub B with --include-closed (24h) sees both E1 and E2.
	if got := listIDs("block:pb", CockpitViewRequest{IncludeClosed: true}); len(got) != 2 {
		t.Errorf("Hub B --include-closed 24h got %v, want [e1, e2]", got)
	}
	// Hub A with --include-closed sees E2 (not E1!).
	if got := listIDs("block:pa", CockpitViewRequest{IncludeClosed: true}); len(got) != 1 || got[0] != e2.SessionID {
		t.Errorf("Hub A --include-closed got %v, want [%s]", got, e2.SessionID)
	}
	// If Hub B later unlinks E2, Hub B stops seeing E2 even with --include-closed.
	if _, _, err := e.Link(ctx, Location{Block: "block:pb"}, e2.SessionID, false); err != nil {
		t.Fatalf("Hub B unlink e2: %v", err)
	}
	if got := listIDs("block:pb", CockpitViewRequest{IncludeClosed: true}); len(got) != 1 || got[0] != e1.SessionID {
		t.Errorf("Hub B after unlinking closed E2 got %v, want only [%s]", got, e1.SessionID)
	}

	// --- Scenario 3 (S2-1 legacy tombstone): ClosedLinks == nil fails closed ---
	// A pre-upgrade tombstone records opener Hub A in lc.Hub but lacks ClosedLinks.
	// Revoked Hub A MUST NOT regain access; a surviving link for Hub B still works
	// under --include-closed and disappears once Hub B unlinks.
	eLegacy := core.SessionKey{Server: fakeServer, SessionID: "session:e-legacy"}
	closedAt := now.Add(-5 * time.Minute)
	if err := e.Store.PutEpicLifecycle(store.EpicLifecycle{
		SessionID: eLegacy.SessionID, Server: fakeServer, Hub: hubAKey, Name: "e-legacy",
		PersonalHandle: "pi-a", PersonalSessionID: "session:hub-a",
		State: store.EpicClosed, OpenedAt: now.Add(-time.Hour), ClosedAt: &closedAt, UpdatedAt: closedAt,
	}); err != nil {
		t.Fatal(err)
	}
	if err := e.Store.PutView(eLegacy.SessionID, SessionView{
		Schema: ViewSchema, Session: ViewSession{Server: fakeServer, SessionID: eLegacy.SessionID, Epic: "e-legacy"},
		Narrative: &ViewNarrative{Text: "legacy secret", At: closedAt},
	}); err != nil {
		t.Fatal(err)
	}
	// Revoked Hub A sees nothing for e-legacy.
	if got := listIDs("block:pa", CockpitViewRequest{IncludeClosed: true}); len(got) != 1 || got[0] != e2.SessionID {
		t.Errorf("revoked Hub A regained legacy archived row: %v", got)
	}
	if raw, err := e.ReadCockpitView(ctx, cockpitEnv(nil), CockpitViewRequest{Hub: hubA, IncludeClosed: true}); err != nil {
		t.Fatal(err)
	} else if strings.Contains(string(raw), eLegacy.SessionID) {
		t.Errorf("outside-Rex --hub A regained legacy archived row: %s", raw)
	}
	// Surviving link for Hub B still authorizes e-legacy under --include-closed, not default list.
	if err := e.Store.PutLink(core.Link{Hub: hubBKey, Personal: core.SessionKey{Server: fakeServer, SessionID: "session:hub-b"}, PreferredPersonal: "pi-b", Epic: eLegacy}); err != nil {
		t.Fatal(err)
	}
	if got := listIDs("block:pb", CockpitViewRequest{}); len(got) != 0 {
		t.Errorf("Hub B default list leaked closed legacy epic: %v", got)
	}
	if got := listIDs("block:pb", CockpitViewRequest{IncludeClosed: true}); len(got) != 2 {
		t.Errorf("Hub B surviving link missed legacy epic: %v", got)
	}
	if _, _, err := e.Link(ctx, Location{Block: "block:pb"}, eLegacy.SessionID, false); err != nil {
		t.Fatal(err)
	}
	if got := listIDs("block:pb", CockpitViewRequest{IncludeClosed: true}); len(got) != 1 || got[0] != e1.SessionID {
		t.Errorf("Hub B after unlinking legacy epic got %v, want only [%s]", got, e1.SessionID)
	}
}

// Regression test for S2-3: `epic close --op-id` persists ClosedLinks before the
// first unlink and writes lifecycle.json before marking the op closed, so replay
// after a failure between unlink and lifecycle write (or a legacy pre-upgrade
// EpicClosing op replay) always preserves the closer's archived row.
func TestCloseEpicOpIDPreservesClosedArchiveAcrossCrashAndReplay(t *testing.T) {
	term := &fakeTerm{state: "idle", statusGone: true, windows: map[string]string{}}
	e := realAmqEnv(t, term)
	noOpenObligations(e)
	e.Ancestors = func() ([]proc, error) { return []proc{{PID: fakePID + 9001}}, nil }
	ctx := context.Background()
	now := time.Date(2026, 11, 27, 16, 0, 0, 0, time.UTC)
	e.Now = func() time.Time { return now }

	hubDir, err := fsutil.ResolvePath(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	hubKey := core.NewHubKey(fakeServer, hubDir)
	put(t, e, seed{Handle: "pi-c", Kind: core.Pi, Role: core.PersonalRole, BlockID: "block:pc", SessionID: "session:hub-c", Cwd: hubDir, AgentPID: 811, AgentSessionID: "s-pc"})
	if err := e.Store.PutSessionPolicy(store.SessionPolicy{Kind: store.PolicyHub, SessionID: "session:hub-c", Server: fakeServer, HubKey: hubKey}); err != nil {
		t.Fatal(err)
	}

	// Subcase 1: lifecycle.json write fails after DeleteLink; op MUST stay closing
	// (never prematurely closed) and replay restores the archived row.
	eCrash := core.SessionKey{Server: fakeServer, SessionID: "session:e-crash"}
	if err := e.Store.PutLink(core.Link{Hub: hubKey, Personal: core.SessionKey{Server: fakeServer, SessionID: "session:hub-c"}, PreferredPersonal: "pi-c", Epic: eCrash}); err != nil {
		t.Fatal(err)
	}
	if err := e.Store.PutView(eCrash.SessionID, SessionView{
		Schema: ViewSchema, Session: ViewSession{Server: fakeServer, SessionID: eCrash.SessionID, Epic: "e-crash"},
		Narrative: &ViewNarrative{Text: "survived crash replay", At: now},
	}); err != nil {
		t.Fatal(err)
	}
	// Block advanceEpic(EpicClosed)'s lifecycle.json write AFTER finishClose's
	// pre-unlink ClosedLinks persistence and DeleteLink have succeeded by
	// making the session directory read-only once links.json is empty.
	lcPath := filepath.Join(e.Paths.SessionDir(eCrash.SessionID), "lifecycle.json")
	if err := os.MkdirAll(filepath.Dir(lcPath), 0o700); err != nil {
		t.Fatal(err)
	}
	baseNow := e.Now
	armed := true
	e.Now = func() time.Time {
		if armed {
			if links, err := e.Store.Links(); err == nil && len(links) == 0 {
				armed = false
				_ = os.Chmod(filepath.Dir(lcPath), 0o500)
			}
		}
		return baseNow()
	}
	t.Cleanup(func() { _ = os.Chmod(filepath.Dir(lcPath), 0o700) })

	req1 := CloseRequest{Session: eCrash.SessionID, Asked: "close e-crash", OpID: "close-crash-1"}
	opC, err := asPane(e, "block:pc").ResolveOperator(paneEnv("block:pc"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.CloseEpicFor(ctx, opC, req1); err == nil {
		t.Fatal("first close unexpectedly succeeded with read-only session dir")
	}
	e.Now = baseNow
	// Link was deleted, lifecycle.json could not be written, and op MUST remain closing with ClosedLinks.
	opRec, ok, err := e.Store.EpicOp(store.EpicOpClose, req1.OpID)
	if err != nil || !ok {
		t.Fatalf("read op after failed lifecycle write: ok=%v err=%v", ok, err)
	}
	if opRec.State != store.EpicClosing {
		t.Fatalf("op marked %q before lifecycle.json became durable, want %q", opRec.State, store.EpicClosing)
	}
	if len(opRec.ClosedLinks) != 1 || opRec.ClosedLinks[0].Epic != eCrash {
		t.Fatalf("op missing pre-unlink ClosedLinks snapshot: %+v", opRec.ClosedLinks)
	}
	if links, err := e.Store.Links(); err != nil || len(links) != 0 {
		t.Fatalf("expected link already unlinked before failure, got %+v %v", links, err)
	}

	// Repair directory permissions and replay the exact same --op-id.
	if err := os.Chmod(filepath.Dir(lcPath), 0o700); err != nil {
		t.Fatal(err)
	}
	res1, err := e.CloseEpicFor(ctx, opC, req1)
	if err != nil || !res1.Replayed || res1.LifecycleState != store.EpicClosed {
		t.Fatalf("replay after lifecycle failure: %+v %v", res1, err)
	}
	opRec, _, _ = e.Store.EpicOp(store.EpicOpClose, req1.OpID)
	if opRec.State != store.EpicClosed {
		t.Fatalf("op after replay = %q, want closed", opRec.State)
	}
	raw, err := asPane(e, "block:pc").ReadCockpitView(ctx, cockpitEnv(map[string]string{"REX_BLOCK": "block:pc"}), CockpitViewRequest{IncludeClosed: true})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), eCrash.SessionID) || !strings.Contains(string(raw), "survived crash replay") {
		t.Errorf("epic list --include-closed missing replayed close archive: %s", raw)
	}

	// Subcase 2 (S2-4): pre-upgrade / pre-kill EpicClosing op without an
	// unlink-phase ClosedLinks snapshot cannot prove whether the caller still
	// held its grant when unlink ran, so replay MUST fail closed (no fabricated grant).
	eLegacyOp := core.SessionKey{Server: fakeServer, SessionID: "session:e-legacy-op"}
	if err := e.Store.PutView(eLegacyOp.SessionID, SessionView{
		Schema: ViewSchema, Session: ViewSession{Server: fakeServer, SessionID: eLegacyOp.SessionID, Epic: "e-legacy-op"},
		Narrative: &ViewNarrative{Text: "legacy op secret", At: now},
	}); err != nil {
		t.Fatal(err)
	}
	meRec := recordOf(t, e, "pi-c")
	ep, err := e.gatewayEndpoint(meRec)
	if err != nil {
		t.Fatal(err)
	}
	req2 := CloseRequest{Session: eLegacyOp.SessionID, Asked: "close legacy op", OpID: "close-legacy-op"}
	hash, err := e.closeHash(closer{op: Operator{Agent: &meRec}, me: ep}, req2)
	if err != nil {
		t.Fatal(err)
	}
	if err := e.Store.PutEpicOp(store.EpicOpRecord{
		Kind: store.EpicOpClose, OpID: req2.OpID, RequestHash: hash,
		SessionID: eLegacyOp.SessionID, Server: fakeServer,
		PersonalHandle: meRec.Handle, PersonalSessionID: meRec.SessionID,
		State: store.EpicClosing, CreatedAt: now, UpdatedAt: now,
	}); err != nil {
		t.Fatal(err)
	}
	res2, err := e.CloseEpicFor(ctx, opC, req2)
	if err != nil || !res2.Replayed || res2.LifecycleState != store.EpicClosed {
		t.Fatalf("legacy op replay: %+v %v", res2, err)
	}
	raw2, err := asPane(e, "block:pc").ReadCockpitView(ctx, cockpitEnv(map[string]string{"REX_BLOCK": "block:pc"}), CockpitViewRequest{IncludeClosed: true})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw2), eLegacyOp.SessionID) {
		t.Errorf("legacy op without unlink-phase snapshot unexpectedly synthesized grant: %s", raw2)
	}

	// Subcase 3 (S2-4): operator runs `epic close --hub A --op-id X` while Hub A
	// and Hub B both hold links, KillSession fails, Hub B explicitly unlinks
	// while the Epic is still live, and then the operator retries X. Hub B MUST
	// NOT regain archived access on retry while Hub A MUST see the archived row.
	hubD, err := fsutil.ResolvePath(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	hubDKey := core.NewHubKey(fakeServer, hubD)
	put(t, e, seed{Handle: "pi-d", Kind: core.Pi, Role: core.PersonalRole, BlockID: "block:pd", SessionID: "session:hub-d", Cwd: hubD, AgentPID: 812, AgentSessionID: "s-pd"})
	if err := e.Store.PutSessionPolicy(store.SessionPolicy{Kind: store.PolicyHub, SessionID: "session:hub-d", Server: fakeServer, HubKey: hubDKey}); err != nil {
		t.Fatal(err)
	}
	eRetry := core.SessionKey{Server: fakeServer, SessionID: "session:e-retry-unlink"}
	if err := e.Store.PutEpicLifecycle(store.EpicLifecycle{
		SessionID: eRetry.SessionID, Server: fakeServer, Hub: hubKey, Name: "e-retry-unlink",
		PersonalHandle: "pi-c", PersonalSessionID: "session:hub-c", State: store.EpicOpened, OpenedAt: now.Add(-time.Hour), UpdatedAt: now.Add(-time.Hour),
	}); err != nil {
		t.Fatal(err)
	}
	if err := e.Store.PutView(eRetry.SessionID, SessionView{
		Schema: ViewSchema, Session: ViewSession{Server: fakeServer, SessionID: eRetry.SessionID, Epic: "e-retry-unlink"},
		Narrative: &ViewNarrative{Text: "sensitive retry narrative", At: now},
	}); err != nil {
		t.Fatal(err)
	}
	for _, l := range []core.Link{
		{Hub: hubKey, Personal: core.SessionKey{Server: fakeServer, SessionID: "session:hub-c"}, PreferredPersonal: "pi-c", Epic: eRetry},
		{Hub: hubDKey, Personal: core.SessionKey{Server: fakeServer, SessionID: "session:hub-d"}, PreferredPersonal: "pi-d", Epic: eRetry},
	} {
		if err := e.Store.PutLink(l); err != nil {
			t.Fatal(err)
		}
	}
	// Attempt 1 fails at KillSession BEFORE entering the unlink phase.
	term.killErr = errors.New("rex: transient kill failure")
	req3 := CloseRequest{Session: eRetry.SessionID, Hub: hubDir, Asked: "close e-retry", OpID: "close-retry-s24"}
	if _, err := e.CloseEpicFor(ctx, Operator{}, req3); err == nil {
		t.Fatal("first close unexpectedly succeeded with killErr")
	}
	// Verify op did NOT snapshot links before KillSession succeeded.
	if op3, ok, err := e.Store.EpicOp(store.EpicOpClose, req3.OpID); err != nil || !ok || len(op3.ClosedLinks) != 0 {
		t.Fatalf("op snapshotted grants before unlink phase: ok=%v err=%v closed_links=%+v", ok, err, op3.ClosedLinks)
	}
	// Hub D explicitly unlinks while the Epic is still live.
	if _, _, err := e.Link(ctx, Location{Block: "block:pd"}, eRetry.SessionID, false); err != nil {
		t.Fatalf("Hub D unlink while live: %v", err)
	}
	// Retry succeeds after kill recovers.
	term.killErr = nil
	res3, err := e.CloseEpicFor(ctx, Operator{}, req3)
	if err != nil || !res3.Replayed || res3.LifecycleState != store.EpicClosed {
		t.Fatalf("retry close after Hub D unlink: %+v %v", res3, err)
	}
	// Hub C (whose link was removed by close) sees the archived row.
	if rawC, err := asPane(e, "block:pc").ReadCockpitView(ctx, cockpitEnv(map[string]string{"REX_BLOCK": "block:pc"}), CockpitViewRequest{IncludeClosed: true}); err != nil {
		t.Fatal(err)
	} else if !strings.Contains(string(rawC), eRetry.SessionID) || !strings.Contains(string(rawC), "sensitive retry narrative") {
		t.Errorf("Hub C missing archived row after retry: %s", rawC)
	}
	// Revoked Hub D MUST NOT regain archived access (neither personal nor --hub).
	if rawD, err := asPane(e, "block:pd").ReadCockpitView(ctx, cockpitEnv(map[string]string{"REX_BLOCK": "block:pd"}), CockpitViewRequest{IncludeClosed: true}); err != nil {
		t.Fatal(err)
	} else if strings.Contains(string(rawD), eRetry.SessionID) || strings.Contains(string(rawD), "sensitive retry narrative") {
		t.Errorf("revoked Hub D regained archive after close retry: %s", rawD)
	}
	if rawDHub, err := e.ReadCockpitView(ctx, cockpitEnv(nil), CockpitViewRequest{Hub: hubD, IncludeClosed: true}); err != nil {
		t.Fatal(err)
	} else if strings.Contains(string(rawDHub), eRetry.SessionID) {
		t.Errorf("outside-Rex --hub D regained archive after close retry: %s", rawDHub)
	}
}

func TestCockpitEpicListClosedOrderTieBreaker(t *testing.T) {
	e, hubA := cockpitWorld(t)
	ctx := context.Background()
	now := time.Date(2026, 11, 27, 12, 0, 0, 0, time.UTC)
	e.Now = func() time.Time { return now }

	hubAResolved, err := fsutil.ResolvePath(hubA)
	if err != nil {
		t.Fatal(err)
	}
	hubAKey := core.NewHubKey(fakeServer, hubAResolved)

	closedNewer := now.Add(-1 * time.Hour)
	closedSame := now.Add(-2 * time.Hour)
	closedOlder := now.Add(-3 * time.Hour)

	// Seed two closed Epics with the exact same ClosedAt in reverse SessionID order,
	// alongside newer and older closed Epics, to lock in descending closedAt and
	// ascending SessionID tie-breaking.
	for _, tc := range []struct {
		id       string
		name     string
		closedAt time.Time
	}{
		{id: "session:closed-b", name: "older", closedAt: closedOlder},
		{id: "session:closed-z", name: "same-z", closedAt: closedSame},
		{id: "session:closed-a", name: "same-a", closedAt: closedSame},
		{id: "session:closed-m", name: "newer", closedAt: closedNewer},
	} {
		closedAt := tc.closedAt
		lc := store.EpicLifecycle{
			SessionID:         tc.id,
			Server:            fakeServer,
			Hub:               hubAKey,
			Name:              tc.name,
			Dir:               "/repo/x",
			PersonalHandle:    "pi-05",
			PersonalSessionID: "session:p",
			State:             store.EpicClosed,
			ClosedAt:          &closedAt,
			UpdatedAt:         closedAt,
			ClosedLinks: []core.Link{{
				Hub:               hubAKey,
				Personal:          core.SessionKey{Server: fakeServer, SessionID: "session:p"},
				PreferredPersonal: "pi-05",
				Epic:              core.SessionKey{Server: fakeServer, SessionID: tc.id},
			}},
		}
		if err := e.Store.PutEpicLifecycle(lc); err != nil {
			t.Fatal(err)
		}
	}

	raw, err := e.ReadCockpitView(ctx, cockpitEnv(nil), CockpitViewRequest{Hub: hubA, IncludeClosed: true})
	if err != nil {
		t.Fatalf("ReadCockpitView: %v", err)
	}
	var view CockpitView
	if err := json.Unmarshal(raw, &view); err != nil {
		t.Fatal(err)
	}

	var gotClosed []string
	for _, ep := range view.Epics {
		if ep.Lifecycle != nil && ep.Lifecycle.State == store.EpicClosed {
			gotClosed = append(gotClosed, ep.SessionID)
		}
	}
	wantClosed := []string{
		"session:closed-m",
		"session:closed-a",
		"session:closed-z",
		"session:closed-b",
	}
	if !slices.Equal(gotClosed, wantClosed) {
		t.Fatalf("closed epic order = %v, want %v", gotClosed, wantClosed)
	}
}

// A report puts the Slice in hand on the lead's pane; one that names no Slice,
// or is only tried, leaves the pane as it was.
func TestAReportPutsTheSliceInHandOnThePane(t *testing.T) {
	e := viewWorld(t)
	noOpenObligations(e)
	ctx, lead := context.Background(), Location{Block: "block:claude-01"}
	report := func(dry bool, stages ...string) ProgressResult {
		t.Helper()
		var c store.ProgressChange
		for _, s := range stages {
			if err := c.AddStage(s); err != nil {
				t.Fatal(err)
			}
		}
		r, err := e.RecordProgress(ctx, lead, ProgressReport{Change: c, DryRun: dry})
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	task := func() string { return recordOf(t, e, "claude-01").Task }
	if r := report(false, "S1=implementing:Core model", "S2=queued:Disk"); r.Label != "S1 Core model" || task() != r.Label {
		t.Errorf("the label %q, the task %q", r.Label, task())
	}
	if r := report(true, "S1=done", "S2=implementing"); r.Label != "" || task() != "S1 Core model" {
		t.Errorf("tried only: the label %q, the task %q", r.Label, task())
	}
	if err := e.CheckProgress(lead, store.ProgressChange{Drop: []string{"S9"}}); err == nil {
		t.Error("a report on a Slice nobody recorded passes the check")
	}
	if err := e.CheckProgress(Location{Block: "block:claude-02"}, store.ProgressChange{}); !errors.Is(err, ErrRefused) {
		t.Errorf("a member that is no lead: %v", err)
	}
	report(false, "S1=done", "S2=implementing")
	if task() != "S2 Disk" {
		t.Errorf("the task %q", task())
	}
}
