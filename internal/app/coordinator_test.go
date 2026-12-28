package app

import (
	"testing"

	"github.com/loaful/corex/internal/core"
)

// The name a Coordinator goes by stays its own. Its tab says the project and the
// short word, its pane head the whole one; the commands it runs are still the
// Operator's while the per-user registry of agent processes has its earlier
// name; and the next agent in its pane, whose head still reads coordinator, is
// admitted to the Hub as the personal agent it is.
func TestACoordinatorsNameStaysItsOwn(t *testing.T) {
	w := newProjectEpics(t)
	one, _ := openAt(t, w.e, w.term, "block:a", "s1", projectFolder(w.hub, "alpha"))
	id := one.Identity
	id.Role = core.CoordinatorRole
	if err := w.e.Store.PutIdentity(id); err != nil {
		t.Fatal(err)
	}
	if op := w.at(t, "block:a"); !op.Personal() || op.Agent.Role != core.CoordinatorRole {
		t.Errorf("the Operator in its pane is %+v, want the Coordinator", op)
	}
	if _, err := w.e.SetTask(t.Context(), Location{Block: "block:a"}, "plan"); err != nil {
		t.Fatal(err)
	}
	if got, want := w.term.renamed["block:a"], "coordinator("+string(one.Handle)+") | plan"; got != want {
		t.Errorf("its pane head %q, want %q", got, want)
	}
	if got, want := w.term.tabs["window:1"], "alpha · coord("+string(one.Handle)+") | plan"; got != want {
		t.Errorf("its tab %q, want %q", got, want)
	}

	leaveProject(t, w.e, "block:a")
	w.term.label = w.term.renamed["block:a"]
	two, _ := openAt(t, w.e, w.term, "block:a", "s2", projectFolder(w.hub, "alpha"))
	if two.Handle == one.Handle || two.Role != core.PersonalRole || !two.holds(w.project("alpha")) {
		t.Errorf("the next agent there is %s, %q, holds the project %v; want a new personal agent that does", two.Handle, two.Role, two.holds(w.project("alpha")))
	}
}

// Nobody takes the name by asking for it, and one that has it keeps it.
func TestNobodyJoinsAsACoordinator(t *testing.T) {
	w := newProjectEpics(t)
	openAt(t, w.e, w.term, "block:a", "s1", projectFolder(w.hub, "alpha"))
	j, err := w.e.Join(t.Context(), Location{Block: "block:a"}, "", core.CoordinatorRole)
	if err != nil || j.Agent.Role != core.PersonalRole {
		t.Errorf("joining as a coordinator gave %q, %v; want personal still", j.Agent.Role, err)
	}
	id := j.Agent.Identity
	id.Role = core.CoordinatorRole
	if err := w.e.Store.PutIdentity(id); err != nil {
		t.Fatal(err)
	}
	if j, err = w.e.Join(t.Context(), Location{Block: "block:a"}, "", core.PersonalRole); err != nil || j.Agent.Role != core.CoordinatorRole {
		t.Errorf("a Coordinator joining as personal became %q, %v; want coordinator still", j.Agent.Role, err)
	}
}

// Nor is one summoned: a dry run says so too, and nothing is launched.
func TestNobodySummonsACoordinator(t *testing.T) {
	e, term, loc := summonWorld(t)
	for _, dry := range []bool{true, false} {
		res := summon(t, e, loc, core.CoordinatorRole, func(r *SummonRequest) { r.Asked, r.DryRun = "start a coordinator", dry })
		if res.Action != "refused" || len(term.launches) != 0 {
			t.Errorf("dry run %v: %+v, %d launches", dry, res, len(term.launches))
		}
	}
}
