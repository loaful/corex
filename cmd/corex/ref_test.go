package main

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/store"
)

// A command that takes a session takes an Epic's name or a unique prefix
// of its id as well, resolved from the records before the command runs: a
// name asks Rex nothing, an ambiguous prefix is a conflict naming every
// candidate, and an unknown name is not_found.
func TestSessionNamesAndPrefixes(t *testing.T) {
	home := isolate(t)
	marker := filepath.Join(t.TempDir(), "touched")
	stub := filepath.Join(t.TempDir(), "stub")
	if err := os.WriteFile(stub, []byte("#!/bin/sh\ntouch "+marker+"\nexit 1\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("COREX_REX", stub)
	t.Setenv("COREX_AMQ", stub)
	hub, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	const (
		epic  = "session:01a1eac4-f222-7d79-9291-9a8a86d39ec3"
		other = "session:01a1eac4-f2ff-7000-8000-000000000001"
	)
	s := store.Store{P: store.Paths{Home: filepath.Join(home, "state")}}
	key := core.NewHubKey("unix:///t.sock", hub)
	if err := s.PutLink(core.Link{Hub: key, Epic: core.SessionKey{Server: "unix:///t.sock", SessionID: epic}}); err != nil {
		t.Fatal(err)
	}
	for _, l := range []store.EpicLifecycle{
		{SessionID: epic, Name: "login-fix", State: store.EpicOpened},
		{SessionID: other, Name: "other", State: store.EpicOpened},
		// Its name is the start of the first Epic's id; its id starts
		// otherwise.
		{SessionID: "session:01a1eac5-0000-7000-8000-000000000002", Name: "01a1eac4-f222", State: store.EpicOpened},
		{SessionID: "session:01a1eac6-0000-7000-8000-000000000003", Name: "login revamp with SSO, passkeys", State: store.EpicOpened},
	} {
		if err := s.PutEpicLifecycle(l); err != nil {
			t.Fatal(err)
		}
	}
	if _, _, err := s.AppendHubInbox(context.Background(), hub, store.HubInboxEntry{Epic: epic, HubKey: key, Kind: store.InboxHandBack, By: "agy-01", DedupeKey: "k"}, time.Now()); err != nil {
		t.Fatal(err)
	}
	inbox := func(session string) (int, envelope) {
		return machine(t, "hub", "inbox", "--hub", hub, "--session", session)
	}
	var page struct {
		Items []struct{ Epic string } `json:"items"`
	}
	code, env := inbox("login-fix")
	if code != 0 || json.Unmarshal(env.Data, &page) != nil || len(page.Items) != 1 || page.Items[0].Epic != epic {
		t.Fatalf("--session login-fix: exit %d %s %+v", code, env.Data, env.Error)
	}
	if _, err := os.Stat(marker); err == nil {
		t.Error("resolving a name asked Rex")
	}
	// The alias takes references too.
	if code, env := machine(t, "hub", "inbox", "--hub", hub, "--epic", "01a1eac4-f222-7d"); code != 0 {
		t.Errorf("--epic 01a1eac4-f222-7d: exit %d %+v", code, env.Error)
	}
	// A bare word one Epic is named and another's id starts with is
	// ambiguous; with its scheme it is the id's prefix alone.
	if code, env := inbox("01a1eac4-f222"); code != 5 || env.code() != "conflict" || env.Error.Details["reason"] != "ambiguous_ref" {
		t.Errorf("a name that is another id's prefix: exit %d %+v", code, env.Error)
	}
	if code, env := inbox("session:01a1eac4-f222"); code != 0 {
		t.Errorf("--session session:01a1eac4-f222: exit %d %+v", code, env.Error)
	}
	if code, env := inbox("session:01a1eac4-f22"); code != 0 {
		t.Errorf("--session session:01a1eac4-f22: exit %d %+v", code, env.Error)
	}
	code, env = inbox("01a1eac4-f2")
	if code != 5 || env.code() != "conflict" || env.Error.Details["reason"] != "ambiguous_ref" {
		t.Fatalf("an ambiguous prefix: exit %d %+v", code, env.Error)
	}
	cands, _ := env.Error.Details["candidates"].([]any)
	if len(cands) != 2 || !strings.Contains(cands[0].(string)+cands[1].(string), epic+" (login-fix)") {
		t.Errorf("candidates %v", cands)
	}
	check(t, []want{
		{[]string{"hub", "inbox", "--hub", hub, "--session", "nonesuch"}, 4, "not_found"},
		{[]string{"hub", "inbox", "--hub", hub, "--session", "two words"}, 2, "invalid_input"},
		{[]string{"hub", "inbox", "--hub", hub, "--session", "login revamp with SSO, passkeys"}, 2, "invalid_input"},
		{[]string{"hub", "inbox", "--hub", hub, "--session", "abc"}, 2, "invalid_input"},
		// name: takes any name the open took, spaces and all; it resolves,
		// and is no Epic of this Hub.
		{[]string{"hub", "inbox", "--hub", hub, "--session", "name:login revamp with SSO, passkeys"}, 3, "permission_denied"},
		{[]string{"hub", "inbox", "--hub", hub, "--session", "name:login-fix-x"}, 4, "not_found"},
		// The other Epic resolves, and is no Epic of this Hub.
		{[]string{"hub", "inbox", "--hub", hub, "--session", "other"}, 3, "permission_denied"},
	})
	// A person sees every candidate on stderr.
	r := invoke(t, "", "hub", "inbox", "--hub", hub, "--session", "01a1eac4-f2", "--text")
	if r.code != 5 || !strings.Contains(r.stderr, "candidates: ") || !strings.Contains(r.stderr, other) {
		t.Errorf("text: exit %d stderr %q", r.code, r.stderr)
	}
}
