package core

import (
	"fmt"
	"strings"
	"testing"
)

// A holder's notice says everything in full while it fits, then names in
// short what does not, and only past that counts what it leaves out, first.
func TestAHoldersNoticeNamesAllItCan(t *testing.T) {
	d := Desk{Hub: "/h", Name: "alpha"}
	items := func(n int) (out []DeskItem) {
		for i := range n {
			id := fmt.Sprintf("<%03d>", i)
			out = append(out, DeskItem{Full: id + strings.Repeat("full ", 40), Short: id + strings.Repeat("s", 60)})
		}
		return out
	}
	for _, c := range []struct {
		n                 int
		allFull, complete bool
	}{{0, true, true}, {5, true, true}, {40, false, true}, {200, false, false}} {
		s := HolderNotice(d, items(c.n/2), items(c.n-c.n/2))
		if l := ContextLen(s); l > deskNoticeMax {
			t.Errorf("%d: %d long", c.n, l)
		}
		named, full := strings.Count(s, "\n- <"), strings.Count(s, "full full")/39
		if (named == c.n) != c.complete || (strings.Count(s, "ssss") == 0) != c.allFull || c.n == 40 && full == 0 {
			t.Errorf("%d: %d named\n%s", c.n, named, s)
		}
		left := fmt.Sprintf(" %d of what waits here is not in this notice: run `corex desk list --desk 'alpha'` before", c.n-named)
		if strings.Contains(s, "is not in this notice") == c.complete || !c.complete && !strings.Contains(strings.Split(s, "\n")[0], strings.ReplaceAll(left, "'", "")) && !strings.Contains(strings.Split(s, "\n")[0], left) {
			t.Errorf("%d: what it leaves out:\n%s", c.n, strings.Split(s, "\n")[0])
		}
	}
}
