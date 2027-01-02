package main

import (
	"context"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/store"
)

// hub claim, hub escalate, and hub delivery name the Epic their occurrence is
// of with --session (or --epic): with two Epics of a Hub that both have
// hand_back:1, the first resolved, each acts on the one named and is refused
// several_epics without it.
func TestAnOccurrenceCommandNamesItsEpic(t *testing.T) {
	isolate(t)
	stubTools(t)
	const (
		server = "unix:///t.sock"
		first  = "session:01a1eac4-f222-7d79-9291-9a8a86d39ec3"
		second = "session:01a1eac4-f222-7d79-9291-9a8a86d39ec4"
	)
	hub := t.TempDir()
	st := store.Store{P: store.Paths{Home: os.Getenv("COREX_HOME")}}
	at := time.Now().UTC()
	for _, s := range []string{first, second} {
		if err := st.PutEpicLifecycle(store.EpicLifecycle{SessionID: s, Server: server, Hub: core.NewHubKey(server, hub), State: store.EpicOpened}); err != nil {
			t.Fatal(err)
		}
		if _, err := st.CommitEpicState(context.Background(), s, at, func(x *store.EpicState) error {
			it := store.Intervention{ID: "hand_back:1", Kind: store.InterventionHandBack, Status: store.InterventionOpen, OpenedAt: at,
				Audience: store.InterventionAudience{Tier: store.TierOwnerThenHuman}}
			if s == first {
				it.Status, it.ResolvedReason, it.ResolvedAt = store.InterventionResolved, "disposed", &at
			}
			x.Interventions = append(x.Interventions, it)
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	for _, c := range []struct {
		args []string
		// The reason the second Epic's open occurrence is refused with, "" for
		// one the command changes.
		reason string
	}{
		{[]string{"hub", "claim", "hand_back:1", "--hub", hub}, "no_offer"},
		{[]string{"hub", "delivery", "hand_back:1", "--hub", hub, "--state", "begun", "--selection", "x"}, "no_delivery_slot"},
		{[]string{"hub", "delivery", "hand_back:1", "--hub", hub, "--state", "accepted"}, "no_delivery_slot"},
		{[]string{"hub", "delivery", "hand_back:1", "--hub", hub, "--state", "uncertain"}, "no_delivery_slot"},
		{[]string{"hub", "escalate", "hand_back:1", "--hub", hub, "--summary", "the user's call"}, ""},
	} {
		name := strings.Join(c.args, " ")
		refused := func(want string, more ...string) {
			t.Helper()
			code, env := machine(t, append(slices.Clone(c.args), more...)...)
			if code != 5 || env.Error == nil || env.Error.Details["reason"] != want {
				t.Errorf("%s %v: exit %d %+v, want 5 %q", name, more, code, env.Error, want)
			}
		}
		refused("several_epics")
		refused("already_resolved", "--session", first)
		for _, flag := range []string{"--session", "--epic"} {
			if c.reason != "" {
				refused(c.reason, flag, second)
				continue
			}
			if code, env := machine(t, append(slices.Clone(c.args), flag, second)...); code != 0 || !strings.Contains(string(env.Data), `"session":"`+second+`"`) {
				t.Errorf("%s %s %s: exit %d %s %+v", name, flag, second, code, env.Data, env.Error)
			}
		}
	}
}
