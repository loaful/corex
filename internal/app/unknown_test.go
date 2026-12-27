package app

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/loaful/corex/internal/store"
)

// editJSON changes the JSON object at path with f.
func editJSON(t *testing.T, path string, f func(doc map[string]any)) {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	if err := json.Unmarshal(b, &doc); err != nil {
		t.Fatal(err)
	}
	f(doc)
	if b, err = json.Marshal(doc); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, b, 0o600); err != nil {
		t.Fatal(err)
	}
}

// A session watcher older than the corex that adopted its agents goes on
// recording their moves. It leaves in their records what it does not know:
// v1.9's took an agent's desk away this way.
func TestAnOlderWatcherLeavesInARecordWhatItDoesNotKnow(t *testing.T) {
	e, term, _ := hubWorld(t)
	rec := plainIncumbent(t, e, term)
	files := []string{
		filepath.Join(e.Paths.Home, "identities", string(rec.Handle)+".json"),
		filepath.Join(e.Paths.Home, "leases", string(rec.Handle)+".json"),
	}
	for _, f := range files {
		editJSON(t, f, func(doc map[string]any) { doc["later"] = map[string]any{"name": "x"} })
	}
	term.mu.Lock()
	term.sessions["window:1"] = "session:u"
	term.mu.Unlock()
	to, err := e.SessionByID(context.Background(), "session:u")
	if err != nil {
		t.Fatal(err)
	}
	if err := e.CollectSession(context.Background(), to); err != nil {
		t.Fatal(err)
	}
	if now := recordOf(t, e, rec.Handle); now.SessionID != "session:u" {
		t.Fatalf("setup: the move was not recorded: %+v", now.Place)
	}
	for _, f := range files {
		editJSON(t, f, func(doc map[string]any) {
			if m, _ := doc["later"].(map[string]any); m["name"] != "x" {
				t.Errorf("%s lost what a later corex wrote: %v", filepath.Base(filepath.Dir(f)), doc)
			}
		})
	}
}

// A rebuild of the view keeps what the lead recorded as a later corex wrote
// it, and what else that one put there.
func TestARebuiltViewKeepsWhatALaterCorexWrote(t *testing.T) {
	e := viewWorld(t)
	noOpenObligations(e)
	ctx, lead := context.Background(), Location{Block: "block:claude-01"}
	in := store.ProgressInput{Slices: []store.SliceProgress{{ID: "S1", Title: "Core model", Stage: store.StageReview}}}
	if _, err := e.RefreshSessionViewWith(ctx, lead, RefreshRequest{Summary: "S1 in review", Progress: &in}); err != nil {
		t.Fatal(err)
	}
	path := e.Paths.ViewPath("session:a")
	parts := func(doc map[string]any) []map[string]any {
		p := doc["progress"].(map[string]any)
		return []map[string]any{doc, doc["narrative"].(map[string]any), p, p["slices"].([]any)[0].(map[string]any)}
	}
	editJSON(t, path, func(doc map[string]any) {
		for _, m := range parts(doc) {
			m["later"] = "x"
		}
	})
	if _, err := e.RefreshSessionViewWith(ctx, lead, RefreshRequest{}); err != nil {
		t.Fatal(err)
	}
	editJSON(t, path, func(doc map[string]any) {
		for i, m := range parts(doc) {
			if m["later"] != "x" {
				t.Errorf("part %d of the view lost what a later corex wrote: %v", i, m)
			}
		}
	})
	// What the lead records anew replaces the old whole.
	if _, err := e.RefreshSessionViewWith(ctx, lead, RefreshRequest{Summary: "S1 done"}); err != nil {
		t.Fatal(err)
	}
	editJSON(t, path, func(doc map[string]any) {
		if n := doc["narrative"].(map[string]any); n["text"] != "S1 done" || n["later"] != nil {
			t.Errorf("the new narrative: %v", n)
		}
	})
}
