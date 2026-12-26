package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/store"
)

// A consult list cursor holds for the listing it came from alone: with
// --include-closed added or dropped, or another default Hub, the list has
// other rows, so the cursor is refused (exit 2) instead of a page shifted
// by them. Naming the default Hub with --hub is the same listing.
func TestConsultListCursorIsBoundToItsFilters(t *testing.T) {
	isolate(t)
	stubTools(t)
	asTheUser(t)
	const server = "unix:///t.sock"
	fakeRex(t, `*whoami*) echo '{"instance_id":"t","endpoint":"`+server+`"}' ;;`)
	t.Setenv("REX_SERVER", server)
	hub, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	st := store.Store{P: store.Paths{Home: os.Getenv("COREX_HOME")}}
	at := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	for i := range 6 {
		r := store.ConsultReceipt{ID: fmt.Sprintf("rcpt%d", i), RequestHash: "h", Server: server, SessionID: "session:hub", Hub: core.NewHubKey(server, hub),
			Harness: core.Claude, Cwd: hub, Name: fmt.Sprintf("q%d", i), State: store.ConsultPending, OpenedAt: at.Add(time.Duration(i) * time.Minute)}
		if i%2 == 0 {
			r.State, r.Block, r.Closed, r.ClosedAt = store.ConsultBound, fmt.Sprintf("block:%d", i), store.ConsultClosed, at.Add(time.Hour)
		}
		if err := st.PutConsult(r); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("ME_HUB", hub)
	list := func(args ...string) (int, envelope, []string, string) {
		t.Helper()
		code, env := machine(t, append([]string{"consult", "list", "--fields", "name"}, args...)...)
		var d struct {
			Items []struct{ Name string }
			Next  string `json:"next_cursor"`
		}
		_ = json.Unmarshal(env.Data, &d)
		var names []string
		for _, it := range d.Items {
			names = append(names, it.Name)
		}
		return code, env, names, d.Next
	}
	for _, c := range []struct {
		name        string
		same, other []string
		all         int
	}{
		{"open only", nil, []string{"--include-closed"}, 3},
		{"with closed", []string{"--include-closed"}, nil, 6},
	} {
		code, env, first, next := list(append([]string{"--limit", "2"}, c.same...)...)
		if code != 0 || len(first) != 2 || next == "" {
			t.Fatalf("%s: the first page: exit %d %v next %q %+v", c.name, code, first, next, env.Error)
		}
		if code, env, rest, _ := list(append([]string{"--cursor", next}, c.same...)...); code != 0 || len(rest) != c.all-2 {
			t.Errorf("%s: the next page: exit %d %v %+v", c.name, code, rest, env.Error)
		}
		if code, env, rest, _ := list(append([]string{"--cursor", next}, c.other...)...); code != 2 || env.code() != "invalid_input" {
			t.Errorf("%s: its cursor under the other filter: exit %d %v %+v, want 2 invalid_input", c.name, code, rest, env.Error)
		}
	}
	_, _, _, next := list("--limit", "2")
	if code, env, rest, _ := list("--cursor", next, "--hub", hub); code != 0 || len(rest) != 1 {
		t.Errorf("the same Hub named: exit %d %v %+v", code, rest, env.Error)
	}
	other, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("ME_HUB", other)
	if code, env, rest, _ := list("--cursor", next); code != 2 || env.code() != "invalid_input" {
		t.Errorf("under another default Hub: exit %d %v %+v, want 2 invalid_input", code, rest, env.Error)
	}
}
