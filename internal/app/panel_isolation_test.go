package app

import (
	"fmt"
	"os"
	"reflect"
	"testing"
	"time"

	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/store"
)

// cockpitOf is the cockpit of a panel frame (a snapshot's panel, or an
// upsert's value), by session id.
func cockpitOf(t *testing.T, p map[string]any) map[string]map[string]any {
	t.Helper()
	out := map[string]map[string]any{}
	list, _ := p["cockpit"].([]any)
	for _, e := range list {
		ep := e.(map[string]any)
		out[ep["session_id"].(string)] = ep
	}
	return out
}

// One linked Epic whose view.json does not decode neither freezes the panel
// nor reads as an Epic where nothing waits: it is left out until it was
// once told, then shown as last told while the other Epics keep changing.
func TestPanelCockpitIsolatesAnEpicItCannotRead(t *testing.T) {
	e, _ := panelWorld(t)
	x := core.SessionKey{Server: fakeServer, SessionID: "session:x"}
	must(t, e.Store.PutEpicLifecycle(store.EpicLifecycle{SessionID: x.SessionID, Server: fakeServer, Name: "billing", State: store.EpicOpened, PersonalHandle: "pi-05", UpdatedAt: panelT0}))
	must(t, e.Store.PutLink(core.Link{Personal: core.SessionKey{Server: fakeServer, SessionID: "session:p"}, Epic: x}))
	viewX := e.Paths.ViewPath(x.SessionID)
	corrupt := func() { must(t, os.WriteFile(viewX, []byte("{not json"), 0o600)) }
	good := panelStoredView(panelT0, "x quiet", 5)
	good.Session = ViewSession{Server: fakeServer, SessionID: x.SessionID, Epic: "billing"}
	must(t, e.Store.PutView(x.SessionID, good))
	corrupt()

	out, stop := startPanel(t, e, nil, "session:p")
	defer stop()
	snap := await(t, out, "the snapshot", func(f map[string]any) bool { return f["type"] == "snapshot" })
	c := cockpitOf(t, panelOf(t, snap))
	if _, shown := c[x.SessionID]; shown || c["session:s"] == nil {
		t.Fatalf("snapshot cockpit %v: want session:s and no unread session:x", c)
	}

	u := expectOneUpsert(t, out, "session:p", "cockpit", func() { must(t, e.Store.PutView(x.SessionID, good)) })
	c = cockpitOf(t, u["value"].(map[string]any))
	if c[x.SessionID] == nil || c[x.SessionID]["open_obligations"] != float64(1) {
		t.Fatalf("cockpit once session:x decodes %v", c)
	}

	before := len(panelUpserts(t, out))
	corrupt()
	settle()
	u = expectOneUpsert(t, out, "session:p", "cockpit", func() {
		must(t, e.Store.PutEpicLifecycle(store.EpicLifecycle{SessionID: "session:s", Server: fakeServer, Name: "auth-refresh", State: store.EpicHandBack, PersonalHandle: "pi-05", UpdatedAt: panelT0.Add(time.Hour)}))
	})
	if n := len(panelUpserts(t, out)); n != before+1 {
		t.Fatalf("%d upserts after the corruption, want only the lifecycle's", n-before)
	}
	c = cockpitOf(t, u["value"].(map[string]any))
	if field(c["session:s"], "lifecycle", "state") != store.EpicHandBack {
		t.Errorf("session:s did not change: %v", c["session:s"])
	}
	if c[x.SessionID] == nil || c[x.SessionID]["open_obligations"] != float64(1) || field(c[x.SessionID], "narrative", "text") != "x quiet" {
		t.Errorf("session:x is not as last told: %v", c[x.SessionID])
	}
}

// A view that holds valid JSON but is no view (null, an object without its
// schema), or that went away after it was told, says nothing of its
// obligations either: the panel keeps it as last told rather than count
// zero (review S2-2).
func TestPanelCockpitKeepsAnEpicWhoseViewIsNoLongerAView(t *testing.T) {
	for name, spoil := range map[string]func(e Env, path string){
		"null":        func(_ Env, path string) { must(t, os.WriteFile(path, []byte("null"), 0o600)) },
		"empty":       func(_ Env, path string) { must(t, os.WriteFile(path, []byte("{}"), 0o600)) },
		"schema only": func(_ Env, path string) { must(t, os.WriteFile(path, []byte(`{"schema":1}`), 0o600)) },
		"no obligations": func(_ Env, path string) {
			must(t, os.WriteFile(path, []byte(`{"schema":1,"obligations":null}`), 0o600))
		},
		"removed": func(_ Env, path string) { must(t, os.Remove(path)) },
	} {
		t.Run(name, func(t *testing.T) {
			e, _ := panelWorld(t)
			out, stop := startPanel(t, e, nil, "session:p")
			defer stop()
			snap := await(t, out, "the snapshot", func(f map[string]any) bool { return f["type"] == "snapshot" })
			if c := cockpitOf(t, panelOf(t, snap)); c["session:s"]["open_obligations"] != float64(1) {
				t.Fatalf("snapshot cockpit %v", c)
			}
			spoil(e, e.Paths.ViewPath("session:s"))
			must(t, e.Store.PutEpicLifecycle(store.EpicLifecycle{SessionID: "session:s", Server: fakeServer, Name: "auth-refresh", State: store.EpicHandBack, PersonalHandle: "pi-05", UpdatedAt: panelT0.Add(time.Hour)}))
			settle()
			u := expectOneUpsert(t, out, "session:p", "crew", func() {
				must(t, e.Store.PutSessionCrew("session:p", store.SessionCrew{Crew: "pair", ClaimedBy: "pi-05", ClaimedAt: panelT0}))
			})
			// The Epic that cannot be read is as last told: its count, its
			// view, and its lifecycle before the change.
			s := cockpitOf(t, u["value"].(map[string]any))["session:s"]
			if s == nil || s["open_obligations"] != float64(1) || s["has_view"] != true || field(s, "lifecycle", "state") != store.EpicOpened {
				t.Fatalf("session:s %v, want it as last told", s)
			}
		})
	}
}

// Two links to the same session id on different servers are two Epics: an
// unreadable view keeps each one's own last-told counts (review S2-4).
func TestPanelCockpitKeepsEachServersEpicApart(t *testing.T) {
	e, _ := panelWorld(t)
	const other = "unix:///other.sock"
	must(t, e.Store.PutLink(core.Link{Personal: core.SessionKey{Server: fakeServer, SessionID: "session:p"}, Epic: core.SessionKey{Server: other, SessionID: "session:s"}}))
	out, stop := startPanel(t, e, nil, "session:p")
	defer stop()
	snap := await(t, out, "the snapshot", func(f map[string]any) bool { return f["type"] == "snapshot" })
	members := func(p map[string]any) map[string]any {
		got := map[string]any{}
		for _, x := range p["cockpit"].([]any) {
			ep := x.(map[string]any)
			got[fmt.Sprint(ep["server"])] = ep["active_members"]
		}
		return got
	}
	before := members(panelOf(t, snap))
	if len(before) != 2 || before[fakeServer] == before[other] {
		t.Fatalf("snapshot members by server %v, want two Epics that differ", before)
	}
	must(t, os.WriteFile(e.Paths.ViewPath("session:s"), []byte("{"), 0o600))
	settle()
	u := expectOneUpsert(t, out, "session:p", "crew", func() {
		must(t, e.Store.PutSessionCrew("session:p", store.SessionCrew{Crew: "pair", ClaimedBy: "pi-05", ClaimedAt: panelT0}))
	})
	if after := members(u["value"].(map[string]any)); !reflect.DeepEqual(after, before) {
		t.Fatalf("members by server after the view broke %v, want %v", after, before)
	}
}
