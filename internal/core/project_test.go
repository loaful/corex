package core

import (
	"fmt"
	"strings"
	"testing"
)

// A holder's notice says everything in full while it fits, then names in
// short what does not, and only past that counts what it leaves out, first.
func TestAHoldersNoticeNamesAllItCan(t *testing.T) {
	d, room := Project{Hub: "/h", Name: "alpha"}, 5000
	items := func(n int) (out []ProjectItem) {
		for i := range n {
			id := fmt.Sprintf("<%03d>", i)
			out = append(out, ProjectItem{Full: id + strings.Repeat("full ", 40), Short: id + strings.Repeat("s", 60)})
		}
		return out
	}
	for _, c := range []struct {
		n                 int
		allFull, complete bool
	}{{0, true, true}, {5, true, true}, {40, false, true}, {200, false, false}} {
		s, all := HeldProject{Project: d, Messages: items(c.n / 2), Epics: items(c.n - c.n/2)}.within(room)
		if l := ContextLen(s); l > room || all != c.complete {
			t.Errorf("%d: %d long, all %v", c.n, l, all)
		}
		named, full := strings.Count(s, "\n- <"), strings.Count(s, "full full")/39
		if (named == c.n) != c.complete || (strings.Count(s, "ssss") == 0) != c.allFull || c.n == 40 && full == 0 {
			t.Errorf("%d: %d named\n%s", c.n, named, s)
		}
		left := fmt.Sprintf(" %d of what waits here is not in this notice: run `corex project list --project 'alpha'` before", c.n-named)
		if strings.Contains(s, "is not in this notice") == c.complete || !c.complete && !strings.Contains(strings.Split(s, "\n")[0], strings.ReplaceAll(left, "'", "")) && !strings.Contains(strings.Split(s, "\n")[0], left) {
			t.Errorf("%d: what it leaves out:\n%s", c.n, strings.Split(s, "\n")[0])
		}
	}
}

// The project takes the room the rest of a start notice leaves: a prompt stays
// inline beside what waits in short, then gives way, and the project leaves
// something out only when nothing else is left to give.
func TestAHeldProjectTakesTheRoomThereIs(t *testing.T) {
	brief := Briefing{Role: "personal", RolePrompt: strings.Repeat("r", 3000)}
	for _, c := range []struct {
		n           int
		prompt, all bool
	}{{0, true, true}, {40, true, true}, {90, false, true}, {150, false, false}} {
		var items []ProjectItem
		for i := range c.n {
			id := fmt.Sprintf("<%03d>", i)
			items = append(items, ProjectItem{Full: id + strings.Repeat("f", 300), Short: id + strings.Repeat("s", 60)})
		}
		p := StartParts{Head: strings.Repeat("h", 900), Briefing: brief, Held: &HeldProject{Project: Project{Hub: "/h", Name: "alpha"}, Epics: items}, Tail: "TAIL"}
		s := StartNotice(p)
		if l := ContextLen(s); l > StartBudget || !c.all && l < StartBudget-100 {
			t.Errorf("%d: %d long, budget %d", c.n, l, StartBudget)
		}
		if named := strings.Count(s, "\n- <"); (named == c.n) != c.all || strings.Contains(s, "rrr") != c.prompt || !strings.HasSuffix(s, "TAIL") {
			t.Errorf("%d: %d named, the prompt inline %v", c.n, named, strings.Contains(s, "rrr"))
		}
	}
}
