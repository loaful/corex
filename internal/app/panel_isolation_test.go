package app

import (
	"os"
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
